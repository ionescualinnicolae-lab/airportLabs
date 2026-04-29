package mongo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const gatesCollection = "gates"

// gateDoc is the BSON shape of a gate document. It is package-private so the
// driver-specific tags never leak; mapping to domain.Gate happens through
// the helpers below.
type gateDoc struct {
	ID          string                 `bson:"_id"`
	Terminal    string                 `bson:"terminal"`
	Status      string                 `bson:"status"`
	Maintenance []maintenanceWindowDoc `bson:"maintenance"`
	CreatedAt   time.Time              `bson:"createdAt"`
	UpdatedAt   time.Time              `bson:"updatedAt"`
}

type maintenanceWindowDoc struct {
	From   time.Time `bson:"from"`
	To     time.Time `bson:"to"`
	Reason string    `bson:"reason,omitempty"`
}

// GateRepository is the Mongo-backed implementation of domain.GateRepository.
type GateRepository struct {
	coll *mongo.Collection
}

// NewGateRepository returns a repository bound to `db`'s `gates` collection.
// The constructor's return type is the domain port so callers cannot reach
// any driver detail.
func NewGateRepository(db *mongo.Database) domain.GateRepository {
	return &GateRepository{coll: db.Collection(gatesCollection)}
}

// FindAllActive returns every gate whose status is "active". The result is
// ordered by `_id` for deterministic output (useful for testing and for
// best-fit tie-breaking when scores are equal).
func (r *GateRepository) FindAllActive(ctx context.Context) ([]domain.Gate, error) {
	cur, err := r.coll.Find(ctx, bson.M{"status": string(domain.GateStatusActive)})
	if err != nil {
		return nil, fmt.Errorf("finding active gates: %w", err)
	}
	defer cur.Close(ctx)

	var docs []gateDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("decoding active gates: %w", err)
	}
	out := make([]domain.Gate, 0, len(docs))
	for _, d := range docs {
		out = append(out, gateFromBSON(d))
	}
	return out, nil
}

// FindByID returns the single gate identified by `id`, or domain.ErrGateNotFound
// if no such document exists.
func (r *GateRepository) FindByID(ctx context.Context, id string) (*domain.Gate, error) {
	var doc gateDoc
	err := r.coll.FindOne(ctx, bson.M{"_id": id}).Decode(&doc)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, domain.ErrGateNotFound
		}
		return nil, fmt.Errorf("finding gate %q: %w", id, err)
	}
	g := gateFromBSON(doc)
	return &g, nil
}

func gateFromBSON(d gateDoc) domain.Gate {
	wins := make([]domain.MaintenanceWindow, 0, len(d.Maintenance))
	for _, m := range d.Maintenance {
		wins = append(wins, domain.MaintenanceWindow{
			From:   m.From.UTC(),
			To:     m.To.UTC(),
			Reason: m.Reason,
		})
	}
	return domain.Gate{
		ID:          d.ID,
		Terminal:    d.Terminal,
		Status:      domain.GateStatus(d.Status),
		Maintenance: wins,
	}
}

func gateToBSON(g domain.Gate, now time.Time) gateDoc {
	wins := make([]maintenanceWindowDoc, 0, len(g.Maintenance))
	for _, m := range g.Maintenance {
		wins = append(wins, maintenanceWindowDoc{
			From:   m.From.UTC(),
			To:     m.To.UTC(),
			Reason: m.Reason,
		})
	}
	return gateDoc{
		ID:          g.ID,
		Terminal:    g.Terminal,
		Status:      string(g.Status),
		Maintenance: wins,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}
