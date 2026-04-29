package opensky

import (
	"strings"
	"time"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
)

// flightDataDTO is the raw JSON shape returned by GET /flights/arrival.
// It is strictly private to this package (REQ-NFR-7).
type flightDataDTO struct {
	Icao24              string  `json:"icao24"`
	FirstSeen           int64   `json:"firstSeen"`
	LastSeen            int64   `json:"lastSeen"`
	EstDepartureAirport *string `json:"estDepartureAirport"`
	EstArrivalAirport   *string `json:"estArrivalAirport"`
	Callsign            *string `json:"callsign"`
}

// toDomain maps the DTO to a domain.Flight. Returns false when the record
// should be dropped: null callsign, empty callsign, or null arrivalAirport
// (REQ-FR-2 data integrity).
func (d flightDataDTO) toDomain() (domain.Flight, bool) {
	if d.Callsign == nil || d.EstArrivalAirport == nil {
		return domain.Flight{}, false
	}
	callsign := strings.TrimSpace(*d.Callsign)
	if callsign == "" {
		return domain.Flight{}, false
	}
	return domain.Flight{
		ICAO24:     d.Icao24,
		Callsign:   callsign,
		FirstSeen:  time.Unix(d.FirstSeen, 0).UTC(),
		LastSeen:   time.Unix(d.LastSeen, 0).UTC(),
		ArrAirport: *d.EstArrivalAirport,
		DepAirport: derefOrEmpty(d.EstDepartureAirport),
	}, true
}

func derefOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
