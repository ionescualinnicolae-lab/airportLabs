package redis

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-redsync/redsync/v4"
	"github.com/go-redsync/redsync/v4/redis/goredis/v9"
	goredislib "github.com/redis/go-redis/v9"
)

// SchedulerLock wraps redsync to provide a single-attempt distributed lock.
// A contended lock is treated as "another replica is doing the work" and
// is therefore NOT an error from the caller's perspective (DESIGN §6.1).
type SchedulerLock struct {
	rs *redsync.Redsync
}

// NewSchedulerLock constructs a SchedulerLock backed by the provided client.
func NewSchedulerLock(rdb *goredislib.Client) *SchedulerLock {
	pool := goredis.NewPool(rdb)
	return &SchedulerLock{rs: redsync.New(pool)}
}

// WithLock tries to acquire a Redlock mutex named `name` with the given TTL
// (single attempt). If the lock is already held by another instance the
// function returns nil — the tick is simply skipped. If `fn` returns an
// error, that error is propagated after releasing the lock.
func (l *SchedulerLock) WithLock(ctx context.Context, name string, ttl time.Duration, fn func() error) error {
	mu := l.rs.NewMutex(name,
		redsync.WithExpiry(ttl),
		redsync.WithTries(1),
	)
	if err := mu.LockContext(ctx); err != nil {
		// ErrFailed means contention (another holder) — not a real error.
		if errors.Is(err, redsync.ErrFailed) {
			return nil
		}
		return fmt.Errorf("acquiring lock %q: %w", name, err)
	}
	defer mu.UnlockContext(ctx) //nolint:errcheck

	return fn()
}
