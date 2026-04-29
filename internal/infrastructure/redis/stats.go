package redis

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const statsKeyPrefix = "stats:allocations"

// StatsRecorder increments and reads daily allocation counters stored as
// plain Redis INCR keys. Keys are dated in UTC so DST never shifts the
// boundary (NFR-8).
//
// Key format:
//
//	stats:allocations:success:YYYY-MM-DD
//	stats:allocations:exception:<reason>:YYYY-MM-DD
type StatsRecorder struct {
	rdb *redis.Client
}

// NewStatsRecorder constructs a StatsRecorder backed by the provided client.
func NewStatsRecorder(rdb *redis.Client) *StatsRecorder {
	return &StatsRecorder{rdb: rdb}
}

// IncAllocationSuccess increments the daily success counter.
func (s *StatsRecorder) IncAllocationSuccess(ctx context.Context) {
	key := fmt.Sprintf("%s:success:%s", statsKeyPrefix, today())
	s.rdb.Incr(ctx, key) //nolint:errcheck — fire-and-forget counter
}

// IncAllocationException increments the daily counter for the given exception
// reason (e.g. "no_free_gate", "all_candidates_raced", "opensky_error").
func (s *StatsRecorder) IncAllocationException(ctx context.Context, reason string) {
	key := fmt.Sprintf("%s:exception:%s:%s", statsKeyPrefix, reason, today())
	s.rdb.Incr(ctx, key) //nolint:errcheck
}

// GetTodayCounters reads success and all exception counters for today.
// Missing keys are treated as 0 (normal on the first tick of the day).
func (s *StatsRecorder) GetTodayCounters(ctx context.Context) (success int64, exceptions map[string]int64, err error) {
	date := today()
	successKey := fmt.Sprintf("%s:success:%s", statsKeyPrefix, date)

	// Fetch the success counter.
	val, err := s.rdb.Get(ctx, successKey).Int64()
	if err != nil && err != redis.Nil {
		return 0, nil, fmt.Errorf("reading success counter: %w", err)
	}
	success = val

	// Scan for all exception keys for today.
	pattern := fmt.Sprintf("%s:exception:*:%s", statsKeyPrefix, date)
	keys, err := s.rdb.Keys(ctx, pattern).Result()
	if err != nil {
		return 0, nil, fmt.Errorf("scanning exception keys: %w", err)
	}

	exceptions = make(map[string]int64, len(keys))
	for _, k := range keys {
		v, err := s.rdb.Get(ctx, k).Int64()
		if err != nil && err != redis.Nil {
			return 0, nil, fmt.Errorf("reading exception counter %q: %w", k, err)
		}
		reason := extractReason(k, date)
		exceptions[reason] = v
	}
	return success, exceptions, nil
}

// today returns the current UTC date as "YYYY-MM-DD".
func today() string {
	return time.Now().UTC().Format("2006-01-02")
}

// extractReason strips the prefix and date suffix from a stats key, leaving
// only the exception reason token.
//
//	"stats:allocations:exception:no_free_gate:2026-04-28" → "no_free_gate"
func extractReason(key, date string) string {
	prefix := fmt.Sprintf("%s:exception:", statsKeyPrefix)
	suffix := ":" + date
	r := strings.TrimPrefix(key, prefix)
	r = strings.TrimSuffix(r, suffix)
	return r
}
