// Package config owns squawkd's runtime config file — a single JSON
// document living at `~/.cache/squawkd/config.json` (or wherever `-config`
// points) with two top-level sections:
//
//   - `tracking`: which categories to keep sessions for, how often to
//     sample a session's path, and how long to retain session history.
//   - `regions`:  a GeoJSON FeatureCollection of named polygons used by the
//     auto-classifier to tag sessions with location context.
//
// The file is created on first run with defaults appropriate for a fresh
// install (only the military/fire/police/federal-non-civilian categories are
// tracked; no regions defined).
package config

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"squawkd/internal/enrich"
	"squawkd/internal/regions"
)

// Tracking controls the session + path-sampling subsystem.
type Tracking struct {
	// Entities is the list of category names the auto-classifier will open
	// sessions for. Valid values: "military", "fire", "police",
	// "federal non-civilian", "cargo", "commercial", "private".
	Entities []string `json:"entities"`

	// SampleInterval is how often the auto-classifier appends a path
	// sample (lat/lon/alt/speed/track) to an open session.
	SampleInterval Duration `json:"sample_interval"`

	// Retention is how long a finalized session + its path points live on
	// disk before the prune job deletes them.
	Retention Duration `json:"retention"`
}

// Duration is a JSON-friendly time.Duration: accepts strings like "10s" /
// "168h" in the config file, emits them as strings on write.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("config: duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) Std() time.Duration { return time.Duration(d) }

// HTTPS configures Let's Encrypt automatic certificate acquisition via the
// ACME HTTP-01 challenge. When FQDN is set, squawkd listens TLS-only on
// -listen (default :8443) and runs a companion plain-HTTP listener on
// -acme-listen (default :8080) that answers the `/.well-known/acme-challenge/`
// path and redirects everything else to the HTTPS service. External port
// 80 must NAT to the ACME listener on the Pi, and the HTTPS port must NAT
// to the main listener, or Let's Encrypt can't validate the domain.
type HTTPS struct {
	FQDN  string `json:"fqdn,omitempty"`
	Email string `json:"email,omitempty"`
}

// Config is the on-disk document.
type Config struct {
	Tracking Tracking                  `json:"tracking"`
	Regions  regions.FeatureCollection `json:"regions"`
	// RegionColor is the CSS color applied to every region polygon on the
	// map (stroke + fill). Any value Leaflet accepts works: named ("black"),
	// hex ("#000000" / "#fc3"), or rgb() strings.
	RegionColor string `json:"region_color,omitempty"`
	HTTPS       HTTPS  `json:"https,omitempty"`
	// Classifications drives the operator-text → category classifier. A
	// nil pointer (section absent in the JSON file) triggers a one-time
	// migration in Load(): the default rule set is dropped in and the
	// file rewritten so the user can edit it. An explicit empty section
	// (`"classifications": {}`) is respected — that's the user opting
	// out, not a missing section.
	Classifications *enrich.ClassificationsSpec `json:"classifications,omitempty"`
}

// DefaultConfig returns the settings used to seed a new config.json when
// none exists yet. An empty regions list means no regions are tagged —
// harmless, matches the spirit of the old Nikumaroro placeholder.
func DefaultConfig() Config {
	cls := enrich.DefaultClassifications()
	return Config{
		Tracking: Tracking{
			Entities:       []string{"military", "fire", "police", "federal non-civilian"},
			SampleInterval: Duration(30 * time.Second),
			Retention:      Duration(7 * 24 * time.Hour),
		},
		Regions: regions.FeatureCollection{
			Type:     "FeatureCollection",
			Features: []regions.Feature{},
		},
		RegionColor:     "#fc3",
		Classifications: &cls,
	}
}

// Load reads the config at path. If the file doesn't exist it's created
// with DefaultConfig. A regions.RegionSet is derived from the GeoJSON so
// hit-testing is ready without the caller doing extra work.
func Load(path string) (*Config, regions.RegionSet, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		cfg := DefaultConfig()
		if werr := Save(path, &cfg); werr != nil {
			log.Printf("config: could not write starter file at %s: %v", path, werr)
		} else {
			log.Printf("config: created starter config at %s (edit to add regions / tune tracking)", path)
		}
		rs, _ := regions.FromFeatureCollection(&cfg.Regions)
		return &cfg, rs, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, nil, fmt.Errorf("config: parse %s: %w", path, err)
	}
	if cfg.Regions.Type == "" {
		cfg.Regions.Type = "FeatureCollection"
	}
	rs, err := regions.FromFeatureCollection(&cfg.Regions)
	if err != nil {
		return nil, nil, fmt.Errorf("config: regions: %w", err)
	}
	// One-time migration: pre-1.2 configs have no classifications section.
	// Seed the defaults and rewrite the file so the user can edit it.
	if cfg.Classifications == nil {
		cls := enrich.DefaultClassifications()
		cfg.Classifications = &cls
		if werr := Save(path, &cfg); werr != nil {
			log.Printf("config: could not write classifications upgrade to %s: %v", path, werr)
		} else {
			log.Printf("config: migrated %s — added classifications section with %d default rule(s); edit to tune", path, len(cls.Rules))
		}
	}
	classCount := 0
	hexOverrideCount := 0
	if cfg.Classifications != nil {
		classCount = len(cfg.Classifications.Rules)
		hexOverrideCount = len(cfg.Classifications.HexOverrides)
	}
	log.Printf("config: loaded %s (tracking=%v, sample=%s, retention=%s, %d region feature(s), %d classification rule(s), %d hex override(s))",
		path, cfg.Tracking.Entities, cfg.Tracking.SampleInterval.Std(),
		cfg.Tracking.Retention.Std(), len(cfg.Regions.Features), classCount, hexOverrideCount)
	return &cfg, rs, nil
}

// Save writes the config as pretty JSON. Used when seeding a default file.
func Save(path string, cfg *Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// EntityAllowed returns true if the given category is in Tracking.Entities.
// Used by the auto-classifier as its "should I open a session for this?"
// gate.
func (t *Tracking) EntityAllowed(category string) bool {
	for _, e := range t.Entities {
		if e == category {
			return true
		}
	}
	return false
}
