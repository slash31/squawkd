package server

import (
	"bufio"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"squawkd/internal/dump1090"
	"squawkd/internal/enrich"
	"squawkd/internal/flightaware"
	"squawkd/internal/photos"
	"squawkd/internal/tiles"
)

//go:embed web
var webFS embed.FS

type Server struct {
	Poller        *dump1090.Poller
	Enricher      *enrich.Enricher
	Tiles         *tiles.TileCache
	Photos        *photos.PhotoCache
	FlightAware   *flightaware.Client
	SightingsPath string
	Lat, Lon      float64
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/aircraft", s.handleAircraft)
	mux.HandleFunc("/api/enrich", s.handleEnrich)
	mux.HandleFunc("/api/flightaware", s.handleFlightAware)
	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/sightings", s.handleSightings)
	mux.HandleFunc("/tile/", s.handleTile)
	mux.HandleFunc("/photo", s.Photos.ServePhoto)

	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Embedded assets change only across binary rebuilds. Tell browsers to
		// revalidate every request so users don't get stuck on a cached app.js
		// after a squawkd upgrade.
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
		w.WriteHeader(http.StatusPaymentRequired) // 402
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
	// Classify from FA data and persist the category override if it's
	// anything other than plain commercial. Once set, the category lives
	// in enrich.json forever and only updates when this endpoint runs again.
	var classification *enrich.ClassEntry
	if fl != nil && hex != "" {
		// FA's operator is an ICAO airline-style code (e.g. "LAPD", "NGT").
		// Combine with adsbdb's registered owner and aircraft type for best
		// chance of matching police/fire/military/cargo patterns.
		owner := ""
		if ac := s.Enricher.FetchAircraft(hex); ac != nil {
			owner = ac.RegisteredOwner
		}
		blob := owner + " " + fl.Operator + " " + fl.Type
		if cat := enrich.ClassifyOperator(blob); cat != "" {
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

// handleSightings returns the last N non-civilian sightings as JSONL.
// Query params: ?limit=100 (default 200, max 2000), ?event=glendora_overflight (optional filter).
func (s *Server) handleSightings(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, _ := strconv.Atoi(l); n > 0 && n <= 2000 {
			limit = n
		}
	}
	eventFilter := r.URL.Query().Get("event")

	f, err := os.Open(s.SightingsPath)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
		return
	}
	defer f.Close()

	// Simple approach: read entire file, return last N. File is small (one
	// JSON line per non-civilian sighting; over a year you might see
	// low-thousands of lines).
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var lines []string
	for scanner.Scan() {
		line := scanner.Text()
		if eventFilter != "" && !strings.Contains(line, `"event":"`+eventFilter+`"`) {
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte("["))
	for i, l := range lines {
		if i > 0 {
			w.Write([]byte(","))
		}
		w.Write([]byte(l))
	}
	w.Write([]byte("]"))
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
		// Skip noisy paths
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
