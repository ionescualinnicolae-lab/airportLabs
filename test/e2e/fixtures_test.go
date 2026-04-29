//go:build integration

package e2e

import (
	"time"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
)

// staticFlightT is the fixed ObservedAt (= lastSeen) used by static fixtures.
// All static flights use lastSeen = 1745826000 (2026-04-28 21:00:00 UTC).
var staticFlightT = time.Unix(1745826000, 0).UTC()

// threeArrivals is the happy-path fixture: 3 flights with distinct ICAO24 and lastSeen.
// lastSeen values differ by seconds so each flight has a unique ObservedAt and
// no idempotency collision occurs between them.
var threeArrivals = []domain.Flight{
	{
		ICAO24:     "3c6468",
		Callsign:   "CFG4086",
		FirstSeen:  time.Unix(1745824232, 0).UTC(),
		LastSeen:   time.Unix(1745827117, 0).UTC(),
		DepAirport: "EDDB",
		ArrAirport: "EDDF",
	},
	{
		ICAO24:     "3c664e",
		Callsign:   "DLH97F",
		FirstSeen:  time.Unix(1745820636, 0).UTC(),
		LastSeen:   time.Unix(1745827018, 0).UTC(),
		DepAirport: "LEBL",
		ArrAirport: "EDDF",
	},
	{
		ICAO24:     "3c6426",
		Callsign:   "CFG4180",
		FirstSeen:  time.Unix(1745823620, 0).UTC(),
		LastSeen:   time.Unix(1745826940, 0).UTC(),
		DepAirport: "EDDH",
		ArrAirport: "EDDF",
	},
}

// oneFlight is a single-flight fixture with lastSeen = staticFlightT.
var oneFlight = []domain.Flight{
	{
		ICAO24:     "abc123",
		Callsign:   "BAW123",
		FirstSeen:  time.Unix(1745820000, 0).UTC(),
		LastSeen:   staticFlightT,
		DepAirport: "EGLL",
		ArrAirport: "EDDF",
	},
}

// dynamicFlight returns a flight whose lastSeen is time.Now() - offset.
// Used when the allocation window must include the current moment so the reporter
// can list the flight in CurrentlyOccupied (OccupiesFrom <= now < OccupiesUntil).
func dynamicFlight(icao24, callsign string, offset time.Duration) domain.Flight {
	lastSeen := time.Now().UTC().Add(-offset)
	return domain.Flight{
		ICAO24:     icao24,
		Callsign:   callsign,
		FirstSeen:  lastSeen.Add(-time.Hour),
		LastSeen:   lastSeen,
		DepAirport: "EGLL",
		ArrAirport: "EDDF",
	}
}

// twoDynamicArrivals returns 2 flights with lastSeen ≈ now-30min and now-31min.
// Allocation window [lastSeen, lastSeen+90min) straddles now → reporter sees them.
func twoDynamicArrivals() []domain.Flight {
	return []domain.Flight{
		dynamicFlight("dyn001", "DLH97F", 30*time.Minute),
		dynamicFlight("dyn002", "CFG4086", 31*time.Minute),
	}
}

// fiveDynamicArrivals returns 5 flights, each with a distinct lastSeen ≈ now-30..34min.
func fiveDynamicArrivals() []domain.Flight {
	return []domain.Flight{
		dynamicFlight("dyn001", "BAW001", 30*time.Minute),
		dynamicFlight("dyn002", "BAW002", 31*time.Minute),
		dynamicFlight("dyn003", "BAW003", 32*time.Minute),
		dynamicFlight("dyn004", "BAW004", 33*time.Minute),
		dynamicFlight("dyn005", "BAW005", 34*time.Minute),
	}
}
