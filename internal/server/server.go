package server

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"

	"squawkd/internal/config"
	"squawkd/internal/dump1090"
	"squawkd/internal/enrich"
	"squawkd/internal/flightaware"
	"squawkd/internal/photos"
	"squawkd/internal/sightings"
	"squawkd/internal/tiles"
	"squawkd/internal/tracks"
)

//go:embed web
var webFS embed.FS

type Server struct {
	Poller         *dump1090.Poller
	Enricher       *enrich.Enricher
	Classifier     *enrich.Classifier
	Tiles          *tiles.TileCache
	Photos         *photos.PhotoCache
	FlightAware   *flightaware.Client
	Tracks         *tracks.Store
	AutoClassifier *sightings.AutoClassifier
	Config         *config.Config
	Lat, Lon       float64
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/aircraft", s.handleAircraft)
	mux.HandleFunc("/api/enrich", s.handleEnrich)
	mux.HandleFunc("/api/flightaware", s.handleFlightAware)
	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/sightings", s.handleSightings)
	mux.HandleFunc("/api/sessions/", s.handleSession) // /api/sessions/{id}/path
	mux.HandleFunc("/api/regions", s.handleRegions)
	mux.HandleFunc("/tile/", s.handleTile)
	mux.HandleFunc("/photo", s.Photos.ServePhoto)

	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		fileServer.ServeHTTP(w, r)
	}))

	return withLogging(mux)
}

func (s *Server) handleAircraft(w http.ResponseWriter, r *http.Request) {
	snap := s.Poller.Latest()
	aircraft := snap.Aircraft
	if aircraft == nil {
		aircraft = []dump1090.Aircraft{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"now":      snap.Now.Unix(),
		"messages": snap.Messages,
		"aircraft": aircraft,
	})
}

func (s *Server) handleEnrich(w http.ResponseWriter, r *http.Request) {
	hex := r.URL.Query().Get("hex")
	cs := r.URL.Query().Get("cs")
	if hex == "" {
		http.Error(w, "hex required", http.StatusBadRequest)
		return
	}
	res := s.Enricher.Lookup(hex, cs)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(res)
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	out := map[string]any{
		"lat":                 s.Lat,
		"lon":                 s.Lon,
		"flightaware_enabled": s.FlightAware != nil && s.FlightAware.Enabled(),
	}
	if s.FlightAware != nil && s.FlightAware.Enabled() {
		cost, budget, over, last := s.FlightAware.BudgetStatus()
		out["flightaware_cost"] = cost
		out["flightaware_budget"] = budget
		out["flightaware_over_budget"] = over
		if !last.IsZero() {
			out["flightaware_last_check"] = last.UTC()
		}
	}
	if s.Config != nil {
		out["tracking"] = map[string]any{
			"entities":        s.Config.Tracking.Entities,
			"sample_interval": s.Config.Tracking.SampleInterval.Std().String(),
			"retention":       s.Config.Tracking.Retention.Std().String(),
		}
		if s.Config.RegionColor != "" {
			out["region_color"] = s.Config.RegionColor
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) handleFlightAware(w http.ResponseWriter, r *http.Request) {
	if s.FlightAware == nil || !s.FlightAware.Enabled() {
		http.Error(w, "flightaware not configured", http.StatusNotImplemented)
		return
	}
	ident := strings.TrimSpace(r.URL.Query().Get("ident"))
	hex := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hex")))
	if ident == "" {
		http.Error(w, "ident required", http.StatusBadRequest)
		return
	}
	fl, err := s.FlightAware.Lookup(ident)
	if err == flightaware.ErrOverBudget {
		cost, budget, _, _ := s.FlightAware.BudgetStatus()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":        "flightaware_over_budget",
			"monthly_cost": cost,
			"budget":       budget,
		})
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	var classification *enrich.ClassEntry
	if fl != nil && hex != "" {
		owner := ""
		if ac := s.Enricher.FetchAircraft(hex); ac != nil {
			owner = ac.RegisteredOwner
		}
		blob := owner + " " + fl.Operator + " " + fl.Type
		// Manual FA-lookup endpoint runs without positional context, so
		// only global classification rules can fire here. Region-scoped
		// rules (e.g. "LASD only when over LA County") apply only in the
		// auto-classifier's live scan path.
		if cat := s.Classifier.Classify(blob, nil); cat != "" {
			classification = &enrich.ClassEntry{
				Category:  cat,
				Operator:  firstNonEmpty(owner, fl.Operator),
				Source:    "flightaware",
				UpdatedAt: time.Now().UTC(),
			}
			s.Enricher.SetClassification(hex, classification)
		}
	}

	cost, budget, over, _ := s.FlightAware.BudgetStatus()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ident":          ident,
		"flight":         fl,
		"classification": classification,
		"monthly_cost":   cost,
		"budget":         budget,
		"over_budget":    over,
	})
}

// handleSightings returns finalized sessions from the tracks database
// (newest last in the returned array, to match the file-append order of
// the old NDJSON log) merged with any live sessions currently held by the
// auto-classifier. Live sessions have `end_ts` absent.
func (s *Server) handleSightings(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, _ := strconv.Atoi(l); n > 0 && n <= 2000 {
			limit = n
		}
	}

	var finalized []tracks.Session
	if s.Tracks != nil {
		list, err := s.Tracks.ListFinalized(limit)
		if err != nil {
			http.Error(w, "query: "+err.Error(), http.StatusInternalServerError)
			return
		}
		// ListFinalized returns newest-first; the UI's prior ordering was
		// append-order (oldest first). Reverse to keep frontend logic stable.
		for i := len(list) - 1; i >= 0; i-- {
			finalized = append(finalized, list[i])
		}
	}

	var active []tracks.Session
	if s.AutoClassifier != nil {
		active = s.AutoClassifier.ActiveSessions()
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	all := append(finalized, active...)
	_ = json.NewEncoder(w).Encode(all)
}

// handleSession handles `/api/sessions/{id}/path`. Returns the sampled
// path points for the given session, ordered by timestamp ascending. For
// active (in-memory) sessions the same query works — the rows have been
// flushed to SQLite at every sample.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 || parts[1] != "path" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, "bad session id", http.StatusBadRequest)
		return
	}
	if s.Tracks == nil {
		http.Error(w, "tracks store unavailable", http.StatusServiceUnavailable)
		return
	}
	points, err := s.Tracks.GetPath(id)
	if err != nil {
		http.Error(w, "query: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(points)
}

// handleRegions hands the raw GeoJSON FeatureCollection from the config
// back to the frontend so it can render with L.geoJSON().
func (s *Server) handleRegions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	if s.Config == nil {
		w.Write([]byte(`{"type":"FeatureCollection","features":[]}`))
		return
	}
	_ = json.NewEncoder(w).Encode(s.Config.Regions)
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func (s *Server) handleTile(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/tile/")
	p = strings.TrimSuffix(p, ".png")
	parts := strings.Split(p, "/")
	if len(parts) != 3 {
		http.Error(w, "bad tile path", http.StatusBadRequest)
		return
	}
	s.Tiles.ServeTile(w, r, parts[0], parts[1], parts[2])
}

func withLogging(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		lw := &loggingWriter{ResponseWriter: w, status: 200}
		h.ServeHTTP(lw, r)
		if strings.HasPrefix(r.URL.Path, "/api/aircraft") || strings.HasPrefix(r.URL.Path, "/tile/") {
			return
		}
		fmt.Printf("%s %s %d %s\n", r.Method, r.URL.Path, lw.status, time.Since(start).Round(time.Millisecond))
	})
}

type loggingWriter struct {
	http.ResponseWriter
	status int
}

func (w *loggingWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}
