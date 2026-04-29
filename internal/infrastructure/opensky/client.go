// Package opensky provides an HTTP client for the OpenSky Network arrivals
// API. Authentication uses OAuth2 client-credentials flow (CONS-1); the
// library auto-refreshes the bearer token so callers never handle tokens
// directly. A Redis-backed cache decorator lives in cache.go.
package opensky

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"golang.org/x/oauth2/clientcredentials"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
)

const defaultRequestTimeout = 10 * time.Second

// Client fetches flight arrivals from the OpenSky Network REST API.
type Client struct {
	baseURL    string
	httpClient *http.Client
	logger     *slog.Logger
}

// New builds a Client that authenticates via OAuth2 client-credentials.
// The underlying http.Client auto-refreshes the bearer token (CONS-1).
func New(cfg *config.Config, logger *slog.Logger) *Client {
	oauth2Cfg := clientcredentials.Config{
		ClientID:     cfg.OpenSky.ClientID,
		ClientSecret: cfg.OpenSky.ClientSecret,
		TokenURL:     cfg.OpenSky.TokenURL,
	}
	return &Client{
		baseURL:    cfg.OpenSky.BaseURL,
		httpClient: oauth2Cfg.Client(context.Background()),
		logger:     logger,
	}
}

// newWithHTTPClient builds a Client with an injected http.Client. Used in tests
// to bypass OAuth2 and point at a local httptest server.
func newWithHTTPClient(baseURL string, httpClient *http.Client, logger *slog.Logger) *Client {
	return &Client{
		baseURL:    baseURL,
		httpClient: httpClient,
		logger:     logger,
	}
}

// GetArrivals fetches arrivals for airport within [from, to). If the window
// spans multiple UTC calendar days it is clamped to midnight of to's day
// (CONS-2). A 404 response is treated as an empty result, not an error.
// Implements domain.FlightSource.
func (c *Client) GetArrivals(ctx context.Context, airport string, from, to time.Time) ([]domain.Flight, error) {
	from = c.clampToSingleUTCDay(from, to)

	endpoint, err := url.Parse(c.baseURL + "/flights/arrival")
	if err != nil {
		return nil, fmt.Errorf("parsing opensky base URL: %w", err)
	}
	q := endpoint.Query()
	q.Set("airport", airport)
	q.Set("begin", strconv.FormatInt(from.Unix(), 10))
	q.Set("end", strconv.FormatInt(to.Unix(), 10))
	endpoint.RawQuery = q.Encode()

	c.logger.Info("opensky: fetching arrivals",
		"airport", airport,
		"window_from", from.Format(time.RFC3339),
		"window_to", to.Format(time.RFC3339),
		"window_duration", to.Sub(from).String(),
	)
	c.logger.Debug("opensky: request url", "url", endpoint.String())

	reqCtx, cancel := ensureTimeout(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("building opensky request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching opensky arrivals: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		// handled below
	case http.StatusNotFound:
		c.logger.Info("opensky: no arrivals in window", "airport", airport, "status", 404)
		return []domain.Flight{}, nil
	default:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return nil, fmt.Errorf("opensky returned %d: %s", resp.StatusCode, snippet)
	}

	var dtos []flightDataDTO
	if err := json.NewDecoder(resp.Body).Decode(&dtos); err != nil {
		return nil, fmt.Errorf("decoding opensky response: %w", err)
	}

	flights := make([]domain.Flight, 0, len(dtos))
	for _, d := range dtos {
		if f, ok := d.toDomain(); ok {
			flights = append(flights, f)
		}
	}

	c.logger.Info("opensky: arrivals fetched",
		"airport", airport,
		"status", resp.StatusCode,
		"raw_records", len(dtos),
		"mapped_flights", len(flights),
		"dropped", len(dtos)-len(flights),
	)
	return flights, nil
}

// clampToSingleUTCDay ensures from falls within the same UTC calendar day as
// to (CONS-2). Logs a warning when clamping actually occurs.
func (c *Client) clampToSingleUTCDay(from, to time.Time) time.Time {
	fromTrunc := from.UTC().Truncate(24 * time.Hour)
	toTrunc := to.UTC().Truncate(24 * time.Hour)
	if fromTrunc.Equal(toTrunc) {
		return from.UTC()
	}
	c.logger.Warn("opensky time window spans multiple UTC days; clamped to single day",
		"from_original", from.UTC(), "from_clamped", toTrunc, "to", to.UTC())
	return toTrunc
}

// ensureTimeout wraps ctx with defaultRequestTimeout if ctx has no deadline.
func ensureTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultRequestTimeout)
}
