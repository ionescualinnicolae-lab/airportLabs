// Package config loads and validates the typed runtime configuration.
//
// Sources, in precedence order: process environment variables, then a `.env`
// file in the working directory (development convenience). All required values
// are validated at startup; missing or malformed values produce a single error
// listing every offender, never a partial Config.
package config

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// Config is the fully-typed view of runtime configuration. Downstream code
// receives a `*Config` only when validation passed, so no nil checks are
// needed on its fields.
type Config struct {
	OpenSky    OpenSkyConfig
	Allocation AllocationConfig
	Mongo      MongoConfig
	Redis      RedisConfig
	Cron       CronConfig
	LogLevel   string
}

type OpenSkyConfig struct {
	ClientID       string
	ClientSecret   string
	TokenURL       string
	BaseURL        string
	AirportICAO    string
	LookbackWindow time.Duration
}

type AllocationConfig struct {
	Duration  time.Duration
	GateCount int
}

type MongoConfig struct {
	URI      string
	Database string
	Timeout  time.Duration
}

type RedisConfig struct {
	Addr            string
	Password        string
	DB              int
	LockTTL         time.Duration
	OpenSkyCacheTTL time.Duration
}

type CronConfig struct {
	AllocatorInterval time.Duration
	ReporterInterval  time.Duration
}

// Load reads configuration from `path` (typically ".env") if the file exists,
// overlays process environment variables, and returns a validated Config.
//
// On validation failure the returned error is a multi-error listing every
// missing or malformed field — callers should print it verbatim to stderr.
func Load(path string) (*Config, error) {
	v := viper.New()
	v.SetConfigFile(path)
	v.SetConfigType("env")
	// Non-existent .env is fine in production; only complain about real read
	// errors (malformed file, permission denied).
	if err := v.ReadInConfig(); err != nil {
		var notFound viper.ConfigFileNotFoundError
		if !errors.As(err, &notFound) {
			// Stat-based "file does not exist" is also OK; viper surfaces a
			// generic *fs.PathError when SetConfigFile points at a missing file.
			if !strings.Contains(err.Error(), "no such file") {
				return nil, fmt.Errorf("reading config file %q: %w", path, err)
			}
		}
	}
	v.AutomaticEnv()

	defaults(v)

	cfg := &Config{
		OpenSky: OpenSkyConfig{
			ClientID:       v.GetString("OPENSKY_CLIENT_ID"),
			ClientSecret:   v.GetString("OPENSKY_CLIENT_SECRET"),
			TokenURL:       v.GetString("OPENSKY_TOKEN_URL"),
			BaseURL:        v.GetString("OPENSKY_BASE_URL"),
			AirportICAO:    v.GetString("OPENSKY_AIRPORT_ICAO"),
			LookbackWindow: v.GetDuration("OPENSKY_LOOKBACK_HOURS"),
		},
		Allocation: AllocationConfig{
			Duration:  v.GetDuration("ALLOCATION_DURATION"),
			GateCount: v.GetInt("ALLOCATION_GATE_COUNT"),
		},
		Mongo: MongoConfig{
			URI:      v.GetString("MONGO_URI"),
			Database: v.GetString("MONGO_DATABASE"),
			Timeout:  v.GetDuration("MONGO_TIMEOUT"),
		},
		Redis: RedisConfig{
			Addr:            v.GetString("REDIS_ADDR"),
			Password:        v.GetString("REDIS_PASSWORD"),
			DB:              v.GetInt("REDIS_DB"),
			LockTTL:         v.GetDuration("REDIS_LOCK_TTL"),
			OpenSkyCacheTTL: v.GetDuration("REDIS_OPENSKY_CACHE_TTL"),
		},
		Cron: CronConfig{
			AllocatorInterval: v.GetDuration("CRON_ALLOCATOR_INTERVAL"),
			ReporterInterval:  v.GetDuration("CRON_REPORTER_INTERVAL"),
		},
		LogLevel: v.GetString("LOG_LEVEL"),
	}

	if err := validate(cfg, v); err != nil {
		return nil, err
	}
	return cfg, nil
}

// defaults applies the same baseline defaults as `.env.example` so a missing
// value in the environment behaves identically to a missing line in the file.
func defaults(v *viper.Viper) {
	v.SetDefault("OPENSKY_TOKEN_URL", "https://auth.opensky-network.org/auth/realms/opensky-network/protocol/openid-connect/token")
	v.SetDefault("OPENSKY_BASE_URL", "https://opensky-network.org/api")
	v.SetDefault("OPENSKY_AIRPORT_ICAO", "EDDF")
	v.SetDefault("OPENSKY_LOOKBACK_HOURS", "2h")
	v.SetDefault("ALLOCATION_DURATION", "1h30m")
	v.SetDefault("ALLOCATION_GATE_COUNT", 20)
	v.SetDefault("MONGO_URI", "mongodb://mongo:27017")
	v.SetDefault("MONGO_DATABASE", "airportlabs")
	v.SetDefault("MONGO_TIMEOUT", "10s")
	v.SetDefault("REDIS_ADDR", "redis:6379")
	v.SetDefault("REDIS_DB", 0)
	v.SetDefault("REDIS_LOCK_TTL", "30s")
	v.SetDefault("REDIS_OPENSKY_CACHE_TTL", "60s")
	v.SetDefault("CRON_ALLOCATOR_INTERVAL", "1m")
	v.SetDefault("CRON_REPORTER_INTERVAL", "5m")
	v.SetDefault("LOG_LEVEL", "info")
}

// validate accumulates every error encountered so the operator gets a complete
// picture in one shot, not one missing var per restart.
func validate(c *Config, v *viper.Viper) error {
	var problems []string

	requireStr := func(name, value string) {
		if strings.TrimSpace(value) == "" {
			problems = append(problems, name+" is required")
		}
	}
	requireDur := func(name string, value time.Duration) {
		if value <= 0 {
			problems = append(problems, name+" must be a positive duration (e.g. 90m, 1h30m, 5s) — got "+v.GetString(name))
		}
	}
	requirePosInt := func(name string, value int) {
		if value <= 0 {
			problems = append(problems, name+" must be a positive integer — got "+v.GetString(name))
		}
	}

	requireStr("OPENSKY_CLIENT_ID", c.OpenSky.ClientID)
	requireStr("OPENSKY_CLIENT_SECRET", c.OpenSky.ClientSecret)
	requireStr("OPENSKY_TOKEN_URL", c.OpenSky.TokenURL)
	requireStr("OPENSKY_BASE_URL", c.OpenSky.BaseURL)
	requireStr("OPENSKY_AIRPORT_ICAO", c.OpenSky.AirportICAO)
	requireDur("OPENSKY_LOOKBACK_HOURS", c.OpenSky.LookbackWindow)

	requireDur("ALLOCATION_DURATION", c.Allocation.Duration)
	requirePosInt("ALLOCATION_GATE_COUNT", c.Allocation.GateCount)

	requireStr("MONGO_URI", c.Mongo.URI)
	requireStr("MONGO_DATABASE", c.Mongo.Database)
	requireDur("MONGO_TIMEOUT", c.Mongo.Timeout)

	requireStr("REDIS_ADDR", c.Redis.Addr)
	requireDur("REDIS_LOCK_TTL", c.Redis.LockTTL)
	requireDur("REDIS_OPENSKY_CACHE_TTL", c.Redis.OpenSkyCacheTTL)

	requireDur("CRON_ALLOCATOR_INTERVAL", c.Cron.AllocatorInterval)
	requireDur("CRON_REPORTER_INTERVAL", c.Cron.ReporterInterval)

	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		problems = append(problems, "LOG_LEVEL must be one of debug|info|warn|error — got "+c.LogLevel)
	}

	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
}
