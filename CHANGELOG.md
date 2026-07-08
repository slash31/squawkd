# Changelog

## 1.2

### Added
- **Configurable classifier.** New `classifications` section in `config.json`: an ordered list of `{name, match_operator, exclude_operator?, regions?}` rules plus a `hex_overrides` map. Replaces the hardcoded regex patterns and `seedHex` map that lived in `internal/enrich/`. Categories are free-form strings — define your own (e.g. `"LASD"`, `"los_angeles_police"`) and add them to `tracking.entities` to open sessions for them.
- **Per-region rule scoping.** A rule with a non-empty `regions` array only fires when the airframe is currently inside one of the named GeoJSON regions. Lets you narrow a category like `"LASD"` to LA County without polluting matches elsewhere. Empty / omitted `regions` = global rule.
- **Auto-migration.** Pre-1.2 configs (no `classifications` section) are upgraded on first load: defaults are dropped in and the file rewritten so the user can edit it. Existing `tracking`, `regions`, `https` settings preserved verbatim.
- **`exclude_operator` regex** on each rule, so false positives can be carved out without contorting the include regex.

### Fixed
- **"DHS Operations, LLC" misclassification.** A private US logistics firm whose name tripped `\bdhs\b` was being tagged `federal non-civilian`. The default `federal non-civilian` rule now excludes it via `exclude_operator: "dhs operations"`.

### Changed
- `enrich.ClassifyOperator()` (package function) and `enrich.KnownCategory()` (package function) are gone. Use the new `(*enrich.Classifier).Classify(text, activeRegions)` and `(*enrich.Classifier).KnownCategory(hex)` methods on the classifier built at startup from config.
- The immutable military hex blocks (US DoD, UK MoD, German military) stay hard-coded in `internal/enrich/known.go` — they're international convention, not user-tunable.
- `User-Agent` default is now `squawkd/1.2 (self-hosted)`.

### Note on the manual FlightAware popup
The manual FA-lookup endpoint runs without positional context, so only global rules (empty `regions`) can fire there. Region-scoped rules apply only in the live auto-classifier scan. Make rules global if you need them on manual click too.

## 1.1

### Added
- **Unified config file** at `~/.cache/squawkd/config.json` with three sections: `tracking`, `regions`, and optional `https`. Replaces the standalone `regions.json`; the `-regions` flag is gone, new `-config` flag overrides the path.
- **SQLite-backed session + path history** (`tracks.sqlite`, via `modernc.org/sqlite` — pure Go, CGO-free). Replaces the append-only `sightings.ndjson` log.
- **Flight path sampling.** Every open session now records a `(ts, lat, lon, alt, speed, track)` point at `tracking.sample_interval` (default 30 s). New `GET /api/sessions/{id}/path` endpoint returns the ordered samples.
- **"Show Path" toggle** in the log panel draws each session's path on the map as a bright orange polyline labeled with tail number or callsign.
- **Retention pruning.** Sessions + path points older than `tracking.retention` (default 7 d) are removed on startup and every 24 h. `-tracked-object-retention` flag overrides the config value.
- **GeoJSON polygon regions.** Regions are a `FeatureCollection` in the config, including `Polygon` and `MultiPolygon` geometries with hole support. Ray-cast point-in-polygon replaces the old bbox test.
- **Per-region color.** `properties.color` on any Feature overrides the global `region_color` (also configurable).
- **`federal non-civilian` category.** Broken out from `police` — matches CBP, ICE / HSI, FBI, DEA, ATF, USMS, USSS, DHS air, Federal Air Marshals, NOAA, NASA. USCG stays `military`, USFS stays `fire`.
- **Configurable tracking entities.** `tracking.entities` gates which categories open sessions (default: `military`, `fire`, `police`, `federal non-civilian`). Names also recognized: `cargo`, `commercial`, `private`.
- **HTTPS via Let's Encrypt / `autocert`.** When `https.fqdn` is set, squawkd serves TLS on `-listen` (new default `:8443`), auto-acquires + renews the cert, and runs a companion HTTP listener on `-acme-listen` (new default `:8080`) that answers ACME HTTP-01 challenges and redirects everything else to HTTPS. Certs cached in `<cache>/autocert/`.
- New flags: `-config`, `-tracked-object-retention`, `-acme-listen`, `-https-fqdn`, `-https-email`.

### Changed
- Log panel renamed **"Tracked Aircraft Activity Log"** (from "Non-Civilian Sightings").
- Each row is now one *session* — a contiguous visibility window — with **Start Time** and **End Time** columns in place of a single Time column. The Regions column is the union of configured regions the airframe flew through during the session. The old Event column is gone.
- Panel sizing is responsive: 100 % of the viewport on phones / tablets, 70 % on a landscape computer display.
- Sessions close after the airframe has been absent from the feed for **15 minutes** (was previously conflated with the overflight cooldown).
- `-listen` default changed from `:8080` to `:8443`.
- User-Agent default is now `squawkd/1.1 (self-hosted)`.

### Removed
- `regions.json` config file and the `-regions` flag (replaced by unified `config.json` + `-config`).
- `sightings.ndjson` is no longer written — existing files are ignored by the new binary and can be archived / deleted.
- Old event types `"initial id"` and `"overflight"` — sessions are now the only record type.

## 1.0

Initial public release.
