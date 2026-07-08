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

	"golang.org/x/crypto/acme/autocert"

	"squawkd/internal/config"
	"squawkd/internal/dump1090"
	"squawkd/internal/enrich"
	"squawkd/internal/flightaware"
	"squawkd/internal/opensky"
	"squawkd/internal/photos"
	"squawkd/internal/server"
	"squawkd/internal/sightings"
	"squawkd/internal/tiles"
	"squawkd/internal/tracks"
)

func main() {
	var (
		listen         = flag.String("listen", ":8443", "Main listen address. TLS when https.fqdn is set in the config; plain HTTP otherwise.")
		acmeListen     = flag.String("acme-listen", ":8080", "HTTP listener for ACME HTTP-01 challenges + redirect to HTTPS. External :80 must NAT to this port for Let's Encrypt to reach us.")
		httpsFQDN      = flag.String("https-fqdn", "", "FQDN to request a Let's Encrypt cert for. Overrides https.fqdn in the config.")
		httpsEmail     = flag.String("https-email", "", "Contact email for Let's Encrypt account registration. Overrides https.email in the config.")
		dump1090Path   = flag.String("dump1090", "/run/dump1090-mutability/aircraft.json", "Path to dump1090 aircraft.json")
		pollEvery      = flag.Duration("poll", time.Second, "How often to re-read aircraft.json")
		cacheDir       = flag.String("cache", defaultCacheDir(), "Directory for on-disk caches (tiles, photos, enrich, tracks db)")
		enrichTTL      = flag.Duration("enrich-ttl", 7*24*time.Hour, "TTL for aircraft/route enrichment cache")
		tileTTL        = flag.Duration("tile-ttl", 30*24*time.Hour, "TTL for OSM tile cache")
		photoTTL       = flag.Duration("photo-ttl", 30*24*time.Hour, "TTL for aircraft photo cache")
		userAgent      = flag.String("user-agent", "squawkd/1.2 (self-hosted)", "User-Agent for outbound requests")
		lat            = flag.Float64("lat", 34.05, "Receiver latitude for initial map center")
		lon            = flag.Float64("lon", -118.25, "Receiver longitude for initial map center")
		osClientID     = flag.String("opensky-client-id", os.Getenv("OPENSKY_CLIENT_ID"), "OpenSky OAuth2 client ID (enables observed-flight fallback)")
		osClientSecret = flag.String("opensky-client-secret", os.Getenv("OPENSKY_CLIENT_SECRET"), "OpenSky OAuth2 client secret")
		faKey          = flag.String("flightaware-key", os.Getenv("FLIGHTAWARE_API_KEY"), "FlightAware AeroAPI key (enables authoritative on-click route lookups)")
		faBudget       = flag.Float64("flightaware-budget", envFloat("FLIGHTAWARE_BUDGET_USD", 1.0), "Monthly FlightAware spend cap in USD; lookups are blocked once this is reached")
		configPath     = flag.String("config", "", "Path to unified config (tracking + regions). Default: <cache>/config.json")
		retentionFlag  = flag.Duration("tracked-object-retention", 0, "Override tracking.retention from config (e.g. 168h). Zero means 'use config value'.")
	)
	flag.Parse()

	if err := os.MkdirAll(*cacheDir, 0o755); err != nil {
		log.Fatalf("cache dir: %v", err)
	}

	cfgPath := *configPath
	if cfgPath == "" {
		cfgPath = filepath.Join(*cacheDir, "config.json")
	}
	cfg, regionSet, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	// CLI retention overrides the on-disk config when the flag is non-zero.
	if *retentionFlag > 0 {
		cfg.Tracking.Retention = config.Duration(*retentionFlag)
		log.Printf("tracking: retention overridden via flag to %s", retentionFlag.String())
	}

	poller := dump1090.NewPoller(*dump1090Path, *pollEvery)
	go poller.Run()

	enricher := enrich.NewEnricher(filepath.Join(*cacheDir, "enrich.json"), *enrichTTL, *userAgent)
	if err := enricher.Load(); err != nil {
		log.Printf("enrich: load: %v (starting fresh)", err)
	}

	classifier, err := enrich.NewClassifier(*cfg.Classifications)
	if err != nil {
		log.Fatalf("classifications: %v", err)
	}
	log.Printf("classifications: %d rule(s), %d hex override(s)", classifier.RuleCount(), classifier.HexOverrideCount())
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

	trackStore, err := tracks.Open(filepath.Join(*cacheDir, "tracks.sqlite"))
	if err != nil {
		log.Fatalf("tracks: open: %v", err)
	}
	defer trackStore.Close()

	// Prune on startup, then every 24h in the background.
	retention := cfg.Tracking.Retention.Std()
	pruneNow := func() {
		cutoff := time.Now().Add(-retention)
		n, err := trackStore.Prune(cutoff)
		if err != nil {
			log.Printf("tracks: prune: %v", err)
			return
		}
		if n > 0 {
			log.Printf("tracks: pruned %d session(s) older than %s (%s retention)",
				n, cutoff.UTC().Format(time.RFC3339), retention)
		} else {
			log.Printf("tracks: prune ok (nothing older than %s)", retention)
		}
	}
	pruneNow()
	go func() {
		t := time.NewTicker(24 * time.Hour)
		defer t.Stop()
		for range t.C {
			pruneNow()
		}
	}()

	ac := sightings.NewAutoClassifier(poller, enricher, classifier, fa, trackStore, regionSet, &cfg.Tracking)
	if err := ac.Rehydrate(); err != nil {
		log.Printf("tracks: rehydrate: %v (starting with empty active set)", err)
	}
	go ac.Run()
	log.Printf("auto-classifier running: tracking=%v sample=%s timeout=15m (budget-aware, max 30 FA lookups/hour)",
		cfg.Tracking.Entities, cfg.Tracking.SampleInterval.Std())

	srv := &server.Server{
		Poller:         poller,
		Enricher:       enricher,
		Classifier:     classifier,
		Tiles:          tileCache,
		Photos:         photoCache,
		FlightAware:    fa,
		Tracks:         trackStore,
		AutoClassifier: ac,
		Config:         cfg,
		Lat:            *lat,
		Lon:            *lon,
	}

	mux := srv.Routes()
	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Resolve TLS settings: CLI flags override config.
	fqdn := cfg.HTTPS.FQDN
	if *httpsFQDN != "" {
		fqdn = *httpsFQDN
	}
	email := cfg.HTTPS.Email
	if *httpsEmail != "" {
		email = *httpsEmail
	}

	var acmeSrv *http.Server
	if fqdn != "" {
		autocertDir := filepath.Join(*cacheDir, "autocert")
		if err := os.MkdirAll(autocertDir, 0o700); err != nil {
			log.Fatalf("autocert dir: %v", err)
		}
		m := &autocert.Manager{
			Cache:      autocert.DirCache(autocertDir),
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(fqdn),
			Email:      email,
		}
		httpSrv.TLSConfig = m.TLSConfig()

		// Companion plain-HTTP listener: answers ACME challenges and
		// redirects everything else to the canonical https URL. The redirect
		// omits the port suffix — we expect the public :443 to NAT to
		// whatever port -listen is bound to, so users get a clean URL.
		fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://"+fqdn+r.URL.RequestURI(), http.StatusMovedPermanently)
		})
		acmeSrv = &http.Server{
			Addr:              *acmeListen,
			Handler:           m.HTTPHandler(fallback),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			log.Printf("acme/http listening on %s (for LE HTTP-01 challenges + redirect to https)", *acmeListen)
			if err := acmeSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Printf("acme/http: %v", err)
			}
		}()

		go func() {
			log.Printf("squawkd listening on https://%s%s (fqdn=%s, cache=%s, config=%s)",
				fqdn, *listen, fqdn, *cacheDir, cfgPath)
			if err := httpSrv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
				log.Fatalf("https: %v", err)
			}
		}()
	} else {
		log.Printf("https: no fqdn configured — serving plain HTTP (set https.fqdn in config or pass -https-fqdn to enable Let's Encrypt)")
		go func() {
			log.Printf("squawkd listening on %s (dump1090=%s, cache=%s, config=%s)", *listen, *dump1090Path, *cacheDir, cfgPath)
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("http: %v", err)
			}
		}()
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	log.Println("shutting down")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	if acmeSrv != nil {
		_ = acmeSrv.Shutdown(ctx)
	}
	ac.FlushAll()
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
