# squawkd

Self-hosted ADS-B viewer. Single Go binary, embedded web UI, on-disk caching for map tiles, aircraft photos, and route/airframe enrichment. Designed to run on a small SBC (Raspberry Pi, Orange Pi, etc.) alongside `dump1090`.

## What it does

- Reads the live aircraft list that `dump1090-mutability` writes to `/run/dump1090-mutability/aircraft.json` every second.
- Serves a Leaflet map at `http(s)://<host>:8443/` (default) showing each aircraft as an icon (cyan arrow for fixed-wing, orange rotor-cross for helicopters) labeled with callsign + ICAO hex.
- Click any aircraft for a popup with **Tail #, Airline/Owner, Callsign, Country, Aircraft (make+model), Route, Altitude, Speed, Heading, VS, Squawk** (with human-readable label), plus a thumbnail photo and links to JetPhotos / Planespotters / FAA registry.
- Enrichment data comes from the free [adsbdb.com](https://www.adsbdb.com/) API, cached on disk (default 7 days).
- OpenStreetMap tiles and aircraft photos are proxied through the service and cached on disk (default 30 days), so the Pi touches upstreams sparingly.

---

## ⚠ Third-party APIs — cost and rate disclaimer

`squawkd` can be configured to call third-party services on your behalf:
**adsbdb.com**, **OpenSky Network**, **FlightAware AeroAPI**, **OpenStreetMap tile servers**, **Planespotters / JetPhotos / airport-data**. Some of these are free, some are paid, and some have rate limits that — if exceeded — can incur charges, temporary bans, or permanent account suspension.

**You are fully responsible for any charges, throttling, or account actions that result from your running instance of this software**, including (but not limited to):

- FlightAware AeroAPI per-call charges once any free tier is exhausted.
- OpenSky Network rate-limit enforcement on your account.
- OpenStreetMap tile server bans for excessive traffic.
- Any other provider's terms-of-service consequences.

**The rate limits, spend caps, and monthly budget checks in this software are best-effort client-side guards. They are not guarantees.** They can fail for many reasons, including but not limited to:

- Clock skew or incorrect system time.
- Stale provider-side usage counters (e.g., FlightAware's `/account/usage` endpoint says it updates every 10 minutes, so a burst of calls can overshoot the cap before the next check).
- A bug in this software, in an upstream Go library, or in the provider's API.
- You running multiple instances against the same API key.
- You editing the code, changing flag defaults, or running with flags that disable the guards.
- Provider changes to pricing, endpoints, or quotas after this was written.

**FlightAware AeroAPI specifically does not offer a provider-side hard spend cap.** Their documentation is explicit: they bill you for every call you make, with no automatic shutoff at any threshold. They offer *usage alerts* (email/webhook notifications) but these are advisory only — they do not stop calls. That means the only protection against runaway spend is:

1. `squawkd`'s client-side `-flightaware-budget` cap (best-effort, see failure modes above).
2. Configuring AeroAPI **usage alerts** on the FlightAware dashboard so you get emailed when spending crosses thresholds you set.
3. **Revoking or rotating the API key** the moment something looks off. This is the only true kill-switch.

**Before enabling any paid API key:** configure usage alerts, check your usage regularly, and treat the client-side cap as a convenience, not a safety net. Rotate or revoke keys at any sign of abnormal spend. This software is provided "as is," with no warranty of any kind — see the LICENSE file for full terms.

---

## Hardware

- **RTL-SDR dongle** (RTL2832U + R820T2 tuner). A NooElec NESDR Smart, RTL-SDR Blog v3, or similar, ~$30.
- **1090 MHz antenna.** Any ¼-wave whip works indoors (a NooElec RaTLSnake stubby is fine to start). For outdoor / rooftop, use a tuned 1090 MHz antenna like the FlightAware 26" or a DIY cantenna; range goes from ~50 nmi to 250+ nmi.
- **A computer.** Raspberry Pi Zero 2W, Pi 3/4/5, Orange Pi, x86 mini-PC — anything with USB + Linux. Pi Zero 2W is the sweet spot for "stick it outside."

---

## Prerequisites — fresh install (Raspberry Pi OS / Debian / Ubuntu)

### 1. System packages

```bash
sudo apt update
sudo apt install -y \
    dump1090-mutability \
    rtl-sdr \
    librtlsdr-dev \
    libusb-1.0-0 \
    ca-certificates
```

`dump1090-mutability` pulls in `rtl-sdr` and is available in Debian/Ubuntu's `universe` repo. On Raspberry Pi OS Bookworm it is in the default repos.

The installer will ask a few `debconf` questions:
- **Automatically start on boot?** → Yes
- **Interactive mode?** → No (daemon)
- **Bind address** → `0.0.0.0` if you want raw/SBS feed accessible from the LAN, else `127.0.0.1`.
- **Latitude / Longitude** → enter your receiver's coordinates (used by dump1090 to include your location in some message types; optional).

If you need to re-run the questions later: `sudo dpkg-reconfigure dump1090-mutability`.

### 2. Blacklist the DVB kernel driver

Out of the box, Linux may claim the RTL2832U as a DVB-T TV tuner (`dvb_usb_rtl28xxu`), preventing `dump1090` from using it. Blacklist it:

```bash
sudo tee /etc/modprobe.d/blacklist-rtl.conf >/dev/null <<'EOF'
blacklist dvb_usb_rtl28xxu
blacklist rtl2832
blacklist rtl2830
EOF
sudo rmmod dvb_usb_rtl28xxu rtl2832 rtl2830 2>/dev/null || true
```

Unplug and replug the dongle after this.

### 3. Permissions

`dump1090-mutability` runs as user `dump1090` and the apt package installs a udev rule granting that user access. If you skipped the apt install and are running `rtl_test`/`rtl_fm` as your regular user, add yourself to the `plugdev` group:

```bash
sudo usermod -aG plugdev $USER
# then log out and back in
```

### 4. Verify dump1090 is running

```bash
systemctl status dump1090-mutability
ls /run/dump1090-mutability/   # should show aircraft.json, stats.json, etc.
curl -s http://localhost/dump1090/data/aircraft.json | head -c 200
```

If the JSON file exists and updates every ~1s, dump1090 is decoding fine. Skip to building squawkd.

---

## Building squawkd

### Go toolchain

```bash
# Debian / Ubuntu (Go 1.22+)
sudo apt install -y golang-go      # usually fine on Bookworm / 24.04

# Or fetch the latest upstream (recommended):
# https://go.dev/dl/  ->  download linux-amd64 or linux-arm64 tarball
# sudo tar -C /usr/local -xzf go1.22.*.linux-*.tar.gz
# echo 'export PATH=$PATH:/usr/local/go/bin' | sudo tee /etc/profile.d/go.sh

go version   # should report 1.22 or newer
```

### Project layout

```
squawkd/
├── cmd/squawkd/          entry point (main package)
├── internal/             private packages — not importable externally
│   ├── config/           unified config.json loader (tracking + regions + https)
│   ├── dump1090/         polls dump1090's aircraft.json
│   ├── enrich/           adsbdb enrichment + classification + seed lists
│   ├── flightaware/      FlightAware AeroAPI client + monthly budget cap
│   ├── opensky/          OpenSky Network OAuth2 client
│   ├── photos/           aircraft photo proxy + on-disk cache
│   ├── regions/          GeoJSON polygons + ray-cast point-in-polygon
│   ├── server/           HTTP handlers + embedded web assets
│   │   └── web/            HTML/JS/CSS served via go:embed
│   ├── sightings/        auto-classifier worker + in-memory session tracking
│   ├── tiles/            OSM tile proxy + on-disk cache
│   └── tracks/           SQLite session + path-point store (+ prune)
├── systemd/              systemd unit file
├── Makefile              native + cross-compile targets
├── go.mod                module = squawkd
└── README.md
```

### Build on the target

```bash
cd squawkd
go build -o squawkd ./cmd/squawkd
# or just:
make build
```

### Cross-compile from a laptop

No C dependencies, so cross-compile is trivial — no Docker, no QEMU needed.

```bash
make pi64     # -> squawkd-linux-arm64  (Pi 4/5, Pi Zero 2W on 64-bit Pi OS)
make pi32     # -> squawkd-linux-armv7  (Pi 3 / Zero 2W on 32-bit Pi OS)
make pi-v6    # -> squawkd-linux-armv6  (original Pi / Zero v1, rarely needed)
```

Binaries are ~5 MB, fully static (`CGO_ENABLED=0`). Copy with `scp`:

```bash
scp squawkd-linux-arm64 pi@raspberrypi.local:/tmp/
```

---

## Running

Defaults work when `dump1090-mutability` is installed locally:

```bash
./squawkd
# then open http://localhost:8443/   (HTTP if no https.fqdn in config; HTTPS otherwise)
```

### Flags

| Flag | Default | Notes |
|------|---------|-------|
| `-listen` | `:8443` | Main listen address. TLS when `https.fqdn` is set in the config, plain HTTP otherwise. |
| `-acme-listen` | `:8080` | Plain-HTTP listener for Let's Encrypt HTTP-01 challenges + redirect to HTTPS. External :80 must NAT to this port. |
| `-config` | `<cache>/config.json` | Path to the unified config (tracking + regions + https). Auto-created on first run. |
| `-https-fqdn` | _(config)_ | FQDN to request a Let's Encrypt cert for. Overrides `https.fqdn`. |
| `-https-email` | _(config)_ | Contact email for LE account registration. Overrides `https.email`. |
| `-tracked-object-retention` | _(config; default 7 d)_ | Override `tracking.retention`. |
| `-dump1090` | `/run/dump1090-mutability/aircraft.json` | Path to aircraft.json |
| `-poll` | `1s` | Re-read interval |
| `-cache` | `~/.cache/squawkd` | Disk cache directory (also holds `tracks.sqlite` + `autocert/`) |
| `-enrich-ttl` | `168h` (7 days) | TTL for adsbdb lookups |
| `-tile-ttl` | `720h` (30 days) | TTL for OSM tiles |
| `-photo-ttl` | `720h` | TTL for aircraft photos |
| `-lat`, `-lon` | `34.05`, `-118.25` | Initial map center |
| `-user-agent` | `squawkd/1.2 (self-hosted)` | Sent to OSM / adsbdb |
| `-opensky-client-id` | `$OPENSKY_CLIENT_ID` | OpenSky OAuth2 client ID (enables observed-flight fallback) |
| `-opensky-client-secret` | `$OPENSKY_CLIENT_SECRET` | OpenSky OAuth2 client secret |
| `-flightaware-key` | `$FLIGHTAWARE_API_KEY` | FlightAware AeroAPI key (enables authoritative on-click lookups) |
| `-flightaware-budget` | `$FLIGHTAWARE_BUDGET_USD` (default 1.0) | Monthly FlightAware spend cap in USD |

### OpenSky Network integration (optional, recommended)

By default, routes come from `adsbdb.com` — a crowdsourced database of *typical* routes per callsign. Those can be stale (days old) because airlines reuse flight numbers. For actual *observed* flights in the last few hours, the service can fall back to the free [OpenSky Network](https://opensky-network.org/) REST API, which uses OAuth2 client credentials.

1. Register a free account at <https://opensky-network.org/index.php?option=com_registration&view=registration>.
2. Log in and go to **My OpenSky → Account → API Clients** (<https://opensky-network.org/my-opensky/account>) and create an API client. You'll be shown a `clientId` and `clientSecret` *once* — save them.
3. Export them as environment variables. The simplest durable path on Linux is `~/.profile` (sourced on every login shell):

       # ~/.profile
       export OPENSKY_CLIENT_ID='your-client-id'
       export OPENSKY_CLIENT_SECRET='your-client-secret'

   After editing, either log out/in or `source ~/.profile` in your current shell.

4. Start squawkd normally — it picks the values up from the environment:

       ./squawkd

   Or pass them explicitly: `-opensky-client-id ... -opensky-client-secret ...`.

**Never commit these secrets.** `.gitignore` keeps `~/.profile` out of the repo by default, and the systemd unit in this directory uses `EnvironmentFile=/etc/squawkd.env` (create with `chmod 600`) rather than inlining the secret in the unit file. Regenerate a client at any time from the OpenSky account page if leaked.

With OpenSky enabled, popups tag each route as **scheduled** (adsbdb, may be stale) or **observed** (OpenSky, actual takeoff/landing airports seen in the last ~4 h). If adsbdb has no route at all, OpenSky fills in. Airport names (used to resolve ICAO codes like `KSFO` → "San Francisco") come from adsbdb's airport endpoint and are cached to disk.

Rate limits: generous for registered clients (thousands of calls/day). With the built-in cache (7-day TTL for hex-keyed results, airport info cached long-term), that's ample.

### FlightAware AeroAPI integration (optional, highest quality)

FlightAware's AeroAPI is the paid commercial data source (the same OAG-backed data Google/Kayak use). squawkd uses it **only on user click** — when you open an aircraft popup — so API quota is preserved. Nothing is ever fetched in bulk.

With FlightAware enabled, the popup's Route / Status / Times / Gates rows come from live, authoritative data:
- Real origin/destination with city names, including for international and regional flights where adsbdb/OpenSky have nothing.
- Current status (`En Route / On Time`, `Delayed`, `Cancelled`, `Diverted`).
- Actual + scheduled departure/arrival times, delay in minutes.
- Gate and terminal info at both ends.
- Accurate aircraft type (e.g., `E75L`, `B738`).

Setup:

1. Create a FlightAware AeroAPI account at <https://flightaware.com/commercial/aeroapi/>. The personal tier is pay-as-you-go at roughly $0.004 per query for basic flight lookups; hobby usage is typically pennies to a couple of dollars per month.
2. Generate an API key in the AeroAPI dashboard.
3. Add it to `~/.profile` (or `/etc/squawkd.env` for the systemd service):

       export FLIGHTAWARE_API_KEY='your-key-here'

4. Restart squawkd. The popup will show a `(FlightAware)` tag on the Route line and populate live Status / Times / Gates rows.

Cost control:
- Results are cached in memory for 10 minutes per ident, so repeated clicks on the same plane cost nothing.
- Only popup opens trigger a fetch — no automatic enrichment for every tracked aircraft.
- On a typical day with ~50 interesting aircraft clicked, at $0.004/query, expect well under $1/month.

Without FlightAware, squawkd still works fine using only adsbdb + OpenSky. The "Look up" row in the popup always includes direct links to FlightAware, FlightRadar24, and ADSBexchange if you'd rather click through manually instead.

---

## Config file

Everything beyond CLI flags lives in `~/.cache/squawkd/config.json` (auto-created on first run; override with `-config /path/to/file.json`). Edits take effect on the next `squawkd` restart.

```json
{
  "tracking": {
    "entities": ["military", "fire", "police", "federal non-civilian"],
    "sample_interval": "30s",
    "retention": "168h"
  },
  "region_color": "#fc3",
  "https": {
    "fqdn": "",
    "email": ""
  },
  "regions": {
    "type": "FeatureCollection",
    "features": [
      { "type": "Feature",
        "properties": { "name": "My House", "fallback": false, "color": "#ff0000" },
        "geometry": { "type": "Polygon", "coordinates": [[[-117.874,34.139],[-117.874,34.147],[-117.857,34.147],[-117.857,34.139],[-117.874,34.139]]] }
      }
    ]
  },
  "classifications": {
    "rules": [
      { "name": "fire",                 "match_operator": "\\bfire\\b|cal ?fire|forest service|\\busfs\\b|aerial firefight|tanker \\d+" },
      { "name": "federal non-civilian", "match_operator": "\\bcbp\\b|...|\\bdhs\\b|...", "exclude_operator": "dhs operations" },
      { "name": "police",               "match_operator": "\\bpolice\\b|sheriff|...|law enforcement" },
      { "name": "military",             "match_operator": "\\bair ?force\\b|\\barmy\\b|..." },
      { "name": "cargo",                "match_operator": "\\bcargo\\b|fedex|\\bdhl\\b|..." }
    ],
    "hex_overrides": {
      "a1f48f": "police"
    }
  }
}
```

### `tracking`

- **`entities`** — categories for which squawkd opens tracking sessions. Valid values: `military`, `fire`, `police`, `federal non-civilian`, `cargo`, `commercial`, `private`.
- **`sample_interval`** — how often each open session records a position sample (default 30 s). Finer = smoother path but more rows.
- **`retention`** — how long finalized sessions + their path points live before the prune job deletes them (default 7 days). Prune runs at startup and every 24 h.

### `regions`

A [GeoJSON](https://geojson.org/) `FeatureCollection`. Each feature is a `Polygon` (outer ring + optional holes) or `MultiPolygon`; coordinates are `[lon, lat]` in WGS-84. Feature properties:

- **`name`** — freeform; appears verbatim in the session's `regions` array and the panel's Regions column.
- **`fallback`** — when `true`, the region only contributes its name if no specific (non-fallback) region also matched at that point. Useful for a broad catch-all like "San Gabriel Valley" that shouldn't double up with a specific "Home" region nested inside it.
- **`color`** — optional CSS color for this region's polygon; overrides the top-level `region_color` default.

Grab city-boundary polygons from OpenStreetMap (e.g. `https://nominatim.openstreetmap.org/search?q=<city>&polygon_geojson=1&format=json`) or sketch your own on <https://geojson.io/>.

### `region_color`

Default CSS color for every region polygon's stroke + fill. Any value Leaflet accepts works — `"black"`, `"#000000"`, `"rgb(255,128,0)"`. Per-feature `color` properties override.

### `https`

When `fqdn` is non-empty, squawkd serves TLS on `-listen` (default `:8443`) and automatically acquires / renews a Let's Encrypt certificate for that name. See *HTTPS with Let's Encrypt* below.

### `classifications`

Drives the operator-text → category classifier. The full pre-1.2 pattern set was hard-coded inside the binary; from 1.2 it's user-editable JSON, with optional per-region scoping.

The section has two parts:

- **`rules`** — an ordered list. Each rule has a free-form `name` (the resulting category), a `match_operator` regex, an optional `exclude_operator` regex, and an optional `regions` array.
- **`hex_overrides`** — a `{ "<lowercase hex>": "<category>" }` map for one-off airframe IDs that can't be inferred from operator text (e.g. a confirmed police helicopter whose registered owner is anonymous).

#### Matching semantics

For each airframe the classifier walks the rule list in order. The first rule wins where:

1. `match_operator` (case-insensitive) matches the airframe's owner / operator / type blob, **and**
2. `exclude_operator` (if present) does **not** match, **and**
3. `regions` is empty (global rule), **or** the airframe's current position is inside at least one of the named GeoJSON regions defined under `regions` above.

Rule order is significant. The defaults check **fire** before **federal non-civilian** before **police** because USFS firefighting ops contain "Forest Service" (which would otherwise look federal) and CBP descriptions sometimes contain "customs" (which would otherwise look like police).

Categories are free-form strings. You can add `"LASD"` or `"los_angeles_police"` and add it to `tracking.entities` to open sessions for it. Categories outside the built-in set (`commercial`, `cargo`, `military`, `police`, `fire`) get default styling on the map / log panel — see *Front-end styling* below.

#### Per-region rules

A rule with a non-empty `regions` array only fires when the airframe is currently inside one of those named regions (matched against the GeoJSON polygons in the `regions` section). Useful for narrow, localized categories that would over-match if applied globally — e.g. an `"LASD"` rule keyed off `\blasd\b` should only apply to airframes flying over LA County polygons, not to a random charter named "Lasd Aviation" on the other side of the country.

```json
{
  "name": "LASD",
  "match_operator": "los angeles county sheriff|\\blasd\\b",
  "regions": ["los_angeles_county"]
}
```

The set of regions an airframe is "in" is determined at the moment classification runs (typically the first scan tick after the airframe appears with a known position). Once cached, the category is sticky — the LASD ship stays tagged LASD even after it crosses out of the polygon.

The manual FlightAware-lookup popup (`/api/flightaware`) runs **without** positional context, so only global rules (empty `regions`) can fire there. Region-scoped rules apply only in the live auto-classifier scan path. If you need a category to apply on manual click too, leave its `regions` field empty.

#### Migration & defaults

A pre-1.2 config file (no `classifications` section) is auto-upgraded on first load: the default rule set is dropped in and the file rewritten so you can edit it. The defaults reproduce the old hardcoded patterns with one bug fix — *"DHS Operations, LLC"* (a private logistics firm that incorrectly tripped `\bdhs\b`) is excluded from the federal non-civilian rule.

To opt out of all rules, set `"rules": []` explicitly — the migration only fires if the section is entirely absent.

#### Hex overrides

The `hex_overrides` map is consulted *before* rules and *before* the immutable military hex blocks (US DoD, UK MoD, etc.) hard-coded in the binary. Use it to force-classify a specific airframe that the rules can't catch:

```json
"hex_overrides": {
  "a1f48f": "police",
  "ae1234": "fire"
}
```

Hex keys are case-insensitive; values are arbitrary category names.

#### Front-end styling

The map icons + log-panel badges have CSS classes for the built-in categories (`commercial`, `cargo`, `military`, `police`, `fire`). Custom categories like `"LASD"` will fall through to default styling — they still appear in the log panel and open sessions correctly, they just won't have a custom color until you add a `.cat-lasd { … }` rule to `internal/server/web/style.css` and rebuild.

---

## Tracking sessions

Every ~10 seconds the auto-classifier walks the live aircraft list. For every airframe whose classified category is in `tracking.entities` it opens an in-memory session — first-seen timestamp, last-seen timestamp, unioned set of regions the aircraft has flown through, and the most recent `(lat, lon, alt, speed, track)`. At each `sample_interval` boundary it appends a path point to the on-disk SQLite store. When the aircraft has been absent from the feed for **15 minutes** the session closes.

Sessions and their path points live in `~/.cache/squawkd/tracks.sqlite` (modernc.org/sqlite — pure Go, no CGO):

```sql
sessions(id, hex, callsign, tail, category, operator, source,
         start_ts, end_ts, regions, last_lat, last_lon, last_alt, last_spd, last_trk)
path_points(session_id, ts, lat, lon, altitude, speed, track)
```

Query with `sqlite3 ~/.cache/squawkd/tracks.sqlite` or through the HTTP API:

```bash
curl -sk https://<fqdn>/api/sightings | jq .
curl -sk https://<fqdn>/api/sessions/42/path | jq .
```

The web UI's **Tracked Aircraft Activity Log** button opens a docked panel with the same data, sortable by any column, paginated by day, with clickable hex links (→ adsbexchange) and clickable positions (→ map zoom). Each row has a **Show Path** checkbox — tick it to draw the session's path on the map in bright orange, labeled with the aircraft's tail number or callsign. On phones and tablets the panel covers the whole viewport; on a landscape computer display it takes 70 % of the width and leaves the map visible alongside.

---

## HTTPS with Let's Encrypt

Setting `https.fqdn` in the config turns on built-in TLS with automatic certificate acquisition and renewal via the ACME HTTP-01 challenge (Go's `golang.org/x/crypto/acme/autocert`). No cron, no certbot — renewal happens in-process on every TLS handshake when the cached cert is within 30 days of expiring.

```json
"https": {
  "fqdn":  "squawk.example.com",
  "email": "you@example.com"
}
```

**Port-forwarding requirements** on whatever router / firewall fronts the Pi:

1. External **TCP :80 → Pi `-acme-listen`** (default `:8080`). Let's Encrypt always validates HTTP-01 on public port 80, so this forward is mandatory. Using a non-privileged internal port keeps squawkd out of the way of anything else already on :80 (e.g. `dump1090-mutability`'s `lighttpd`).
2. External **TCP :443 → Pi `-listen`** (default `:8443`). This lets users visit `https://<fqdn>/` (no port) — the ACME listener will also `301` any plain-HTTP traffic to that URL.

Cert + account data is cached under `<cache>/autocert/` (mode 0700). Delete that directory to force a fresh issuance from scratch.

Without `https.fqdn` squawkd serves plain HTTP on `-listen` and skips autocert entirely — useful for local testing or behind a separate reverse proxy that's doing TLS termination.

---

## Dynamic DNS (optional)

If the box is on a residential connection and the `https.fqdn` hostname needs to track a changing public IP, any Linux dyndns client works — `ddclient`, `inadyn`, or the Go-based `qdm12/ddns-updater`. `ddclient` speaks Namecheap's protocol natively; once the domain's Dynamic DNS toggle is on in the registrar dashboard, a ~10-line `/etc/ddclient.conf` (protocol, login=domain, password=DynDNS-password, hostname) covers it.

---

## Install as a systemd service

```bash
sudo install -m 755 squawkd /usr/local/bin/
sudo install -d /var/cache/squawkd
sudo chown pi:pi /var/cache/squawkd
sudo install -m 644 systemd/squawkd.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now squawkd
journalctl -u squawkd -f   # watch logs
```

Edit `/etc/systemd/system/squawkd.service` to change the listen port, user, lat/lon. Reload with `sudo systemctl daemon-reload && sudo systemctl restart squawkd`.

---

## Outdoor Pi deployment notes

- 1090 MHz is extremely line-of-sight. A Pi with the antenna in a gable vent, on an eave, or on a short mast routinely sees **200+ nautical miles**.
- Keep the USB run between dongle and Pi short (< 1 m). USB noise over long cables destroys SNR.
- Put the Pi itself in a weatherproof enclosure with passive vents. No direct sun. A Pi 4 pulls ~5 W and stays happy to 70 °C junction temp.
- Ethernet-over-powerline or a directional Wi-Fi bridge is more reliable than fighting stucco/concrete walls with stock Wi-Fi.
- `dump1090-mutability` + `squawkd` together idle around 60 MB RAM. A **Pi Zero 2W** is plenty.
- Want to also feed FlightRadar24 / FlightAware / ADSBexchange in parallel? They all read from dump1090's TCP ports 30003/30005, so they coexist without needing a separate dongle.

---

## HTTP API

`squawkd` exposes a small JSON HTTP API. Useful for building dashboards, scripting alerts, scraping into a database, or just poking with `curl | jq`.

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/` | Embedded web UI (Leaflet map) |
| GET | `/api/config` | Map center lat/lon; FlightAware budget + over-budget flag |
| GET | `/api/aircraft` | Current snapshot of tracked aircraft from `dump1090` |
| GET | `/api/enrich?hex=&cs=` | Aircraft + route + classification from adsbdb (+OpenSky fallback if configured) |
| GET | `/api/flightaware?ident=&hex=` | Live flight status via FlightAware AeroAPI (rate-limited, budget-capped). Returns 402 `flightaware_over_budget` when the monthly cap is hit |
| GET | `/api/sightings?limit=` | Tracking-session log (JSON array). Finalized sessions from SQLite plus any currently-open live sessions (no `end_ts`). |
| GET | `/api/sessions/{id}/path` | Ordered path samples `[{ts,lat,lon,altitude,speed,track}, …]` for the given session. |
| GET | `/api/regions` | The GeoJSON FeatureCollection of configured regions (for rendering + debugging). |
| GET | `/tile/{z}/{x}/{y}.png` | OSM tile proxy, disk-cached 30d |
| GET | `/photo?url=<urlencoded>` | Aircraft photo proxy, disk-cached 30d. Only allow-listed hosts: planespotters.net, jetphotos.com, airport-data.com |

Example uses:

```bash
# What's in the air right now?
curl -sk https://localhost:8443/api/aircraft | jq '.aircraft | length'

# Every tracked session (finalized + currently live)
curl -sk https://localhost:8443/api/sightings | jq '.[]'

# Only sessions currently in progress (no end_ts yet)
curl -sk https://localhost:8443/api/sightings | jq '.[] | select(.end_ts == null)'

# The path of session #42
curl -sk https://localhost:8443/api/sessions/42/path | jq '.[] | [.ts, .lat, .lon]'

# Check monthly FlightAware spend
curl -sk https://localhost:8443/api/config | jq '{cost: .flightaware_cost, budget: .flightaware_budget, blocked: .flightaware_over_budget}'
```

## Architecture

```
[ RTL-SDR ]  -->  [ dump1090-mutability ] --writes--> /run/dump1090-mutability/aircraft.json
                                                      ^
                                                      | poll every 1s
                                                      |
                                               [ squawkd (Go) ]
                                                 ├── embedded web UI (TLS on :8443 when https.fqdn set)
                                                 ├── /api/aircraft               (live dump1090 snapshot)
                                                 ├── /api/enrich                 → adsbdb.com          (disk cache 7d)
                                                 │                                → opensky-network.org (if creds)
                                                 ├── /api/flightaware            → aeroapi.flightaware.com (on-click, budget-capped)
                                                 ├── /api/sightings              (tracks.sqlite: sessions + live in-memory merge)
                                                 ├── /api/sessions/{id}/path     (tracks.sqlite: path samples)
                                                 ├── /api/regions                (config.json: GeoJSON FeatureCollection)
                                                 ├── /tile/{z}/{x}/{y}.png       → tile.openstreetmap.org (disk cache 30d)
                                                 ├── /photo?url=                 → planespotters / jetphotos / airport-data (disk cache 30d)
                                                 └── :8080                       ACME HTTP-01 challenges + http→https redirect
                                                      ↕ autocert
                                                     acme-v02.api.letsencrypt.org
```

---

## Data sources & etiquette

- **OpenStreetMap tiles:** served by `tile.openstreetmap.org`. OSMF [asks for](https://operations.osmfoundation.org/policies/tiles/) a descriptive User-Agent and aggressive caching. Both are set. For heavy public / commercial use, switch to a paid tile provider or host your own.
- **adsbdb.com:** free, crowdsourced aircraft + route database, no API key.
- **Aircraft photos:** thumbnails linked from adsbdb responses (Planespotters, airport-data.com, JetPhotos). Full-size photos open in a new tab on the hosting site.

## Troubleshooting

| Symptom | Fix |
|---------|-----|
| `squawkd` logs "`no such file or directory`" for aircraft.json | `systemctl status dump1090-mutability` — start it if dead. Verify `/run/dump1090-mutability/aircraft.json` exists. |
| `dump1090` won't start, "`usb_open error -3 ... Permission denied`" | DVB driver is claiming the dongle. Apply the blacklist in §2 and replug. |
| Aircraft count > 0 but no positions on map | Many aircraft transmit Mode-S replies without ADS-B position (older transponders). Normal. |
| Tile requests time out | Your Pi's internet is down, or OSM is rate-limiting a sparse User-Agent. Check logs; set `-user-agent` to something that identifies your deployment. |
| Binary won't run on Pi: "`Exec format error`" | Wrong arch. Check with `uname -m`: `aarch64` → use arm64 binary, `armv7l` → use armv7 binary. |
| Icon never changes to helicopter for a known heli | Enrichment hasn't loaded yet (first ~1s after appearance) or adsbdb has no type data for that airframe. Refresh the page. |

## Future ideas

- Ingest BEAST (`:30005`) or SBS (`:30003`) directly, so squawkd can run on a different box from `dump1090`.
- Per-aircraft breadcrumb trails.
- Emergency-squawk webhook alerts (7500 / 7600 / 7700).
- Optional MLAT feed integration.
- TAR1090-style range ring + receiver statistics panel.

## License

MIT. See [LICENSE](LICENSE).
