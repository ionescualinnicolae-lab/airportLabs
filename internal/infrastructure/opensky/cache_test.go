package opensky

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
)

// fakeFlightSource is a domain.FlightSource stub that counts GetArrivals
// invocations. Used to assert cache hit vs. miss behavior.
type fakeFlightSource struct {
	calls  int
	result []domain.Flight
	err    error
}

func (f *fakeFlightSource) GetArrivals(_ context.Context, _ string, _, _ time.Time) ([]domain.Flight, error) {
	f.calls++
	return f.result, f.err
}

// newTestCachedClient spins up an in-process miniredis server and returns a
// CachedClient wired to it. Cleanup is registered with t.Cleanup.
func newTestCachedClient(t *testing.T, inner domain.FlightSource, ttl time.Duration) (*CachedClient, *miniredis.Miniredis) {
	t.Helper()
	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)

	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	return NewCachedClient(inner, rdb, ttl, slog.Default()), mr
}

func TestCachedClient_FirstCallHitsInner(t *testing.T) {
	inner := &fakeFlightSource{result: []domain.Flight{{ICAO24: "abc123"}}}
	cached, _ := newTestCachedClient(t, inner, time.Minute)

	from := time.Unix(1714291200, 0).UTC()
	to := from.Add(2 * time.Hour)

	flights, err := cached.GetArrivals(context.Background(), "EDDF", from, to)
	require.NoError(t, err)
	require.Len(t, flights, 1)
	assert.Equal(t, "abc123", flights[0].ICAO24)
	assert.Equal(t, 1, inner.calls)
}

func TestCachedClient_SecondCallUsesCache(t *testing.T) {
	inner := &fakeFlightSource{result: []domain.Flight{{ICAO24: "abc123"}}}
	cached, _ := newTestCachedClient(t, inner, time.Minute)

	from := time.Unix(1714291200, 0).UTC()
	to := from.Add(2 * time.Hour)

	_, err := cached.GetArrivals(context.Background(), "EDDF", from, to)
	require.NoError(t, err)

	flights, err := cached.GetArrivals(context.Background(), "EDDF", from, to)
	require.NoError(t, err)
	require.Len(t, flights, 1)
	assert.Equal(t, 1, inner.calls, "inner should only be called once; second call must hit cache")
}

func TestCachedClient_AfterTTLHitsInnerAgain(t *testing.T) {
	const ttl = 30 * time.Second
	inner := &fakeFlightSource{result: []domain.Flight{{ICAO24: "abc123"}}}
	cached, mr := newTestCachedClient(t, inner, ttl)

	from := time.Unix(1714291200, 0).UTC()
	to := from.Add(2 * time.Hour)

	_, err := cached.GetArrivals(context.Background(), "EDDF", from, to)
	require.NoError(t, err)
	assert.Equal(t, 1, inner.calls)

	mr.FastForward(ttl + time.Second) // expire the cached entry

	_, err = cached.GetArrivals(context.Background(), "EDDF", from, to)
	require.NoError(t, err)
	assert.Equal(t, 2, inner.calls, "inner must be called again after TTL expires")
}

func TestCachedClient_DifferentAirportCacheMiss(t *testing.T) {
	inner := &fakeFlightSource{result: []domain.Flight{{ICAO24: "abc123"}}}
	cached, _ := newTestCachedClient(t, inner, time.Minute)

	from := time.Unix(1714291200, 0).UTC()
	to := from.Add(2 * time.Hour)

	_, err := cached.GetArrivals(context.Background(), "EDDF", from, to)
	require.NoError(t, err)

	_, err = cached.GetArrivals(context.Background(), "EHAM", from, to) // different airport
	require.NoError(t, err)

	assert.Equal(t, 2, inner.calls, "different airport must produce a different cache key (miss)")
}
