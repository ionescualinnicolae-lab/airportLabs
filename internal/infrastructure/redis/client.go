// Package redis holds the Redis infrastructure: client bootstrap, distributed
// lock (Redlock via redsync), and daily stats counters. All three are
// consumed by the application layer through interfaces defined there —
// the concrete Redis types never cross the port boundary (NFR-7).
package redis

import (
	"context"
	"fmt"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	"github.com/redis/go-redis/v9"
)

// New dials Redis at cfg.Addr, PINGs it, and returns the connected client.
// The caller is responsible for closing the client on shutdown.
func New(cfg config.RedisConfig) (*redis.Client, error) {
	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.Addr,
		Password: cfg.Password,
		DB:       cfg.DB,
	})
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("pinging redis at %q: %w", cfg.Addr, err)
	}
	return rdb, nil
}
