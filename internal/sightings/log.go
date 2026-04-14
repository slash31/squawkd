package sightings

import (
	"encoding/json"
	"log"
	"os"
	"sync"
	"time"
)

// Sighting is a single append-only log record written to sightings.ndjson.
// `Regions` lists every configured region the aircraft is currently inside
// at the time of the event. For an "initial id" event this may be empty;
// for an "overflight" event it must contain at least one name.
type Sighting struct {
	TS       time.Time `json:"ts"`
	Hex      string    `json:"hex"`
	Callsign string    `json:"callsign,omitempty"`
	Tail     string    `json:"tail,omitempty"`
	Category string    `json:"category"`
	Operator string    `json:"operator,omitempty"`
	Source   string    `json:"source,omitempty"`
	Event    string    `json:"event,omitempty"`   // "initial id" | "overflight"
	Regions  []string  `json:"regions,omitempty"` // currently inside these named regions
	Lat      *float64  `json:"lat,omitempty"`
	Lon      *float64  `json:"lon,omitempty"`
	Altitude *int      `json:"altitude,omitempty"`
	Speed    *int      `json:"speed,omitempty"`
	Track    *int      `json:"track,omitempty"`
}

type SightingsLog struct {
	path string

	mu         sync.Mutex
	f          *os.File
	enc        *json.Encoder
	lastRegion map[string]time.Time // per-hex cooldown on region overflight events
}

func OpenSightingsLog(path string) (*SightingsLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &SightingsLog{
		path:       path,
		f:          f,
		enc:        json.NewEncoder(f),
		lastRegion: map[string]time.Time{},
	}, nil
}

func (s *SightingsLog) Append(rec Sighting) {
	if rec.TS.IsZero() {
		rec.TS = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enc.Encode(&rec); err != nil {
		log.Printf("sightings: encode: %v", err)
		return
	}
}

// MaybeAppendOverflight logs a region-entry sighting, but only if the same
// (hex, region-set) hasn't fired inside the cooldown window. Prevents a
// loitering helicopter from writing sightings every tick. The region key is
// the joined region names so different region combinations are treated
// independently.
func (s *SightingsLog) MaybeAppendOverflight(rec Sighting, cooldown time.Duration) bool {
	if len(rec.Regions) == 0 {
		return false
	}
	s.mu.Lock()
	key := joinStrings(rec.Regions, ",") + ":" + rec.Hex
	last, ok := s.lastRegion[key]
	if ok && time.Since(last) < cooldown {
		s.mu.Unlock()
		return false
	}
	s.lastRegion[key] = time.Now()
	s.mu.Unlock()
	s.Append(rec)
	return true
}

func joinStrings(ss []string, sep string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += sep
		}
		out += s
	}
	return out
}

func (s *SightingsLog) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f != nil {
		return s.f.Close()
	}
	return nil
}

func float64Ptr(f float64) *float64 { return &f }
func intPtr(i int) *int             { return &i }
func intPtrOrNil(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
