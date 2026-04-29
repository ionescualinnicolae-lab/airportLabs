//go:build integration

// Scenarios in this file:
//
//	6 — OpenSky 404: mock returns empty slice → 0 fetched, 0 exceptions, no Redis keys.
//	8 — Cache hit: fixed clock ensures both Execute calls share the same cache key;
//	    the mock is called exactly once, the second call is served from Redis.
package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Scenario 6 — OpenSky 404: mock returns ([], nil) simulating a no-arrivals window.
//
// The real opensky.Client converts HTTP 404 → ([]Flight{}, nil). Our mock does
// the same by returning an empty slice. The allocator must treat this as a
// normal tick with 0 flights: no exceptions, no Redis keys written.
func TestOpenSky_NoArrivalsWindow(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() { clearAllocations(t); clearRedisStats(t) })

	g := buildDIGraph(t, newMockOpenSky(nil, nil)) // nil slice = 0 flights, nil error

	res, err := g.AllocateUC.Execute(context.Background(), "EDDF")

	require.NoError(t, err)
	assert.Equal(t, 0, res.Fetched)
	assert.Equal(t, 0, res.Allocated)
	assert.Empty(t, res.Exceptions)

	assert.Equal(t, int64(0), countAllocations(t))

	// No stats keys must be created — neither success nor exception.
	successKey := fmt.Sprintf("stats:allocations:success:%s", todayKey())
	assert.Equal(t, int64(0), getRedisInt(t, successKey))
}

// Scenario 8 — Cache hit: the mock is called exactly once across two Execute calls.
//
// With a fixed clock (nowFn), both calls compute the same (from, to) window.
// The CachedClient writes the result to Redis after the first call; the second
// call resolves from cache without hitting the mock.
//
// The second Execute finds the flight already allocated (idempotency check) and
// returns SkippedIdempotent=1 — confirming the cached data is used correctly.
func TestOpenSky_CacheHit(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() { clearAllocations(t); clearRedisStats(t) })

	mock := newMockOpenSky(oneFlight, nil)
	g := buildDIGraph(t, mock)

	// Fix the clock so both Execute calls use the same (from, to) → same cache key.
	fixedNow := time.Now().UTC()
	g.AllocateUC.WithNow(func() time.Time { return fixedNow })

	ctx := context.Background()

	// First call: cache miss → mock called, flight allocated.
	res1, err := g.AllocateUC.Execute(ctx, "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 1, res1.Allocated)
	assert.Equal(t, 1, mock.CallCount(), "first Execute must call the mock once")

	// Second call: cache hit → mock NOT called; flight found via idempotency.
	res2, err := g.AllocateUC.Execute(ctx, "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 0, res2.Allocated)
	assert.Equal(t, 1, res2.SkippedIdempotent)
	assert.Equal(t, 1, mock.CallCount(), "second Execute must serve from cache — mock call count stays at 1")
}
