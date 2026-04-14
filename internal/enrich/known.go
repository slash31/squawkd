package enrich

import "strings"

// KnownCategory returns a category override for specific hex ranges / hex lists
// that are known a priori. These bypass FlightAware entirely and cost nothing.
//
// Extend freely as you identify airframes (easiest source: adsbexchange.com
// Aircraft DB, github.com/Mictronics/readsb's aircraft.csv, FAA N-Number
// registry, crowd-sourced hex lists).
func KnownCategory(hex string) string {
	hex = strings.ToLower(hex)
	if hex == "" {
		return ""
	}
	// Military hex blocks — set membership is stable, no registry lookup.
	if hexInRange(hex, 0xAE0000, 0xAFFFFF) {
		return "military" // US DoD
	}
	if hexInRange(hex, 0x43C000, 0x43FFFF) {
		return "military" // UK MoD
	}
	if hexInRange(hex, 0x3F8000, 0x3FFFFF) {
		return "military" // Germany
	}
	// Hand-curated seed list. The values are illustrative — when you
	// confirm a specific airframe (e.g., via FlightAware returning
	// "LAPD Air Support"), its hex gets written to the classifications
	// cache automatically and doesn't need to appear here.
	if cat, ok := seedHex[hex]; ok {
		return cat
	}
	return ""
}

// Small seed list of confirmed LE / fire assets. Extend as you verify.
var seedHex = map[string]string{
	// LAPD Air Support Division — representative entries. Add more as confirmed.
	"a1f48f": "police", // the airframe the user identified via FlightAware
	// LA County Sheriff (Aero Bureau) — examples.
	// "a......": "police",
	// CalFire air tankers / OV-10 Broncos — examples.
	// "a......": "fire",
	// US Coast Guard helicopters — examples.
	// "a......": "military", // technically CG but mil class is closest
}

func hexInRange(hex string, lo, hi int) bool {
	n := 0
	for i := 0; i < len(hex); i++ {
		c := hex[i]
		var v int
		switch {
		case c >= '0' && c <= '9':
			v = int(c - '0')
		case c >= 'a' && c <= 'f':
			v = int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v = int(c-'A') + 10
		default:
			return false
		}
		n = n*16 + v
	}
	return n >= lo && n <= hi
}

// IsHelicopterInfo returns whether aircraft registry metadata indicates a
// rotorcraft. Mirrors the frontend's isHeli logic.
func IsHelicopterInfo(ac *AircraftInfo) bool {
	if ac == nil {
		return false
	}
	if _, ok := heliTypeSet[strings.ToUpper(strings.TrimSpace(ac.IcaoType))]; ok {
		return true
	}
	blob := strings.ToLower(ac.Manufacturer + " " + ac.Type)
	keywords := []string{
		"helicopter", "sikorsky", "robinson", "eurocopter",
		"airbus helicopters", "leonardo helicopters", "agustawestland",
		"agusta", "md helicopters", "enstrom", "schweizer", "hughes", "kaman",
	}
	for _, k := range keywords {
		if strings.Contains(blob, k) {
			return true
		}
	}
	return false
}

var heliTypeSet = func() map[string]struct{} {
	types := []string{
		"R22", "R44", "R66", "B06", "B06T", "B407", "B412", "B429", "B430", "B505",
		"B47G", "B47J", "S76", "S92", "S61", "S64", "S70", "H60", "H65",
		"EC20", "EC25", "EC30", "EC35", "EC45", "EC55", "EC75", "EC30T", "EC35T",
		"AS32", "AS50", "AS55", "AS65", "AS3B",
		"A109", "A119", "A139", "A149", "A169", "A189",
		"MD50", "MD52", "MD60", "MD600", "MD900",
		"EN28", "EN48", "H269", "H500", "ENST", "EXPL", "AC50", "K126",
		"NH90", "TIGR", "LYNX", "PUMA",
	}
	m := make(map[string]struct{}, len(types))
	for _, t := range types {
		m[t] = struct{}{}
	}
	return m
}()
