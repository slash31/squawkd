package enrich

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"squawkd/internal/opensky"
)

// EnrichResult is what we return to the frontend per hex/callsign.
type EnrichResult struct {
	Aircraft       *AircraftInfo   `json:"aircraft,omitempty"`
	Route          *RouteInfo      `json:"route,omitempty"`
	Classification *ClassEntry     `json:"classification,omitempty"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

// ClassEntry is a persisted category override for a specific airframe,
// typically derived from authoritative sources (FlightAware) when the
// default heuristic (adsbdb registered_owner) is insufficient.
// Once written these never expire; they only change if the user clicks
// the aircraft again and FlightAware returns different data.
type ClassEntry struct {
	Category  string    `json:"category"` // police|military|fire|cargo|commercial
	Operator  string    `json:"operator,omitempty"`
	Source    string    `json:"source,omitempty"` // e.g. "flightaware"
	UpdatedAt time.Time `json:"updated_at"`
}

type AircraftInfo struct {
	Type                string `json:"type"`
	IcaoType            string `json:"icao_type"`
	Manufacturer        string `json:"manufacturer"`
	ModeS               string `json:"mode_s"`
	Registration        string `json:"registration"`
	RegisteredOwner     string `json:"registered_owner"`
	CountryName         string `json:"registered_owner_country_name"`
	CountryISO          string `json:"registered_owner_country_iso_name"`
	OperatorFlagCode    string `json:"registered_owner_operator_flag_code"`
	URLPhoto            string `json:"url_photo"`
	URLPhotoThumbnail   string `json:"url_photo_thumbnail"`
}

type RouteInfo struct {
	Callsign     string       `json:"callsign"`
	CallsignIATA string       `json:"callsign_iata"`
	Airline      *AirlineInfo `json:"airline,omitempty"`
	Origin       *Airport     `json:"origin,omitempty"`
	Destination  *Airport     `json:"destination,omitempty"`
	Source       string       `json:"source,omitempty"`     // "adsbdb" (typical/schedule) or "opensky" (observed)
	ObservedAt   *time.Time   `json:"observed_at,omitempty"` // for opensky: first-seen time of that flight
}

type AirlineInfo struct {
	Name     string `json:"name"`
	ICAO     string `json:"icao"`
	IATA     string `json:"iata"`
	Country  string `json:"country"`
	Callsign string `json:"callsign"`
}

type Airport struct {
	Name         string  `json:"name"`
	IATA         string  `json:"iata_code"`
	ICAO         string  `json:"icao_code"`
	Municipality string  `json:"municipality"`
	Country      string  `json:"country_name"`
	CountryISO   string  `json:"country_iso_name"`
	Lat          float64 `json:"latitude"`
	Lon          float64 `json:"longitude"`
	Elevation   int      `json:"elevation"`
}

// Internal cache entry. Stored to disk.
type enrichEntry struct {
	Aircraft  *AircraftInfo `json:"aircraft,omitempty"`
	Route     *RouteInfo    `json:"route,omitempty"`
	Fetched   time.Time     `json:"fetched"`
	NoAircraft bool         `json:"no_aircraft,omitempty"`
	NoRoute    bool         `json:"no_route,omitempty"`
}

type Enricher struct {
	path      string
	ttl       time.Duration
	userAgent string

	mu              sync.RWMutex
	byHex           map[string]*enrichEntry  // key: lowercase hex
	byCS            map[string]*enrichEntry  // key: callsign (trimmed, uppercased)
	airports        map[string]*airportEntry // key: uppercased ICAO code
	classifications map[string]*ClassEntry   // key: lowercase hex; persisted forever

	inflight sync.Map // dedupe concurrent fetches. key -> chan struct{}

	client  *http.Client
	dirty   bool
	opensky *opensky.Client
}

type airportEntry struct {
	Airport *Airport
	fetched time.Time
}

// JSON representation for persisting airports (time is in the struct only for load/save).
type airportEntryJSON struct {
	Airport *Airport  `json:"airport,omitempty"`
	Fetched time.Time `json:"fetched"`
}

func NewEnricher(path string, ttl time.Duration, ua string) *Enricher {
	return &Enricher{
		path:            path,
		ttl:             ttl,
		userAgent:       ua,
		byHex:           map[string]*enrichEntry{},
		byCS:            map[string]*enrichEntry{},
		airports:        map[string]*airportEntry{},
		classifications: map[string]*ClassEntry{},
		client:          &http.Client{Timeout: 10 * time.Second},
	}
}

func (e *Enricher) WithOpenSky(c *opensky.Client) { e.opensky = c }

// Classification returns the persisted category override for a hex, if any.
func (e *Enricher) Classification(hex string) *ClassEntry {
	hex = sanitizeHex(hex)
	if hex == "" {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.classifications[hex]
}

// SetClassification stores/updates an airframe's category. Persisted forever
// (until overwritten); never expires. Call Save() to flush to disk, or rely
// on the 2-minute Persist goroutine to pick it up.
func (e *Enricher) SetClassification(hex string, entry *ClassEntry) {
	hex = sanitizeHex(hex)
	if hex == "" || entry == nil {
		return
	}
	if entry.UpdatedAt.IsZero() {
		entry.UpdatedAt = time.Now().UTC()
	}
	e.mu.Lock()
	e.classifications[hex] = entry
	e.dirty = true
	e.mu.Unlock()
}

type enrichFile struct {
	ByHex           map[string]*enrichEntry     `json:"by_hex"`
	ByCS            map[string]*enrichEntry     `json:"by_cs"`
	Airports        map[string]airportEntryJSON `json:"airports,omitempty"`
	Classifications map[string]*ClassEntry      `json:"classifications,omitempty"`
}

func (e *Enricher) Load() error {
	b, err := os.ReadFile(e.path)
	if err != nil {
		return err
	}
	var f enrichFile
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	e.mu.Lock()
	if f.ByHex != nil {
		e.byHex = f.ByHex
	}
	if f.ByCS != nil {
		e.byCS = f.ByCS
	}
	for icao, aj := range f.Airports {
		e.airports[icao] = &airportEntry{Airport: aj.Airport, fetched: aj.Fetched}
	}
	if f.Classifications != nil {
		for hex, c := range f.Classifications {
			e.classifications[hex] = c
		}
	}
	e.mu.Unlock()
	log.Printf("enrich: loaded %d aircraft, %d routes, %d airports, %d classifications from %s",
		len(e.byHex), len(e.byCS), len(e.airports), len(e.classifications), e.path)
	return nil
}

func (e *Enricher) Save() error {
	e.mu.RLock()
	apj := make(map[string]airportEntryJSON, len(e.airports))
	for icao, a := range e.airports {
		apj[icao] = airportEntryJSON{Airport: a.Airport, Fetched: a.fetched}
	}
	classes := make(map[string]*ClassEntry, len(e.classifications))
	for k, v := range e.classifications {
		classes[k] = v
	}
	f := enrichFile{ByHex: e.byHex, ByCS: e.byCS, Airports: apj, Classifications: classes}
	e.mu.RUnlock()
	b, err := json.MarshalIndent(&f, "", "  ")
	if err != nil {
		return err
	}
	tmp := e.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, e.path)
}

func (e *Enricher) Persist(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for range t.C {
		e.mu.RLock()
		d := e.dirty
		e.mu.RUnlock()
		if !d {
			continue
		}
		if err := e.Save(); err != nil {
			log.Printf("enrich: save: %v", err)
			continue
		}
		e.mu.Lock()
		e.dirty = false
		e.mu.Unlock()
	}
}

// Lookup returns cached + freshly fetched data for a hex/callsign combo.
// Missing data triggers a blocking fetch (deduped across callers).
func (e *Enricher) Lookup(hex, callsign string) EnrichResult {
	hex = sanitizeHex(hex)
	cs := sanitizeCallsign(callsign)

	ac := e.FetchAircraft(hex)
	var rt *RouteInfo
	if cs != "" {
		rt = e.fetchRoute(cs)
		if rt != nil {
			rt.Source = "adsbdb"
		}
	}
	// If adsbdb gave us no route (or no origin/destination), ask OpenSky what
	// flight this airframe has actually been on in the last few hours.
	if (rt == nil || rt.Origin == nil || rt.Destination == nil) && hex != "" && e.opensky != nil && e.opensky.Enabled() {
		if obs := e.openskyRoute(hex); obs != nil {
			if rt == nil {
				rt = obs
			} else {
				// Preserve airline metadata from adsbdb; overlay observed airports.
				if rt.Origin == nil {
					rt.Origin = obs.Origin
				}
				if rt.Destination == nil {
					rt.Destination = obs.Destination
				}
				rt.Source = "adsbdb+opensky"
				rt.ObservedAt = obs.ObservedAt
			}
		}
	}
	return EnrichResult{
		Aircraft:       ac,
		Route:          rt,
		Classification: e.Classification(hex),
		UpdatedAt:      time.Now().UTC(),
	}
}

// ClassifyOperator maps an operator/owner string to a category. Returns ""
// if no confident match (treat as "commercial" default client-side).
func ClassifyOperator(text string) string {
	s := strings.ToLower(text)
	switch {
	case firePattern.MatchString(s):
		return "fire"
	case policePattern.MatchString(s):
		return "police"
	case militaryPattern.MatchString(s):
		return "military"
	case cargoPattern.MatchString(s):
		return "cargo"
	}
	return ""
}

var (
	firePattern     = regexp.MustCompile(`\bfire\b|cal ?fire|forest service|\busfs\b|aerial firefight|tanker \d+`)
	policePattern   = regexp.MustCompile(`\bpolice\b|sheriff|highway patrol|\blapd\b|\blasd\b|\bchp\b|customs|border patrol|law enforcement|\bcbp\b|\bfbi\b|\bdea\b|\batf\b|\bice\b`)
	militaryPattern = regexp.MustCompile(`\bair ?force\b|\barmy\b|\bnavy\b|marine corps|coast guard|national guard|\busaf\b|\busmc\b|\busn\b|\bmilitary\b|\bnato\b|royal air force|\braf\b|bundeswehr|luftwaffe|jasdf|jgsdf|defense forces|ministry of defen[cs]e|dept\.? of defen[cs]e`)
	cargoPattern    = regexp.MustCompile(`\bcargo\b|\bfreight\b|\bexpress\b|\blogistics\b|kalitta|atlas air|cargolux|fedex|ups airlines|\bdhl\b|nippon cargo|polar air cargo|ameriflight`)
)

// openskyRoute queries OpenSky for recent flights for this hex and resolves
// airport ICAO codes into full Airport objects via adsbdb.
// Results are cached under the hex key (separate from the callsign-keyed
// adsbdb route cache) so we don't hammer OpenSky.
func (e *Enricher) openskyRoute(hex string) *RouteInfo {
	// Reuse byHex cache with a composite key suffix to store OpenSky result.
	key := "os:" + hex
	e.mu.RLock()
	ent, ok := e.byCS[key] // piggyback on byCS for route-like cache
	e.mu.RUnlock()
	if ok && time.Since(ent.Fetched) < e.ttl/2 { // half TTL for observed flights
		return ent.Route
	}
	if ch, busy := e.inflight.LoadOrStore(key, make(chan struct{})); busy {
		<-ch.(chan struct{})
		e.mu.RLock()
		ent = e.byCS[key]
		e.mu.RUnlock()
		if ent != nil {
			return ent.Route
		}
		return nil
	}
	ch := func() chan struct{} { v, _ := e.inflight.Load(key); return v.(chan struct{}) }()
	defer func() { close(ch); e.inflight.Delete(key) }()

	depICAO, arrICAO, firstSeen, err := e.opensky.RecentFlight(hex, 4*time.Hour)
	var rt *RouteInfo
	if err == nil && (depICAO != "" || arrICAO != "") {
		rt = &RouteInfo{Source: "opensky", ObservedAt: &firstSeen}
		if depICAO != "" {
			rt.Origin = e.airport(depICAO)
		}
		if arrICAO != "" {
			rt.Destination = e.airport(arrICAO)
		}
	}
	e.mu.Lock()
	e.byCS[key] = &enrichEntry{Route: rt, Fetched: time.Now().UTC(), NoRoute: rt == nil}
	e.dirty = true
	e.mu.Unlock()
	return rt
}

func (e *Enricher) FetchAircraft(hex string) *AircraftInfo {
	if hex == "" {
		return nil
	}
	e.mu.RLock()
	ent, ok := e.byHex[hex]
	e.mu.RUnlock()
	if ok && time.Since(ent.Fetched) < e.ttl {
		return ent.Aircraft
	}

	// dedupe
	key := "a:" + hex
	if ch, busy := e.inflight.LoadOrStore(key, make(chan struct{})); busy {
		<-ch.(chan struct{})
		e.mu.RLock()
		ent = e.byHex[hex]
		e.mu.RUnlock()
		if ent != nil {
			return ent.Aircraft
		}
		return nil
	}
	ch := func() chan struct{} { v, _ := e.inflight.Load(key); return v.(chan struct{}) }()
	defer func() { close(ch); e.inflight.Delete(key) }()

	ac := e.adsbdbAircraft(hex)
	ent = &enrichEntry{Aircraft: ac, Fetched: time.Now().UTC(), NoAircraft: ac == nil}
	e.mu.Lock()
	e.byHex[hex] = ent
	e.dirty = true
	e.mu.Unlock()
	return ac
}

func (e *Enricher) fetchRoute(cs string) *RouteInfo {
	e.mu.RLock()
	ent, ok := e.byCS[cs]
	e.mu.RUnlock()
	if ok && time.Since(ent.Fetched) < e.ttl {
		return ent.Route
	}
	key := "r:" + cs
	if ch, busy := e.inflight.LoadOrStore(key, make(chan struct{})); busy {
		<-ch.(chan struct{})
		e.mu.RLock()
		ent = e.byCS[cs]
		e.mu.RUnlock()
		if ent != nil {
			return ent.Route
		}
		return nil
	}
	ch := func() chan struct{} { v, _ := e.inflight.Load(key); return v.(chan struct{}) }()
	defer func() { close(ch); e.inflight.Delete(key) }()

	rt := e.adsbdbRoute(cs)
	ent = &enrichEntry{Route: rt, Fetched: time.Now().UTC(), NoRoute: rt == nil}
	e.mu.Lock()
	e.byCS[cs] = ent
	e.dirty = true
	e.mu.Unlock()
	return rt
}

type adsbdbAircraftResp struct {
	Response struct {
		Aircraft *AircraftInfo `json:"aircraft"`
	} `json:"response"`
}
type adsbdbRouteResp struct {
	Response struct {
		FlightRoute *RouteInfo `json:"flightroute"`
	} `json:"response"`
}

func (e *Enricher) adsbdbAircraft(hex string) *AircraftInfo {
	url := "https://api.adsbdb.com/v0/aircraft/" + hex
	var r adsbdbAircraftResp
	if err := e.getJSON(url, &r); err != nil {
		return nil
	}
	return r.Response.Aircraft
}

func (e *Enricher) adsbdbRoute(cs string) *RouteInfo {
	url := "https://api.adsbdb.com/v0/callsign/" + cs
	var r adsbdbRouteResp
	if err := e.getJSON(url, &r); err != nil {
		return nil
	}
	return r.Response.FlightRoute
}

func (e *Enricher) getJSON(url string, out any) error {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", e.userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		io.Copy(io.Discard, resp.Body)
		return &httpErr{Code: resp.StatusCode, URL: url}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type httpErr struct {
	Code int
	URL  string
}

func (e *httpErr) Error() string { return http.StatusText(e.Code) }

func sanitizeHex(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			out = append(out, c)
		case c >= 'a' && c <= 'f':
			out = append(out, c)
		case c >= 'A' && c <= 'F':
			out = append(out, c+('a'-'A'))
		}
	}
	return string(out)
}

func sanitizeCallsign(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			out = append(out, c)
		case c >= 'a' && c <= 'z':
			out = append(out, c-('a'-'A'))
		}
	}
	return string(out)
}
// Airport lookup via adsbdb's free airport endpoint. Cached in the Enricher.
type adsbdbAirportResp struct {
	Response struct {
		Airport *Airport `json:"airport"`
	} `json:"response"`
}

func (e *Enricher) airport(icao string) *Airport {
	icao = strings.ToUpper(strings.TrimSpace(icao))
	if icao == "" {
		return nil
	}
	e.mu.RLock()
	if a, ok := e.airports[icao]; ok && time.Since(a.fetched) < e.ttl {
		e.mu.RUnlock()
		return a.Airport
	}
	e.mu.RUnlock()

	api := "https://api.adsbdb.com/v0/airport/" + icao
	var r adsbdbAirportResp
	if err := e.getJSON(api, &r); err != nil {
		log.Printf("airport %s: %v", icao, err)
	}
	e.mu.Lock()
	e.airports[icao] = &airportEntry{Airport: r.Response.Airport, fetched: time.Now().UTC()}
	e.dirty = true
	e.mu.Unlock()
	return r.Response.Airport
}
