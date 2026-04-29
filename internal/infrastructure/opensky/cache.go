package opensky

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
)

// CachedClient decorates any domain.FlightSource with a Redis-backed response
// cache. Cache misses and corrupt cache entries fall through to the inner
// source transparently (CONS-3). Cache write failures are logged but never
// prevent the caller from receiving data (best-effort write).
type CachedClient struct {
	inner  domain.FlightSource
	rdb    *redis.Client
	ttl    time.Duration
	logger *slog.Logger
}

// NewCachedClient wraps inner with a Redis cache keyed by
// (airport, from.Unix(), to.Unix()) with the given TTL.
// Wiring: opensky.NewCachedClient(opensky.New(cfg, logger), rdb, cfg.Redis.OpenSkyCacheTTL, logger).
func NewCachedClient(inner domain.FlightSource, rdb *redis.Client, ttl time.Duration, logger *slog.Logger) *CachedClient {
	return &CachedClient{inner: inner, rdb: rdb, ttl: ttl, logger: logger}
}

// GetArrivals returns cached flights when available; on cache miss or corrupt
// entry it delegates to the inner source, writes the result to Redis, and
// returns it. Implements domain.FlightSource.
func (c *CachedClient) GetArrivals(ctx context.Context, airport string, from, to time.Time) ([]domain.Flight, error) {
	key := fmt.Sprintf("opensky:arrivals:%s:%d:%d", airport, from.Unix(), to.Unix())

	if raw, err := c.rdb.Get(ctx, key).Bytes(); err == nil {
		var cached []domain.Flight
		if json.Unmarshal(raw, &cached) == nil {
			c.logger.Info("opensky cache hit: using cached arrivals (no API call needed)",
				"airport", airport,
				"cached_flights", len(cached),
				"cache_ttl", c.ttl.String(),
			)
			return cached, nil
		}
		c.logger.Warn("opensky cached data is unreadable, re-fetching from API",
			"airport", airport,
			"key", key,
		)
	} else {
		c.logger.Info("opensky cache miss: fetching fresh arrivals from API",
			"airport", airport,
		)
	}

	flights, err := c.inner.GetArrivals(ctx, airport, from, to)
	if err != nil {
		return nil, err
	}

	if raw, err := json.Marshal(flights); err == nil {
		if setErr := c.rdb.Set(ctx, key, raw, c.ttl).Err(); setErr != nil {
			c.logger.Warn("opensky cache write failed", "key", key, "error", setErr)
		} else {
			c.logger.Debug("opensky arrivals cached",
				"airport", airport,
				"flights", len(flights),
				"ttl", c.ttl.String(),
			)
		}
	}
	return flights, nil
}
