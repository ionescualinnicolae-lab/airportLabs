// Package mongo holds the MongoDB infrastructure: connection bootstrap,
// repositories implementing domain ports, and (in a sibling file) the
// migration / seed routine. BSON details and driver types stay inside this
// package so they never leak across the port boundary (NFR-7).
package mongo

import (
	"context"
	"fmt"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Connect dials the MongoDB instance described by `cfg.Mongo`, pings it, and
// returns the client and the pre-resolved database handle.
//
// The supplied context is used for the connect+ping round-trip. The caller
// is responsible for closing the client (e.g. on shutdown of the `serve`
// command).
func Connect(ctx context.Context, cfg config.MongoConfig) (*mongo.Client, *mongo.Database, error) {
	connectCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	opts := options.Client().
		ApplyURI(cfg.URI).
		SetConnectTimeout(cfg.Timeout).
		SetServerSelectionTimeout(cfg.Timeout)

	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to mongo at %q: %w", cfg.URI, err)
	}
	if err := client.Ping(connectCtx, nil); err != nil {
		// Best-effort cleanup so a failed bootstrap does not leak the client.
		_ = client.Disconnect(context.Background())
		return nil, nil, fmt.Errorf("pinging mongo at %q: %w", cfg.URI, err)
	}
	return client, client.Database(cfg.Database), nil
}
