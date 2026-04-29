package opensky

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetArrivals_Success(t *testing.T) {
	dtos := []flightDataDTO{
		{
			Icao24:              "3c6589",
			FirstSeen:           1714290000,
			LastSeen:            1714293600,
			EstDepartureAirport: ptr("EHAM"),
			EstArrivalAirport:   ptr("EDDF"),
			Callsign:            ptr("DLH123  "), // trailing spaces should be trimmed
		},
	}
	srv := httptest.NewServer(jsonHandler(http.StatusOK, dtos))
	defer srv.Close()

	client := newWithHTTPClient(srv.URL, srv.Client(), slog.Default())
	from := time.Unix(1714291200, 0).UTC()
	to := from.Add(2 * time.Hour)

	flights, err := client.GetArrivals(context.Background(), "EDDF", from, to)
	require.NoError(t, err)
	require.Len(t, flights, 1)
	assert.Equal(t, "3c6589", flights[0].ICAO24)
	assert.Equal(t, "DLH123", flights[0].Callsign)
	assert.Equal(t, "EDDF", flights[0].ArrAirport)
	assert.Equal(t, "EHAM", flights[0].DepAirport)
	assert.Equal(t, time.Unix(1714290000, 0).UTC(), flights[0].FirstSeen)
	assert.Equal(t, time.Unix(1714293600, 0).UTC(), flights[0].LastSeen)
}

func TestGetArrivals_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := newWithHTTPClient(srv.URL, srv.Client(), slog.Default())
	today := time.Now().UTC().Truncate(24 * time.Hour)

	flights, err := client.GetArrivals(context.Background(), "EDDF", today, today.Add(2*time.Hour))
	require.NoError(t, err)
	assert.NotNil(t, flights)
	assert.Empty(t, flights)
}

func TestGetArrivals_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := newWithHTTPClient(srv.URL, srv.Client(), slog.Default())
	today := time.Now().UTC().Truncate(24 * time.Hour)

	_, err := client.GetArrivals(context.Background(), "EDDF", today, today.Add(2*time.Hour))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "500")
}

func TestGetArrivals_NullCallsignDropped(t *testing.T) {
	dtos := []flightDataDTO{
		{
			Icao24:            "null1",
			LastSeen:          1714293600,
			EstArrivalAirport: ptr("EDDF"),
			Callsign:          nil, // should be dropped
		},
		{
			Icao24:            "ok1",
			LastSeen:          1714293600,
			EstArrivalAirport: ptr("EDDF"),
			Callsign:          ptr("LH100"),
		},
	}
	srv := httptest.NewServer(jsonHandler(http.StatusOK, dtos))
	defer srv.Close()

	client := newWithHTTPClient(srv.URL, srv.Client(), slog.Default())
	from := time.Unix(1714291200, 0).UTC()
	to := from.Add(2 * time.Hour)

	flights, err := client.GetArrivals(context.Background(), "EDDF", from, to)
	require.NoError(t, err)
	require.Len(t, flights, 1)
	assert.Equal(t, "ok1", flights[0].ICAO24)
}

func TestGetArrivals_NullArrivalAirportDropped(t *testing.T) {
	dtos := []flightDataDTO{
		{
			Icao24:            "null2",
			LastSeen:          1714293600,
			EstArrivalAirport: nil, // should be dropped
			Callsign:          ptr("LH200"),
		},
		{
			Icao24:            "ok2",
			LastSeen:          1714293600,
			EstArrivalAirport: ptr("EDDF"),
			Callsign:          ptr("LH300"),
		},
	}
	srv := httptest.NewServer(jsonHandler(http.StatusOK, dtos))
	defer srv.Close()

	client := newWithHTTPClient(srv.URL, srv.Client(), slog.Default())
	from := time.Unix(1714291200, 0).UTC()
	to := from.Add(2 * time.Hour)

	flights, err := client.GetArrivals(context.Background(), "EDDF", from, to)
	require.NoError(t, err)
	require.Len(t, flights, 1)
	assert.Equal(t, "ok2", flights[0].ICAO24)
}

func TestGetArrivals_WindowClampedToSingleDay(t *testing.T) {
	// from is yesterday, to is today → should be clamped to today midnight
	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	yesterday := today.Add(-24 * time.Hour)

	var receivedBegin string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedBegin = r.URL.Query().Get("begin")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	client := newWithHTTPClient(srv.URL, srv.Client(), slog.Default())
	_, err := client.GetArrivals(context.Background(), "EDDF", yesterday, now)
	require.NoError(t, err)

	// The begin parameter must equal today's midnight Unix timestamp
	assert.Equal(t, strconv.FormatInt(today.Unix(), 10), receivedBegin)
}

// --- helpers ---

func ptr[T any](v T) *T { return &v }

func jsonHandler(status int, body any) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	})
}
