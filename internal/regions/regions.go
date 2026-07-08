// Package regions models named polygon areas used by the auto-classifier to
// tag sessions with location context ("this plane flew over Glendora and
// Home"). Polygons are loaded from a GeoJSON FeatureCollection embedded in
// the main config file, and the ray-casting containment test supports holes
// (e.g. unincorporated enclaves inside a city boundary).
package regions

import (
	"encoding/json"
	"fmt"
)

// Region is a single named shape. A region's boundary may be composed of
// multiple polygon pieces (MultiPolygon); each polygon has an outer ring
// followed by zero or more hole rings. WhichContain dedupes on name so one
// MultiPolygon region contributes its name at most once per hit.
type Region struct {
	Name     string
	Fallback bool
	Rings    [][][2]float64 // [0] outer ring, [1..] holes; each point is [lon, lat].
}

// RegionSet is the flattened collection loaded from the config. A
// MultiPolygon feature produces N Region entries that share Name/Fallback.
type RegionSet []Region

// FeatureCollection mirrors the subset of GeoJSON we read from the config.
// We hold the raw FeatureCollection so the HTTP layer can hand it back to
// the frontend verbatim for L.geoJSON rendering.
type FeatureCollection struct {
	Type     string    `json:"type"`
	Features []Feature `json:"features"`
}

type Feature struct {
	Type       string     `json:"type"`
	Properties Properties `json:"properties"`
	Geometry   Geometry   `json:"geometry"`
}

type Properties struct {
	Name     string `json:"name"`
	Fallback bool   `json:"fallback,omitempty"`
	// Color optionally overrides the global region_color for this one
	// feature. Any CSS color string Leaflet accepts works.
	Color string `json:"color,omitempty"`
}

type Geometry struct {
	Type        string          `json:"type"`
	Coordinates json.RawMessage `json:"coordinates"`
}

// FromFeatureCollection walks a GeoJSON FeatureCollection and returns a
// RegionSet flattened for hit-testing.
func FromFeatureCollection(fc *FeatureCollection) (RegionSet, error) {
	if fc == nil {
		return nil, nil
	}
	var out RegionSet
	for i, f := range fc.Features {
		name := f.Properties.Name
		if name == "" {
			name = fmt.Sprintf("region-%d", i)
		}
		switch f.Geometry.Type {
		case "Polygon":
			var rings [][][2]float64
			if err := json.Unmarshal(f.Geometry.Coordinates, &rings); err != nil {
				return nil, fmt.Errorf("region %q: polygon: %w", name, err)
			}
			out = append(out, Region{Name: name, Fallback: f.Properties.Fallback, Rings: rings})
		case "MultiPolygon":
			var polys [][][][2]float64
			if err := json.Unmarshal(f.Geometry.Coordinates, &polys); err != nil {
				return nil, fmt.Errorf("region %q: multi-polygon: %w", name, err)
			}
			for _, rings := range polys {
				out = append(out, Region{Name: name, Fallback: f.Properties.Fallback, Rings: rings})
			}
		default:
			return nil, fmt.Errorf("region %q: unsupported geometry %q", name, f.Geometry.Type)
		}
	}
	return out, nil
}

// Contains returns true when (lat, lon) lies inside the region's outer ring
// and outside every hole ring.
func (r Region) Contains(lat, lon float64) bool {
	if len(r.Rings) == 0 {
		return false
	}
	if !pointInRing(r.Rings[0], lon, lat) {
		return false
	}
	for i := 1; i < len(r.Rings); i++ {
		if pointInRing(r.Rings[i], lon, lat) {
			return false
		}
	}
	return true
}

// pointInRing runs the standard ray-casting test. The ring is assumed to be
// closed (first == last vertex), but the algorithm also works on open rings.
func pointInRing(ring [][2]float64, x, y float64) bool {
	n := len(ring)
	if n < 3 {
		return false
	}
	inside := false
	j := n - 1
	for i := 0; i < n; i++ {
		xi, yi := ring[i][0], ring[i][1]
		xj, yj := ring[j][0], ring[j][1]
		if ((yi > y) != (yj > y)) && (x < (xj-xi)*(y-yi)/(yj-yi)+xi) {
			inside = !inside
		}
		j = i
	}
	return inside
}

// WhichContain returns the names of every region containing (lat, lon),
// with fallback semantics: fallback names are suppressed whenever at least
// one non-fallback region also matches. Names are deduplicated so
// MultiPolygon regions don't double up.
func (rs RegionSet) WhichContain(lat, lon float64) []string {
	var specific, fallback []string
	seen := map[string]bool{}
	for _, r := range rs {
		if seen[r.Name] || !r.Contains(lat, lon) {
			continue
		}
		seen[r.Name] = true
		if r.Fallback {
			fallback = append(fallback, r.Name)
		} else {
			specific = append(specific, r.Name)
		}
	}
	if len(specific) > 0 {
		return specific
	}
	return fallback
}
