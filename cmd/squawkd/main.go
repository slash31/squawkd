package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"squawkd/internal/dump1090"
	"squawkd/internal/enrich"
	"squawkd/internal/flightaware"
	"squawkd/internal/opensky"
	"squawkd/internal/photos"
	"squawkd/internal/regions"
	"squawkd/internal/server"
	"squawkd/internal/sightings"
	"squawkd/internal/tiles"
)

func main() {
	var (
		listen         = flag.String("listen", ":8080", "HTTP listen address")
		dump1090Path   = flag.String("dump1090", "/run/dump1090-mutability/aircraft.json", "Path to dump1090 aircraft.json")
		pollEvery      = flag.Duration("poll", time.Second, "How often to re-read aircraft.json")
		cacheDir       = flag.String("cache", defaultCacheDir(), "Directory for on-disk caches (tiles, photos, enrich)")
		enrichTTL      = flag.Duration("enrich-ttl", 7*24*time.Hour, "TTL for aircraft/route enrichment cache")
		tileTTL        = flag.Duration("tile-ttl", 30*24*time.Hour, "TTL for OSM tile cache")
		photoTTL       = flag.Duration("photo-ttl", 30*24*time.Hour, "TTL for aircraft photo cache")
		userAgent      = flag.String("user-agent", "squawkd/1.0 (self-hosted)", "User-Agent for outbound requests")
		lat            = flag.Float64("lat", 34.05, "Receiver latitude for initial map center")
		lon            = flag.Float64("lon", -118.25, "Receiver longitude for initial map center")
		osClientID     = flag.String("opensky-client-id", os.Getenv("OPENSKY_CLIENT_ID"), "OpenSky OAuth2 client ID (enables observed-flight fallback)")
		osClientSecret = flag.String("opensky-client-secret", os.Getenv("OPENSKY_CLIENT_SECRET"), "OpenSky OAuth2 client secret")
		faKey          = flag.String("flightaware-key", os.Getenv("FLIGHTAWARE_API_KEY"), "FlightAware AeroAPI key (enables authoritative on-click route lookups)")
		faBudget       = flag.Float64("flightaware-budget", envFloat("FLIGHTAWARE_BUDGET_USD", 1.0), "Monthly FlightAware spend cap in USD; lookups are blocked once this is reached")
		regionsPath    = flag.String("regions", "", "Path to regions config JSON (default: <cache>/regions.json)")
	)
	flag.Parse()

	if err := os.MkdirAll(*cacheDir, 0o755); err != nil {
		log.Fatalf("cache dir: %v", err)
	}

	poller := dump1090.NewPoller(*dump1090Path, *pollEvery)
	go poller.Run()

	enricher := enrich.NewEnricher(filepath.Join(*cacheDir, "enrich.json"), *enrichTTL, *userAgent)
	if err := enricher.Load(); err != nil {
		log.Printf("enrich: load: %v (starting fresh)", err)
	}
	osc := opensky.NewClient(*osClientID, *osClientSecret, *userAgent)
	if osc.Enabled() {
		log.Printf("opensky: enabled (OAuth2 client=%q)", *osClientID)
		enricher.WithOpenSky(osc)
	} else {
		log.Printf("opensky: disabled (no OPENSKY_CLIENT_ID/SECRET); routes come from adsbdb only")
	}
	go enricher.Persist(2 * time.Minute)

	tileCache := tiles.NewTileCache(filepath.Join(*cacheDir, "tiles"), *tileTTL, *userAgent)
	photoCache := photos.NewPhotoCache(filepath.Join(*cacheDir, "photos"), *photoTTL, *userAgent)

	fa := flightaware.NewClient(*faKey, *userAgent, *faBudget)
	if fa.Enabled() {
		log.Printf("flightaware: enabled (on-click lookups, $%.2f/month cap)", *faBudget)
		go func() {
			if err := fa.CheckBudget(); err != nil {
				log.Printf("flightaware: initial budget check failed: %v", err)
			} else {
				cost, budget, over, _ := fa.BudgetStatus()
				log.Printf("flightaware: month-to-date $%.4f of $%.2f cap (blocked=%v)", cost, budget, over)
			}
		}()
	}

	sightingsLog, err := sightings.OpenSightingsLog(filepath.Join(*cacheDir, "sightings.ndjson"))
	if err != nil {
		log.Fatalf("sightings log: %v", err)
	}
	defer sightingsLog.Close()

	rp := *regionsPath
	if rp == "" {
		rp = filepath.Join(*cacheDir, "regions.json")
	}
	regionSet, err := regions.LoadRegions(rp)
	if err != nil {
		log.Printf("regions: %v (continuing with no regions)", err)
	}

	ac := sightings.NewAutoClassifier(poller, enricher, fa, sightingsLog, regionSet)
	go ac.Run()
	log.Printf("auto-classifier running (budget-aware, max 30 FA lookups/hour)")

	srv := &server.Server{
		Poller:        poller,
		Enricher:      enricher,
		Tiles:         tileCache,
		Photos:        photoCache,
		FlightAware:   fa,
		SightingsPath: filepath.Join(*cacheDir, "sightings.ndjson"),
		Lat:           *lat,
		Lon:           *lon,
	}

	mux := srv.Routes()
	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("squawkd listening on %s (dump1090=%s, cache=%s)", *listen, *dump1090Path, *cacheDir)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	log.Println("shutting down")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	_ = enricher.Save()
}

func envFloat(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	var f float64
	if _, err := fmt.Sscanf(v, "%f", &f); err == nil {
		return f
	}
	return def
}

func defaultCacheDir() string {
	if d := os.Getenv("XDG_CACHE_HOME"); d != "" {
		return filepath.Join(d, "squawkd")
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		return filepath.Join(home, ".cache", "squawkd")
	}
	return "/var/cache/squawkd"
}
