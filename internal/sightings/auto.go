package sightings

import (
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"squawkd/internal/config"
	"squawkd/internal/dump1090"
	"squawkd/internal/enrich"
	"squawkd/internal/flightaware"
	"squawkd/internal/regions"
	"squawkd/internal/tracks"
)

// AutoClassifier is the heart of the tracking pipeline. Every tick it:
//
//  1. Walks the live aircraft feed.
//  2. Runs the free + paid classifier on anything without a cached category.
//  3. Opens a tracks.Session for every visible airframe whose category is
//     listed in config.Tracking.Entities and stamps the first path sample.
//  4. For already-open sessions, updates metadata, appends a new path
//     sample if `sampleInterval` has elapsed, and unions in any configured
//     regions the current position sits in.
//  5. Closes sessions that have been absent from the feed for 15 minutes.
//
// Sessions and path points both live in the SQLite `tracks.Store`; the old
// NDJSON log is gone.
type AutoClassifier struct {
	poller         *dump1090.Poller
	enricher       *enrich.Enricher
	classifier     *enrich.Classifier
	fa             *flightaware.Client
	store          *tracks.Store
	regions        regions.RegionSet
	tracking       *config.Tracking
	tick           time.Duration
	maxPerHour     int
	sessionTimeout time.Duration
	sampleInterval time.Duration

	mu       sync.Mutex
	recentFA []time.Time
	active   map[string]*activeSession
}

type activeSession struct {
	id        int64
	startTS   time.Time
	lastSeen  time.Time
	lastSamp  time.Time // zero until the first sample is written
	hex       string
	callsign  string
	tail      string
	category  string
	operator  string
	source    string
	regions   map[string]struct{}
	lat, lon  *float64
	altitude  *int
	speed     *int
	track     *int
}

func NewAutoClassifier(
	p *dump1090.Poller, e *enrich.Enricher, cls *enrich.Classifier, fa *flightaware.Client,
	store *tracks.Store, rs regions.RegionSet, tr *config.Tracking,
) *AutoClassifier {
	return &AutoClassifier{
		poller:         p,
		enricher:       e,
		classifier:     cls,
		fa:             fa,
		store:          store,
		regions:        rs,
		tracking:       tr,
		tick:           10 * time.Second,
		maxPerHour:     30,
		sessionTimeout: 15 * time.Minute,
		sampleInterval: tr.SampleInterval.Std(),
		active:         map[string]*activeSession{},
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
	now := time.Now().UTC()

	for _, ac := range snap.Aircraft {
		hex := strings.ToLower(strings.TrimSpace(ac.Hex))
		if hex == "" {
			continue
		}
		existing := a.enricher.Classification(hex)
		if existing == nil {
			a.tryClassify(hex, ac)
			existing = a.enricher.Classification(hex)
		}
		if existing == nil || !a.tracking.EntityAllowed(existing.Category) {
			continue
		}
		a.updateSession(now, hex, ac, existing)
	}

	a.expireSessions(now)
}

func (a *AutoClassifier) updateSession(now time.Time, hex string, ac dump1090.Aircraft, cls *enrich.ClassEntry) {
	a.mu.Lock()
	defer a.mu.Unlock()

	sess, ok := a.active[hex]
	if !ok {
		info := a.enricher.FetchAircraft(hex)
		tail := ""
		if info != nil {
			tail = info.Registration
		}
		sess = &activeSession{
			startTS:  now,
			lastSeen: now,
			hex:      hex,
			callsign: strings.TrimSpace(ac.Flight),
			tail:     tail,
			category: cls.Category,
			operator: cls.Operator,
			source:   cls.Source,
			regions:  map[string]struct{}{},
		}
		// Pre-set position fields so the freshly inserted row has a
		// reasonable snapshot if the process dies before the first sample.
		if ac.Lat != nil {
			v := *ac.Lat
			sess.lat = &v
		}
		if ac.Lon != nil {
			v := *ac.Lon
			sess.lon = &v
		}
		sess.altitude = intPtrCopy(ac.Altitude)
		sess.speed = intPtrCopy(ac.Speed)
		sess.track = intPtrCopy(ac.Track)
		id, err := a.store.OpenSession(sess.toStoreSession(true))
		if err != nil {
			log.Printf("tracks: open session %s: %v", hex, err)
			return
		}
		sess.id = id
		a.active[hex] = sess
		log.Printf("session start: id=%d %s as %s (%s) via %s",
			id, hex, cls.Category, firstNonEmpty(cls.Operator, "?"), cls.Source)
	}

	sess.lastSeen = now
	if cs := strings.TrimSpace(ac.Flight); cs != "" {
		sess.callsign = cs
	}
	if sess.tail == "" {
		if info := a.enricher.FetchAircraft(hex); info != nil && info.Registration != "" {
			sess.tail = info.Registration
		}
	}
	sess.category = cls.Category
	if cls.Operator != "" {
		sess.operator = cls.Operator
	}
	sess.source = cls.Source

	if ac.Lat != nil {
		v := *ac.Lat
		sess.lat = &v
	}
	if ac.Lon != nil {
		v := *ac.Lon
		sess.lon = &v
	}
	sess.altitude = intPtrCopy(ac.Altitude)
	sess.speed = intPtrCopy(ac.Speed)
	sess.track = intPtrCopy(ac.Track)

	if ac.Lat != nil && ac.Lon != nil && len(a.regions) > 0 {
		for _, name := range a.regions.WhichContain(*ac.Lat, *ac.Lon) {
			sess.regions[name] = struct{}{}
		}
	}

	// Path sampling: emit a point whenever sampleInterval has elapsed since
	// the last one (or on the very first tick that has a valid position).
	if sess.lat != nil && sess.lon != nil &&
		(sess.lastSamp.IsZero() || now.Sub(sess.lastSamp) >= a.sampleInterval) {
		p := tracks.PathPoint{
			TS:       now,
			Lat:      *sess.lat,
			Lon:      *sess.lon,
			Altitude: sess.altitude,
			Speed:    sess.speed,
			Track:    sess.track,
		}
		if err := a.store.AppendPoint(sess.id, p); err != nil {
			log.Printf("tracks: append point session=%d: %v", sess.id, err)
		} else {
			sess.lastSamp = now
		}
	}
}

func (a *AutoClassifier) expireSessions(now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for hex, sess := range a.active {
		if now.Sub(sess.lastSeen) >= a.sessionTimeout {
			a.finalizeLocked(hex, sess)
		}
	}
}

// finalizeLocked closes out a session. Caller must hold a.mu.
func (a *AutoClassifier) finalizeLocked(hex string, sess *activeSession) {
	delete(a.active, hex)
	end := sess.lastSeen
	rec := sess.toStoreSession(false)
	rec.EndTS = &end
	if err := a.store.CloseSession(sess.id, rec); err != nil {
		log.Printf("tracks: close session %d: %v", sess.id, err)
	}
	log.Printf("session end: id=%d %s (%s) dur=%s regions=%v",
		sess.id, hex, sess.category,
		sess.lastSeen.Sub(sess.startTS).Round(time.Second),
		sortedRegions(sess.regions))
}

// ActiveSessions returns a snapshot of currently-open sessions, EndTS nil.
// Merged with finalized rows for /api/sightings rendering.
func (a *AutoClassifier) ActiveSessions() []tracks.Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]tracks.Session, 0, len(a.active))
	for _, sess := range a.active {
		out = append(out, sess.toStoreSession(true))
	}
	return out
}

// FlushAll persists the current state of every open session but leaves
// end_ts NULL. Paired with Rehydrate, this stitches a session back
// together across a squawkd restart when the airframe is still
// broadcasting afterward — a quick `systemctl restart` no longer splits
// a continuous visibility window into two rows.
func (a *AutoClassifier) FlushAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, sess := range a.active {
		rec := sess.toStoreSession(true) // live=true → EndTS=nil in struct too
		if err := a.store.OrphanSession(sess.id, rec); err != nil {
			log.Printf("tracks: orphan session %d: %v", sess.id, err)
		}
	}
	log.Printf("tracks: %d session(s) left open for rehydration on next startup", len(a.active))
	a.active = map[string]*activeSession{}
}

// Rehydrate pulls every session with end_ts IS NULL (orphans from a
// previous shutdown or crash) back into the in-memory active map. The
// lastSeen timestamp is recovered from the most recent path_point, or
// start_ts if the session had no samples. If the airframe doesn't
// reappear on subsequent scans, expireSessions closes the session
// normally once the 15-minute timeout elapses from the recovered lastSeen.
func (a *AutoClassifier) Rehydrate() error {
	orphans, err := a.store.ListOrphanedSessions()
	if err != nil {
		return err
	}
	if len(orphans) == 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, o := range orphans {
		lastSeen, err := a.store.LastPointTS(o.ID)
		if err != nil || lastSeen.IsZero() {
			lastSeen = o.StartTS
		}
		sess := &activeSession{
			id:       o.ID,
			startTS:  o.StartTS,
			lastSeen: lastSeen,
			hex:      o.Hex,
			callsign: o.Callsign,
			tail:     o.Tail,
			category: o.Category,
			operator: o.Operator,
			source:   o.Source,
			regions:  map[string]struct{}{},
			lat:      o.Lat,
			lon:      o.Lon,
			altitude: o.Altitude,
			speed:    o.Speed,
			track:    o.Track,
		}
		for _, r := range o.Regions {
			sess.regions[r] = struct{}{}
		}
		a.active[o.Hex] = sess
	}
	log.Printf("tracks: rehydrated %d orphaned session(s) from previous run", len(orphans))
	return nil
}

func (s *activeSession) toStoreSession(live bool) tracks.Session {
	rec := tracks.Session{
		ID:       s.id,
		Hex:      s.hex,
		Callsign: s.callsign,
		Tail:     s.tail,
		Category: s.category,
		Operator: s.operator,
		Source:   s.source,
		StartTS:  s.startTS,
		Regions:  sortedRegions(s.regions),
		Lat:      s.lat,
		Lon:      s.lon,
		Altitude: s.altitude,
		Speed:    s.speed,
		Track:    s.track,
	}
	if !live {
		end := s.lastSeen
		rec.EndTS = &end
	}
	return rec
}

func sortedRegions(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// tryClassify runs the free and paid classification paths. It only persists
// the classification; scanOnce opens a session on the next tick.
//
// Aircraft position (when available) is resolved into the set of regions
// containing it and passed to the classifier — that's what makes
// region-scoped rules like "LASD only when over LA County" actually fire
// here. Without a position, only global (regions: []) rules can match;
// the next scan tick re-runs classification once a position is known.
func (a *AutoClassifier) tryClassify(hex string, ac dump1090.Aircraft) {
	info := a.enricher.FetchAircraft(hex)
	activeRegions := a.regionsForAircraft(ac)

	if cat := a.classifier.KnownCategory(hex); cat != "" {
		entry := &enrich.ClassEntry{Category: cat, Source: "seed"}
		if info != nil {
			entry.Operator = info.RegisteredOwner
		}
		a.enrichFromFA(ac, info, entry)
		a.enricher.SetClassification(hex, entry)
		return
	}

	if info != nil {
		blob := info.RegisteredOwner + " " + info.Type
		if cat := a.classifier.Classify(blob, activeRegions); cat != "" {
			a.enricher.SetClassification(hex, &enrich.ClassEntry{
				Category: cat,
				Source:   "adsbdb",
				Operator: info.RegisteredOwner,
			})
			return
		}
	}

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
		a.enricher.SetClassification(hex, &enrich.ClassEntry{Category: "commercial", Source: "flightaware-neg"})
		return
	}
	owner := ""
	if info != nil {
		owner = info.RegisteredOwner
	}
	blob := owner + " " + flight.Operator + " " + flight.Type
	cat := a.classifier.Classify(blob, activeRegions)
	if cat == "" {
		cat = "commercial"
	}
	a.enricher.SetClassification(hex, &enrich.ClassEntry{
		Category: cat,
		Operator: firstNonEmpty(owner, flight.Operator),
		Source:   "flightaware-auto",
	})
}

func (a *AutoClassifier) regionsForAircraft(ac dump1090.Aircraft) []string {
	if ac.Lat == nil || ac.Lon == nil || len(a.regions) == 0 {
		return nil
	}
	return a.regions.WhichContain(*ac.Lat, *ac.Lon)
}

func (a *AutoClassifier) enrichFromFA(ac dump1090.Aircraft, _ *enrich.AircraftInfo, entry *enrich.ClassEntry) {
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
	if entry.Source == "seed" {
		entry.Source = "seed+flightaware"
	}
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

func intPtrCopy(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
