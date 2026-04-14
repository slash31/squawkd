package regions

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
)

// Region is a named axis-aligned bounding box in WGS-84 degrees.
type Region struct {
	Name string  `json:"name"`
	N    float64 `json:"n"` // north latitude
	S    float64 `json:"s"` // south latitude
	E    float64 `json:"e"` // east longitude (usually less negative)
	W    float64 `json:"w"` // west longitude (usually more negative)
}

func (r Region) Contains(lat, lon float64) bool {
	return lat <= r.N && lat >= r.S && lon <= r.E && lon >= r.W
}

// RegionSet is the collection loaded from the config file.
type RegionSet []Region

// WhichContain returns the names of every region containing the given point.
func (rs RegionSet) WhichContain(lat, lon float64) []string {
	var out []string
	for _, r := range rs {
		if r.Contains(lat, lon) {
			out = append(out, r.Name)
		}
	}
	return out
}

// LoadRegions reads the region config file, creating it with a helpful
// starter example if it doesn't yet exist. Path is expected under the
// squawkd cache dir or an explicit user path.
func LoadRegions(path string) (RegionSet, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// Default: Nikumaroro (Gardner Island), the coral atoll in the
		// Phoenix Islands of Kiribati where Amelia Earhart is theorized
		// to have gone down in 1937. Harmless as a default — no aircraft
		// will ever match unless someone edits this file.
		seed := RegionSet{
			{Name: "Nikumaroro", N: -4.62, S: -4.72, E: -174.48, W: -174.58},
		}
		out, _ := json.MarshalIndent(&seed, "", "  ")
		if werr := os.WriteFile(path, out, 0o644); werr != nil {
			log.Printf("regions: could not write starter file at %s: %v", path, werr)
		} else {
			log.Printf("regions: created starter config at %s (edit to add your own)", path)
		}
		return seed, nil
	}
	if err != nil {
		return nil, err
	}
	var rs RegionSet
	if err := json.Unmarshal(b, &rs); err != nil {
		return nil, fmt.Errorf("regions: parse %s: %w", path, err)
	}
	log.Printf("regions: loaded %d region(s) from %s", len(rs), path)
	return rs, nil
}
