package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requiredEnv is the minimum set a caller must supply for Load to succeed
// (everything else has a sensible default).
func requiredEnv() map[string]string {
	return map[string]string{
		"OPENSKY_CLIENT_ID":     "abc",
		"OPENSKY_CLIENT_SECRET": "shh",
	}
}

func setEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

func TestLoad_AllRequiredVarsSet(t *testing.T) {
	setEnv(t, requiredEnv())
	// Override a couple of optionals to verify they propagate, including a
	// human-readable duration string.
	t.Setenv("ALLOCATION_DURATION", "45m")
	t.Setenv("CRON_ALLOCATOR_INTERVAL", "30s")
	t.Setenv("REDIS_DB", "3")

	cfg, err := config.Load("/no/such/file.env")
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "abc", cfg.OpenSky.ClientID)
	assert.Equal(t, "shh", cfg.OpenSky.ClientSecret)
	assert.Equal(t, "EDDF", cfg.OpenSky.AirportICAO)
	assert.Equal(t, 2*time.Hour, cfg.OpenSky.LookbackWindow)

	assert.Equal(t, 45*time.Minute, cfg.Allocation.Duration)
	assert.Equal(t, 20, cfg.Allocation.GateCount)

	assert.Equal(t, "mongodb://mongo:27017", cfg.Mongo.URI)
	assert.Equal(t, "airportlabs", cfg.Mongo.Database)
	assert.Equal(t, 10*time.Second, cfg.Mongo.Timeout)

	assert.Equal(t, "redis:6379", cfg.Redis.Addr)
	assert.Equal(t, 3, cfg.Redis.DB)
	assert.Equal(t, 30*time.Second, cfg.Redis.LockTTL)
	assert.Equal(t, time.Minute, cfg.Redis.OpenSkyCacheTTL)

	assert.Equal(t, 30*time.Second, cfg.Cron.AllocatorInterval)
	assert.Equal(t, 5*time.Minute, cfg.Cron.ReporterInterval)

	assert.Equal(t, "info", cfg.LogLevel)
}

func TestLoad_MissingClientIDReportsField(t *testing.T) {
	// Only client secret set — client_id intentionally absent.
	setEnv(t, map[string]string{"OPENSKY_CLIENT_SECRET": "shh"})

	cfg, err := config.Load("/no/such/file.env")
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.Contains(t, err.Error(), "OPENSKY_CLIENT_ID")
}

func TestLoad_InvalidDurationReportsField(t *testing.T) {
	setEnv(t, requiredEnv())
	// Garbage string — viper.GetDuration returns 0 for unparseable input,
	// which validate flags as "must be a positive duration".
	t.Setenv("ALLOCATION_DURATION", "not-a-duration")

	cfg, err := config.Load("/no/such/file.env")
	require.Error(t, err)
	assert.Nil(t, cfg)
	msg := err.Error()
	assert.True(t, strings.Contains(msg, "ALLOCATION_DURATION"),
		"error must mention ALLOCATION_DURATION, got: %s", msg)
}
