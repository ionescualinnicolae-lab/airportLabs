package domain

import "time"

// Flight is the projection of an OpenSky arrival relevant to allocation.
// All times are UTC (NFR-8).
type Flight struct {
	ICAO24     string
	Callsign   string
	FirstSeen  time.Time
	LastSeen   time.Time
	DepAirport string
	ArrAirport string
}

// ObservedAt is the canonical timestamp T used by the allocator: the
// moment the arrival was observed. The allocation window is [T, T+D).
func (f Flight) ObservedAt() time.Time { return f.LastSeen }
