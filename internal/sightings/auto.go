package sightings

import (
	"log"
	"strings"
	"sync"
	"time"

	"squawkd/internal/dump1090"
	"squawkd/internal/enrich"
	"squawkd/internal/flightaware"
	"squawkd/internal/regions"
)

// AutoClassifier watches the live aircraft feed and:
//   - Applies free classifications (known hex lists, military hex blocks)
//   - For helicopters without a classification, triggers ONE FlightAware
//     lookup to get authoritative operator data, then classifies from that.
//   - Logs every non-civilian airframe the first time it's classified,
//     and every time one enters a configured region (Glendora).
//
// Budget / rate limits:
//   - Skips FA lookups when the month-to-date budget is blown.
//   - Enforces a simple rolling-hour cap on auto FA lookups.
type AutoClassifier struct {
	poller       *dump1090.Poller
	enricher     *enrich.Enricher
	fa           *flightaware.Client
	sightings    *SightingsLog
	regions      regions.RegionSet
	tick         time.Duration
	maxPerHour   int
	regionCool   time.Duration // don't re-log the same hex in a region more often than this

	mu           sync.Mutex
	recentFA     []time.Time // sliding-window FA call timestamps for the last hour
	seenAircraft map[string]struct{} // hexes already considered this session
}

func NewAutoClassifier(p *dump1090.Poller, e *enrich.Enricher, fa *flightaware.Client, s *SightingsLog, rs regions.RegionSet) *AutoClassifier {
	return &AutoClassifier{
		poller:       p,
		enricher:     e,
		fa:           fa,
		sightings:    s,
		regions:      rs,
		tick:         10 * time.Second,
		maxPerHour:   30,
		regionCool:   5 * time.Minute,
		seenAircraft: map[string]struct{}{},
	}
}

func (a *AutoClassifier) Run() {
	t := time.NewTicker(a.tick)
	defer t.Stop()
	for range t.C {
		a.scanOnce()
	}
}

func (a *AutoClassifier) scanOnce() {
	snap := a.poller.Latest()
	for _, ac := range snap.Aircraft {
		hex := strings.ToLower(strings.TrimSpace(ac.Hex))
		if hex == "" {
			continue
		}

		// Classify if we haven't already.
		existing := a.enricher.Classification(hex)
		if existing == nil {
			a.tryClassify(hex, ac)
			existing = a.enricher.Classification(hex)
		}

		if existing == nil || !isNoteworthy(existing.Category) {
			continue
		}

		// Region overflight — match against all configured regions.
		if ac.Lat != nil && ac.Lon != nil && len(a.regions) > 0 {
			names := a.regions.WhichContain(*ac.Lat, *ac.Lon)
			if len(names) > 0 {
				info := a.enricher.FetchAircraft(hex)
				tail := ""
				if info != nil {
					tail = info.Registration
				}
				rec := Sighting{
					Hex:      hex,
					Callsign: strings.TrimSpace(ac.Flight),
					Tail:     tail,
					Category: existing.Category,
					Operator: existing.Operator,
					Source:   existing.Source,
					Event:    "overflight",
					Regions:  names,
					Lat:      float64Ptr(*ac.Lat),
					Lon:      float64Ptr(*ac.Lon),
					Altitude: intPtrOrNil(ac.Altitude),
					Speed:    intPtrOrNil(ac.Speed),
					Track:    intPtrOrNil(ac.Track),
				}
				if a.sightings.MaybeAppendOverflight(rec, a.regionCool) {
					log.Printf("overflight: %s %s (%s) in %v alt=%v",
						hex, rec.Callsign, existing.Category, names, rec.Altitude)
				}
			}
		}
	}
}

// tryClassify runs through the free and paid classification paths.
// For any non-civilian determination it tries to enrich with adsbdb registry
// data (tail number, registered owner) and, if FA is configured/affordable,
// one FA call for authoritative operator metadata.
func (a *AutoClassifier) tryClassify(hex string, ac dump1090.Aircraft) {
	// Always grab adsbdb aircraft info first — it's cached on disk so this
	// is cheap after the first call per hex. Gives us tail number + owner.
	info := a.enricher.FetchAircraft(hex)

	// 1. Free: known static hex list + military hex blocks.
	if cat := enrich.KnownCategory(hex); cat != "" {
		entry := &enrich.ClassEntry{
			Category: cat,
			Source:   "seed",
			Operator: "",
		}
		if info != nil {
			entry.Operator = info.RegisteredOwner
		}
		// Try ONE FA lookup to fill in operator/tail more accurately.
		a.enrichFromFA(ac, info, entry)
		a.enricher.SetClassification(hex, entry)
		a.logNewClassification(hex, ac, entry, info)
		return
	}

	// 2. Heuristic from adsbdb.
	if info != nil {
		blob := info.RegisteredOwner + " " + info.Type
		if cat := enrich.ClassifyOperator(blob); cat != "" {
			entry := &enrich.ClassEntry{
				Category: cat,
				Source:   "adsbdb",
				Operator: info.RegisteredOwner,
			}
			a.enricher.SetClassification(hex, entry)
			a.logNewClassification(hex, ac, entry, info)
			return
		}
	}

	// 3. Paid: FlightAware lookup, but only for helicopters — that's where
	// adsbdb most often misreports (LE choppers registered to manufacturer
	// trusts, etc.). Skip fixed-wing; they're almost always civilian.
	if !enrich.IsHelicopterInfo(info) {
		return
	}
	ident := strings.TrimSpace(ac.Flight)
	if ident == "" || a.fa == nil || !a.fa.Enabled() {
		return
	}
	if _, _, over, _ := a.fa.BudgetStatus(); over {
		return
	}
	if !a.allowFA() {
		return
	}

	flight, err := a.fa.Lookup(ident)
	if err != nil || flight == nil {
		// Mark as commercial so we don't retry this airframe on every tick.
		a.enricher.SetClassification(hex, &enrich.ClassEntry{Category: "commercial", Source: "flightaware-neg"})
		return
	}
	owner := ""
	if info != nil {
		owner = info.RegisteredOwner
	}
	blob := owner + " " + flight.Operator + " " + flight.Type
	cat := enrich.ClassifyOperator(blob)
	if cat == "" {
		cat = "commercial"
	}
	entry := &enrich.ClassEntry{
		Category: cat,
		Operator: firstNonEmpty(owner, flight.Operator),
		Source:   "flightaware-auto",
	}
	a.enricher.SetClassification(hex, entry)
	if cat != "commercial" {
		a.logNewClassification(hex, ac, entry, info)
	}
}

// enrichFromFA attempts one FA lookup (budget + rate-limit permitting)
// purely to fill in operator / tail metadata on a classification whose
// category we already know from the seed list.
func (a *AutoClassifier) enrichFromFA(ac dump1090.Aircraft, info *enrich.AircraftInfo, entry *enrich.ClassEntry) {
	if a.fa == nil || !a.fa.Enabled() {
		return
	}
	if _, _, over, _ := a.fa.BudgetStatus(); over {
		return
	}
	if !a.allowFA() {
		return
	}
	ident := strings.TrimSpace(ac.Flight)
	if ident == "" {
		return
	}
	flight, err := a.fa.Lookup(ident)
	if err != nil || flight == nil {
		return
	}
	if op := strings.TrimSpace(flight.Operator); op != "" {
		entry.Operator = firstNonEmpty(entry.Operator, op)
	}
	// Record that FA was consulted so the source reflects that.
	if entry.Source == "seed" {
		entry.Source = "seed+flightaware"
	}
	_ = info // info already used to preset entry.Operator
}

func (a *AutoClassifier) allowFA() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoff := time.Now().Add(-1 * time.Hour)
	kept := a.recentFA[:0]
	for _, t := range a.recentFA {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	a.recentFA = kept
	if len(a.recentFA) >= a.maxPerHour {
		return false
	}
	a.recentFA = append(a.recentFA, time.Now())
	return true
}

func (a *AutoClassifier) logNewClassification(hex string, ac dump1090.Aircraft, entry *enrich.ClassEntry, info *enrich.AircraftInfo) {
	if !isNoteworthy(entry.Category) {
		return
	}
	rec := Sighting{
		Hex:      hex,
		Callsign: strings.TrimSpace(ac.Flight),
		Category: entry.Category,
		Operator: entry.Operator,
		Source:   entry.Source,
		Event:    "initial id",
	}
	if info != nil {
		rec.Tail = info.Registration
	}
	if ac.Lat != nil {
		rec.Lat = float64Ptr(*ac.Lat)
		if ac.Lon != nil {
			rec.Regions = a.regions.WhichContain(*ac.Lat, *ac.Lon)
		}
	}
	if ac.Lon != nil {
		rec.Lon = float64Ptr(*ac.Lon)
	}
	rec.Altitude = intPtrOrNil(ac.Altitude)
	rec.Speed = intPtrOrNil(ac.Speed)
	rec.Track = intPtrOrNil(ac.Track)
	a.sightings.Append(rec)
	log.Printf("initial id: %s as %s (%s) via %s", hex, entry.Category,
		firstNonEmpty(entry.Operator, "?"), entry.Source)
}

// isNoteworthy returns true only for categories worth tracking in the
// sightings log. Cargo (commercial freighters) is intentionally excluded.
func isNoteworthy(cat string) bool {
	switch cat {
	case "police", "military", "fire":
		return true
	}
	return false
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
