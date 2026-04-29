// mocksky is a lightweight HTTP server that impersonates the OpenSky Network API
// for local development and demo runs. It reads flight definitions from a JSON
// file that uses the exact same contract as the real OpenSky /flights/arrival
// endpoint (all DTO fields, including null callsign / null arrivalAirport for
// entries that the production mapper will drop).
//
// Timestamps are shifted dynamically on every request so that the flight with
// the largest lastSeen value lands at (now - 30 min). All other flights keep
// their relative spacing, producing varied OccupiesUntil values in the report.
//
// Endpoints served:
//
//	POST /auth/realms/opensky-network/protocol/openid-connect/token
//	     → returns a fake OAuth2 bearer token (no validation)
//
//	GET  /flights/arrival?airport=...&begin=...&end=...
//	     → returns timestamp-shifted flights in real OpenSky JSON format
//
//	GET  /health   → 200 OK (used by docker-compose health check)
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	port := flag.String("port", "8080", "port to listen on")
	flightsFile := flag.String("flights", "demo/flights.json", "path to flight definitions JSON")
	flag.Parse()

	raw, err := os.ReadFile(*flightsFile)
	if err != nil {
		log.Fatalf("loading flights from %s: %v", *flightsFile, err)
	}

	var flights []map[string]interface{}
	if err := json.Unmarshal(raw, &flights); err != nil {
		log.Fatalf("parsing flights from %s: %v", *flightsFile, err)
	}
	if len(flights) == 0 {
		log.Fatalf("no flights defined in %s", *flightsFile)
	}

	// Find the maximum lastSeen across all entries so we can anchor it to now-30min.
	maxLastSeen := int64(0)
	for _, f := range flights {
		if ls, ok := numericField(f, "lastSeen"); ok && ls > maxLastSeen {
			maxLastSeen = ls
		}
	}
	log.Printf("mocksky: loaded %d flights from %s (max lastSeen=%d)", len(flights), *flightsFile, maxLastSeen)

	http.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Fake OAuth2 token endpoint.
	http.HandleFunc("/auth/realms/opensky-network/protocol/openid-connect/token",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintln(w, `{"access_token":"mocksky-demo-token","token_type":"Bearer","expires_in":3600}`)
		},
	)

	// Arrivals endpoint — shifts timestamps so max(lastSeen) == now-30min,
	// preserving relative spacing between flights and null values verbatim.
	http.HandleFunc("/flights/arrival", func(w http.ResponseWriter, r *http.Request) {
		offset := time.Now().UTC().Unix() - 30*60 - maxLastSeen

		shifted := make([]map[string]interface{}, 0, len(flights))
		for _, f := range flights {
			entry := shallowCopy(f)
			if ls, ok := numericField(entry, "lastSeen"); ok {
				entry["lastSeen"] = ls + offset
			}
			if fs, ok := numericField(entry, "firstSeen"); ok {
				entry["firstSeen"] = fs + offset
			}
			shifted = append(shifted, entry)
		}

		log.Printf("mocksky: serving %d flights for airport=%q (offset=%+ds)",
			len(shifted), r.URL.Query().Get("airport"), offset)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(shifted)
	})

	log.Printf("mocksky: listening on :%s", *port)
	if err := http.ListenAndServe(":"+*port, nil); err != nil {
		log.Fatalf("mocksky: %v", err)
	}
}

// numericField returns the int64 value of a JSON number field, if present and non-null.
func numericField(m map[string]interface{}, key string) (int64, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}

// shallowCopy returns a new map with the same key-value pairs.
func shallowCopy(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
