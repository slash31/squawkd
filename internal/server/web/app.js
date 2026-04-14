(async () => {

const cfg = await fetch('/api/config').then(r => r.json()).catch(() => ({lat: 34, lon: -118}));
const FA_ENABLED = !!cfg.flightaware_enabled;
const faCache = {};       // ident -> { flight, fetched }
const faInflight = {};    // ident -> Promise
let faOverBudget = !!cfg.flightaware_over_budget;
let faCost = cfg.flightaware_cost || 0;
let faBudget = cfg.flightaware_budget || 0;

function updateBudgetBanner() {
  const el = document.getElementById('budget-banner');
  if (faOverBudget && FA_ENABLED) {
    el.textContent = `⚠ FlightAware monthly cap reached ($${faCost.toFixed(2)} of $${faBudget.toFixed(2)}). Falling back to free sources.`;
    el.classList.add('visible');
  } else {
    el.classList.remove('visible');
  }
}
updateBudgetBanner();

// Periodically refresh config so banner reflects server-side state changes
// (e.g., server sees the monthly counter roll over on the 1st of the month).
setInterval(async () => {
  try {
    const c = await fetch('/api/config').then(r => r.json());
    faOverBudget = !!c.flightaware_over_budget;
    faCost = c.flightaware_cost || faCost;
    faBudget = c.flightaware_budget || faBudget;
    updateBudgetBanner();
  } catch(_) {}
}, 60000);
const MAX_ZOOM = 14;
const MIN_ZOOM = 8;
const map = L.map('map', { maxZoom: MAX_ZOOM, minZoom: MIN_ZOOM }).setView([cfg.lat, cfg.lon], 9);
window.__map = map; // expose for console debugging: __map.getMaxZoom()
L.tileLayer('/tile/{z}/{x}/{y}.png', {
  attribution: '© OpenStreetMap contributors',
  maxZoom: MAX_ZOOM,
  minZoom: MIN_ZOOM,
}).addTo(map);
console.log('squawkd: map maxZoom =', map.getMaxZoom(), 'minZoom =', map.getMinZoom());

// Icon scaling. Full size at zoom 12-14; shrink 15% per step below 12.
function iconScale() {
  const z = map.getZoom();
  if (z >= 12) return 1.0;
  const steps = 12 - z; // 1..4 for zooms 11..8
  return Math.pow(0.85, steps);
}

// Rebuild all marker icons when zoom changes so they scale instantly,
// rather than waiting for the next /api/aircraft tick.
map.on('zoomend', () => {
  for (const hex in markers) {
    const m = markers[hex];
    const a = m.__aircraft;
    if (a) m.setIcon(planeIcon(a.track, a.flight, a.hex));
  }
});

const markers = {};
const enrich = {};      // hex -> EnrichResult
const pending = new Set();

const HELI_RE = /helicopter|sikorsky|robinson|eurocopter|airbus helicopters|leonardo helicopters|agustawestland|agusta|md helicopters|enstrom|schweizer|hughes|kaman|mil\b/i;
const HELI_TYPES = new Set([
  'R22','R44','R66','B06','B06T','B407','B412','B429','B430','B505','B47G','B47J',
  'S76','S92','S61','S64','S70','H60','H65','EC20','EC25','EC30','EC35','EC45',
  'EC55','EC75','EC30T','EC35T','AS32','AS50','AS55','AS65','AS3B',
  'A109','A119','A139','A149','A169','A189','MD50','MD52','MD60','MD600','MD900',
  'EN28','EN48','H269','H500','ENST','EXPL','AC50','K126','NH90','TIGR','LYNX','PUMA'
]);

// Category classification: commercial (default) | cargo | military | police | fire
const CARGO_OPS = new Set([
  'FDX','UPS','GTI','GEC','CKS','CLX','NCA','ABX','BOX','PAC','JUC','ALK',
  'DHL','DHK','MPH','GSS','SQC','CLU','KGL','CTM','TPA','BCS','LLR','WOA',
  'ASQ','AMF','ACA cargo','CAV','MAL cargo','ICE','MCS','EVA cargo',
]);
const CATEGORY_COLORS = {
  commercial: { fill: '#2e8bff', label: '#2e8bff', stroke: '#000' },
  cargo:      { fill: '#8b4513', label: '#c98a4a', stroke: '#000' },
  military:   { fill: '#111',    label: '#ddd',    stroke: '#fff' },
  police:     { fill: '#003399', label: '#7aa6ff', stroke: '#fff' },
  fire:       { fill: '#b00000', label: '#ff5a5a', stroke: '#000' },
};

// US DoD-assigned Mode-S range: AE0000 - AFFFFF. Also a few other known
// military blocks worldwide.
function isMilitaryHex(h) {
  if (!h) return false;
  const n = parseInt(h, 16);
  if (isNaN(n)) return false;
  // US DoD
  if (n >= 0xAE0000 && n <= 0xAFFFFF) return true;
  // UK MoD
  if (n >= 0x43C000 && n <= 0x43FFFF) return true;
  // German Luftwaffe / Bundeswehr (approximate block)
  if (n >= 0x3F8000 && n <= 0x3FFFFF) return true;
  return false;
}

function classify(hex) {
  const e = enrich[hex];
  // Persisted FA-derived classification wins over heuristics.
  if (e && e.classification && e.classification.category) return e.classification.category;
  const ac = e && e.aircraft;
  const rt = e && e.route;
  const blob = `${(ac && ac.registered_owner) || ''} ${(ac && ac.type) || ''} ${(rt && rt.airline && rt.airline.name) || ''}`.toLowerCase();

  if (/\bfire\b|cal ?fire|forest service|\busfs\b|aerial firefighting|tanker \d+/i.test(blob)) return 'fire';
  if (/\bpolice\b|sheriff|highway patrol|\blapd\b|\blasd\b|\bchp\b|customs|border patrol|law enforcement|cbp\b/i.test(blob)) return 'police';
  if (isMilitaryHex(hex)) return 'military';
  if (/\bair ?force\b|\barmy\b|\bnavy\b|marine corps|coast guard|national guard|\busaf\b|\busmc\b|\busn\b|military|\bnato\b|royal air force|\braf\b|bundeswehr|luftwaffe|jasdf|jgsdf|defense forces|ministry of defense|dept\.? of defense/i.test(blob)) return 'military';

  const opCode = (rt && rt.airline && rt.airline.icao) || (ac && ac.registered_owner_operator_flag_code) || '';
  if (opCode && CARGO_OPS.has(opCode)) return 'cargo';
  if (/\bcargo\b|\bfreight\b|express\b|logistics|air transport international|kalitta|atlas air|cargolux|fedex|ups airlines|dhl\b/i.test(blob)) return 'cargo';

  return 'commercial';
}

// Small SoCal-centric airport list for nearest-airport lookup. Extend as needed.
const AIRPORTS = [
  { icao: 'KLAX', name: 'Los Angeles',       lat: 33.9425, lon: -118.4080 },
  { icao: 'KBUR', name: 'Burbank',           lat: 34.2006, lon: -118.3584 },
  { icao: 'KVNY', name: 'Van Nuys',          lat: 34.2098, lon: -118.4892 },
  { icao: 'KSNA', name: 'John Wayne',        lat: 33.6757, lon: -117.8683 },
  { icao: 'KLGB', name: 'Long Beach',        lat: 33.8177, lon: -118.1516 },
  { icao: 'KONT', name: 'Ontario',           lat: 34.0559, lon: -117.6010 },
  { icao: 'KSBD', name: 'San Bernardino',    lat: 34.0954, lon: -117.2348 },
  { icao: 'KRIV', name: 'March ARB/Riverside', lat: 33.8807, lon: -117.2592 },
  { icao: 'KPSP', name: 'Palm Springs',      lat: 33.8297, lon: -116.5067 },
  { icao: 'KSAN', name: 'San Diego',         lat: 32.7338, lon: -117.1933 },
  { icao: 'KBFL', name: 'Bakersfield',       lat: 35.4336, lon: -119.0568 },
  { icao: 'KSBA', name: 'Santa Barbara',     lat: 34.4262, lon: -119.8404 },
  { icao: 'KFAT', name: 'Fresno',            lat: 36.7762, lon: -119.7181 },
  { icao: 'KLAS', name: 'Las Vegas',         lat: 36.0840, lon: -115.1537 },
  { icao: 'KPHX', name: 'Phoenix',           lat: 33.4342, lon: -112.0115 },
  { icao: 'KSFO', name: 'San Francisco',     lat: 37.6189, lon: -122.3750 },
  { icao: 'KOAK', name: 'Oakland',           lat: 37.7213, lon: -122.2207 },
];

function greatCircleNM(lat1, lon1, lat2, lon2) {
  const toRad = x => x * Math.PI / 180;
  const R = 3440.065; // nautical miles
  const dLat = toRad(lat2 - lat1);
  const dLon = toRad(lon2 - lon1);
  const a = Math.sin(dLat/2)**2 +
            Math.cos(toRad(lat1)) * Math.cos(toRad(lat2)) * Math.sin(dLon/2)**2;
  return R * 2 * Math.atan2(Math.sqrt(a), Math.sqrt(1-a));
}

function nearestAirport(lat, lon) {
  if (lat == null || lon == null) return null;
  let best = null, bestD = Infinity;
  for (const a of AIRPORTS) {
    const d = greatCircleNM(lat, lon, a.lat, a.lon);
    if (d < bestD) { bestD = d; best = a; }
  }
  return best ? { ...best, distanceNM: bestD } : null;
}

function atcStage(altitude, distNM) {
  const alt = altitude || 0;
  if (alt < 3000 && distNM < 8)      return 'Tower/Ground';
  if (alt < 18000)                    return 'Approach/Departure';
  return 'Center';
}

function liveatcLink(a) {
  const near = nearestAirport(a.lat, a.lon);
  if (!near) return null;
  const stage = atcStage(a.altitude, near.distanceNM);
  const url = `https://www.liveatc.net/search/?icao=${near.icao}`;
  const label = `${near.icao} ${stage} (${near.name}, ${Math.round(near.distanceNM)} nm)`;
  return { url, label };
}

const SQUAWK = {
  '0000': 'non-discrete / unassigned',
  '1200': 'VFR (US)',
  '1201': 'VFR, LA area',
  '1202': 'VFR glider',
  '1234': 'VFR pattern',
  '1255': 'firefighting',
  '1276': 'ADIZ penetration',
  '1277': 'SAR operation',
  '2000': 'oceanic / uncontrolled entry',
  '4000': 'military / special ops',
  '7500': '⚠ HIJACK',
  '7600': '⚠ radio failure',
  '7700': '⚠ EMERGENCY',
  '7777': 'military intercept',
};

function isHeli(hex) {
  const e = enrich[hex];
  if (!e || !e.aircraft) return false;
  const ac = e.aircraft;
  if (ac.icao_type && HELI_TYPES.has(ac.icao_type)) return true;
  return HELI_RE.test(`${ac.manufacturer||''} ${ac.type||''}`);
}

async function lookup(hex, callsign) {
  if (!hex) return;
  if (enrich[hex] || pending.has(hex)) return;
  pending.add(hex);
  try {
    const qs = new URLSearchParams({ hex });
    if (callsign && callsign.trim()) qs.set('cs', callsign.trim());
    const r = await fetch('/api/enrich?' + qs.toString());
    if (r.ok) enrich[hex] = await r.json();
  } catch(_) {}
  pending.delete(hex);
}

function planeIcon(heading, callsign, hex) {
  const h = heading || 0;
  const heli = isHeli(hex);
  const cat = classify(hex);
  const c = CATEGORY_COLORS[cat] || CATEGORY_COLORS.commercial;
  const scale = iconScale();
  const sz = Math.round((heli ? 36 : 33) * scale);
  const anchor = Math.round(sz / 2);
  const fontSz = Math.max(9, Math.round(15 * scale));
  const labelOffX = Math.round(14 * scale);
  const labelOffY = Math.round(-12 * scale);
  const svg = heli
    ? `<svg width="${sz}" height="${sz}" viewBox="-12 -12 24 24" style="transform: rotate(${h}deg)">
         <line x1="-11" y1="-8" x2="11" y2="-8" stroke="${c.fill}" stroke-width="1.4"/>
         <line x1="-11" y1="-8" x2="11" y2="-8" stroke="${c.fill}" stroke-width="1.4" transform="rotate(35)"/>
         <path d="M-2,-3 L2,-3 L3,3 L2,7 L4,7 L4,8 L-4,8 L-4,7 L-2,7 L-3,3 Z"
               fill="${c.fill}" stroke="${c.stroke}" stroke-width="0.4"/>
         <circle cx="0" cy="0" r="1.2" fill="${c.stroke}"/>
       </svg>`
    : `<svg width="${sz}" height="${sz}" viewBox="-12 -12 24 24" style="transform: rotate(${h}deg)">
         <path d="M0,-10 L2,-2 L10,2 L10,4 L2,2 L1,8 L4,10 L4,11 L0,10 L-4,11 L-4,10 L-1,8 L-2,2 L-10,4 L-10,2 L-2,-2 Z"
               fill="${c.fill}" stroke="${c.stroke}" stroke-width="0.6"/>
       </svg>`;
  const cs = (callsign||'').trim();
  const labelStyle = `font-size:${fontSz}px;transform:translate(${labelOffX}px,${labelOffY}px)`;
  const label = `<span style="color:${c.label}">${cs || '—'}</span><br><span style="color:#8cf">${hex}</span>`;
  return L.divIcon({
    className: 'plane',
    html: svg + `<div style="${labelStyle}">${label}</div>`,
    iconSize: [sz, sz], iconAnchor: [anchor, anchor],
  });
}

function squawkLabel(s) {
  if (!s) return '—';
  const label = SQUAWK[s] || 'ATC-assigned';
  const warn = /HIJACK|EMERGENCY|radio failure/i.test(label);
  return `${s} <span class="${warn?'warn':''}" style="color:${warn?'':'#888'}">(${label})</span>`;
}

function row(k, v) { return `<tr><td class="k">${k}</td><td>${v}</td></tr>`; }

async function faLookup(ident, hex) {
  if (!FA_ENABLED || faOverBudget || !ident) return null;
  const key = ident.trim().toUpperCase();
  if (!key) return null;
  const c = faCache[key];
  if (c && (Date.now() - c.fetched) < 10 * 60 * 1000) return c.flight;
  if (faInflight[key]) return faInflight[key];
  faInflight[key] = (async () => {
    try {
      const qs = new URLSearchParams({ ident: key });
      if (hex) qs.set('hex', hex);
      const r = await fetch('/api/flightaware?' + qs.toString());
      if (r.status === 402) {
        // Over budget — flip the flag and show the banner right now.
        const j = await r.json().catch(() => ({}));
        faOverBudget = true;
        if (j.monthly_cost != null) faCost = j.monthly_cost;
        if (j.budget != null) faBudget = j.budget;
        updateBudgetBanner();
        return null;
      }
      if (!r.ok) return null;
      const j = await r.json();
      if (j.over_budget) {
        faOverBudget = true;
        faCost = j.monthly_cost || faCost;
        faBudget = j.budget || faBudget;
        updateBudgetBanner();
      } else if (j.monthly_cost != null) {
        faCost = j.monthly_cost;
        faBudget = j.budget || faBudget;
      }
      // If the server decided this airframe is special (police / military /
      // fire / cargo), stash the override into the enrichment cache so the
      // icon flips color on the next tick.
      if (j.classification && hex) {
        enrich[hex] = enrich[hex] || {};
        enrich[hex].classification = j.classification;
      }
      faCache[key] = { flight: j.flight || null, fetched: Date.now() };
      return j.flight || null;
    } catch (_) { return null; }
    finally { delete faInflight[key]; }
  })();
  return faInflight[key];
}

function fmtTime(iso) {
  if (!iso) return null;
  const d = new Date(iso);
  if (isNaN(d)) return null;
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
}

function faStatusRow(fl) {
  if (!fl) return '';
  const bits = [];
  if (fl.status) bits.push(fl.status);
  if (fl.progress_percent != null && fl.progress_percent > 0 && fl.progress_percent < 100) {
    bits.push(fl.progress_percent + '% complete');
  }
  if (fl.cancelled) bits.push('<span class="warn">CANCELLED</span>');
  if (fl.diverted) bits.push('<span class="warn">DIVERTED</span>');
  return bits.length ? row('Status', bits.join(' · ')) : '';
}

function faTimesRow(fl) {
  if (!fl) return '';
  const out = [];
  const dep = fl.actual_off || fl.estimated_out || fl.scheduled_out;
  const arr = fl.estimated_in || fl.scheduled_in;
  const depLabel = fl.actual_off ? 'departed' : (fl.estimated_out ? 'est. dep' : 'sched. dep');
  const arrLabel = fl.estimated_in ? 'est. arr' : 'sched. arr';
  if (dep) out.push(`${depLabel} ${fmtTime(dep)}`);
  if (arr) out.push(`${arrLabel} ${fmtTime(arr)}`);
  if (fl.departure_delay && fl.departure_delay > 60) out.push(`<span style="color:#fa0">+${Math.round(fl.departure_delay/60)}m delay</span>`);
  return out.length ? row('Times', out.join(' · ')) : '';
}

function faGatesRow(fl) {
  if (!fl) return '';
  const out = [];
  if (fl.gate_origin || fl.terminal_origin) {
    out.push(`${fl.origin ? fl.origin.code_iata : 'DEP'} ${fl.terminal_origin ? 'T'+fl.terminal_origin+' ' : ''}${fl.gate_origin ? 'G'+fl.gate_origin : ''}`.trim());
  }
  if (fl.gate_destination || fl.terminal_destination) {
    out.push(`${fl.destination ? fl.destination.code_iata : 'ARR'} ${fl.terminal_destination ? 'T'+fl.terminal_destination+' ' : ''}${fl.gate_destination ? 'G'+fl.gate_destination : ''}`.trim());
  }
  return out.length ? row('Gates', out.join(' → ')) : '';
}

function popupHtml(a, fa) {
  const e = enrich[a.hex] || {};
  const ac = e.aircraft, rt = e.route;
  const cs = (a.flight||'').trim();
  const tail = (fa && fa.registration) || (ac ? (ac.registration||'—') : '—');
  const owner = rt && rt.airline ? rt.airline.name
              : (ac ? (ac.registered_owner||'—') : '—');
  const country = ac ? (ac.registered_owner_country_name||'—')
                : (rt && rt.airline ? rt.airline.country : '—');
  const make = fa && fa.aircraft_type
    ? `${(ac && ac.manufacturer) || ''} ${fa.aircraft_type}`.trim()
    : (ac ? `${ac.manufacturer||''} ${ac.type||''}`.trim() : '—');
  let route = '—';
  if (fa && (fa.origin || fa.destination)) {
    const o = fa.origin ? `${fa.origin.code_iata||fa.origin.code} ${fa.origin.city||''}`.trim() : '?';
    const d = fa.destination ? `${fa.destination.code_iata||fa.destination.code} ${fa.destination.city||''}`.trim() : '?';
    route = `${o} → ${d}<span style="color:#0c9"> (FlightAware)</span>`;
  } else if (rt && (rt.origin || rt.destination)) {
    const o = rt.origin ? `${rt.origin.iata_code} ${rt.origin.municipality||''}`.trim() : '?';
    const d = rt.destination ? `${rt.destination.iata_code} ${rt.destination.municipality||''}`.trim() : '?';
    let tag = '';
    if (rt.source === 'adsbdb') tag = '<span style="color:#888"> (scheduled)</span>';
    else if (rt.source === 'opensky') {
      const when = rt.observed_at ? new Date(rt.observed_at).toLocaleTimeString() : '';
      tag = `<span style="color:#888"> (observed${when ? ' ' + when : ''})</span>`;
    } else if (rt.source === 'adsbdb+opensky') tag = '<span style="color:#888"> (observed)</span>';
    route = `${o} → ${d}${tag}`;
  } else if (FA_ENABLED && cs) {
    route = '<span style="color:#888">loading live data…</span>';
  }
  const vs = a.vert_rate||0;
  const vsStr = vs === 0 ? 'level' : (vs > 0 ? `↑ ${vs} fpm` : `↓ ${Math.abs(vs)} fpm`);

  const photo = ac && ac.url_photo_thumbnail
    ? `<a href="${ac.url_photo||ac.url_photo_thumbnail}" target="_blank" rel="noopener">
         <img src="/photo?url=${encodeURIComponent(ac.url_photo_thumbnail)}"></a>`
    : '';
  const lookupLinks = [];
  const atc = liveatcLink(a);
  if (atc) {
    lookupLinks.push(`<a href="${atc.url}" target="_blank" rel="noopener" title="Listen on LiveATC">🎧 ${atc.label}</a>`);
  }
  if (cs) {
    lookupLinks.push(`<a href="https://www.flightaware.com/live/flight/${cs}" target="_blank" rel="noopener">FlightAware</a>`);
    lookupLinks.push(`<a href="https://www.flightradar24.com/${cs}" target="_blank" rel="noopener">FR24</a>`);
    lookupLinks.push(`<a href="https://globe.adsbexchange.com/?callsign=${cs}" target="_blank" rel="noopener">ADSBx</a>`);
  }
  if (tail && tail !== '—') {
    lookupLinks.push(`<a href="https://www.jetphotos.com/photo/keyword/${tail}" target="_blank" rel="noopener">JetPhotos</a>`);
    lookupLinks.push(`<a href="https://www.planespotters.net/search?q=${tail}" target="_blank" rel="noopener">Planespotters</a>`);
    if (/^N/i.test(tail)) {
      lookupLinks.push(`<a href="https://registry.faa.gov/AircraftInquiry/Search/NNumberResult?nNumberTxt=${tail}" target="_blank" rel="noopener">FAA</a>`);
    }
  }
  const links = lookupLinks.length
    ? `<div class="links">${lookupLinks.join('<br>')}</div>`
    : '';

  return photo + `<table>
    ${row('Tail #', tail)}
    ${row('Airline/Owner', owner||'—')}
    ${row('Callsign', cs || '—')}
    ${row('Country', country || '—')}
    ${row('Aircraft', make || '—')}
    ${row('Route', route)}
    ${faStatusRow(fa)}
    ${faTimesRow(fa)}
    ${faGatesRow(fa)}
    <tr><td colspan="2"><hr></td></tr>
    ${row('Altitude', (a.altitude ?? '?') + ' ft')}
    ${row('Speed', (a.speed ?? '?') + ' kt')}
    ${row('Heading', (a.track ?? '?') + '°')}
    ${row('VS', vsStr)}
    ${row('Squawk', squawkLabel(a.squawk))}
    ${row('ICAO hex', a.hex)}
  </table>` + links;
}

// ─── Non-Civilian Sightings panel ───────────────────────────────────────────

const SIGHT_COLS = [
  { key: 'ts',       label: 'Time',     sort: (a,b)=>a.ts.localeCompare(b.ts),
    render: r => new Date(r.ts).toLocaleTimeString([], { hour:'2-digit', minute:'2-digit', second:'2-digit' }) },
  { key: 'category', label: 'Category', sort: (a,b)=>(a.category||'').localeCompare(b.category||''),
    render: r => `<span class="cat-${r.category||'commercial'}">${r.category||''}</span>` },
  { key: 'event',    label: 'Event',    sort: (a,b)=>(a.event||'').localeCompare(b.event||''),
    render: r => r.event || 'initial id' },
  { key: 'regions',  label: 'Regions',  sort: (a,b)=>((a.regions||[])[0]||'').localeCompare((b.regions||[])[0]||''),
    render: r => (r.regions && r.regions.length)
      ? r.regions.map(n => `<span class="region-tag">${n}</span>`).join(' ')
      : '' },
  { key: 'callsign', label: 'Callsign', sort: (a,b)=>(a.callsign||'').localeCompare(b.callsign||''),
    render: r => r.callsign||'—' },
  { key: 'tail',     label: 'Tail #',   sort: (a,b)=>(a.tail||'').localeCompare(b.tail||''),
    render: r => r.tail||'—' },
  { key: 'hex',      label: 'Hex',      sort: (a,b)=>(a.hex||'').localeCompare(b.hex||''),
    render: r => r.hex
      ? `<a href="https://globe.adsbexchange.com/?icao=${r.hex}" target="_blank" rel="noopener">${r.hex}</a>`
      : '' },
  { key: 'operator', label: 'Operator', sort: (a,b)=>(a.operator||'').localeCompare(b.operator||''),
    render: r => r.operator||'—' },
  { key: 'altitude', label: 'Alt (ft)', sort: (a,b)=>(a.altitude||0)-(b.altitude||0),
    render: r => r.altitude!=null ? r.altitude.toLocaleString() : '—' },
  { key: 'speed',    label: 'Spd (kt)', sort: (a,b)=>(a.speed||0)-(b.speed||0),
    render: r => r.speed!=null ? r.speed : '—' },
  { key: 'pos',      label: 'Position', sort: (a,b)=>(a.lat||0)-(b.lat||0),
    render: r => (r.lat!=null && r.lon!=null)
      ? `<a href="#" data-lat="${r.lat}" data-lon="${r.lon}" class="goto">${r.lat.toFixed(3)}, ${r.lon.toFixed(3)}</a>`
      : '—' },
];

let sightingsData = [];
let sightingsSort = { key: 'ts', dir: -1 }; // newest first by default
let activeDay = null;                       // YYYY-MM-DD or null for "all"

async function loadSightings() {
  const body = document.getElementById('sightings-body');
  body.textContent = 'loading…';
  try {
    const r = await fetch('/api/sightings?limit=1000');
    if (!r.ok) throw new Error('HTTP ' + r.status);
    sightingsData = await r.json();
  } catch (e) {
    body.textContent = 'fetch error: ' + e.message;
    return;
  }
  renderSightings();
}

function renderSightings() {
  const body = document.getElementById('sightings-body');
  const count = document.getElementById('sightings-count');
  if (!sightingsData.length) {
    body.innerHTML = '<div style="padding:20px;color:#888">No sightings yet. Non-civilian aircraft will appear here as they are identified.</div>';
    count.textContent = '0 sightings';
    return;
  }

  // Bucket by local calendar day.
  const byDay = {};
  for (const r of sightingsData) {
    const d = new Date(r.ts);
    const key = `${d.getFullYear()}-${String(d.getMonth()+1).padStart(2,'0')}-${String(d.getDate()).padStart(2,'0')}`;
    (byDay[key] = byDay[key] || []).push(r);
  }
  const days = Object.keys(byDay).sort();        // ascending
  if (!activeDay || !byDay[activeDay]) activeDay = days[days.length - 1];

  const dayRows = byDay[activeDay] || [];
  const col = SIGHT_COLS.find(c => c.key === sightingsSort.key) || SIGHT_COLS[0];
  const sorted = [...dayRows].sort(col.sort);
  if (sightingsSort.dir < 0) sorted.reverse();

  const head = SIGHT_COLS.map(c => {
    const active = c.key === sightingsSort.key;
    const arrow = active ? (sightingsSort.dir > 0 ? '▲' : '▼') : '';
    return `<th data-col="${c.key}">${c.label}<span class="sort-arrow">${arrow}</span></th>`;
  }).join('');
  const rows = sorted.map(r => {
    return '<tr>' + SIGHT_COLS.map(c => `<td>${c.render(r)}</td>`).join('') + '</tr>';
  }).join('');

  // Day-pagination footer
  const pager = days.map(d => {
    const isActive = d === activeDay;
    const label = new Date(d + 'T00:00:00').toLocaleDateString([], { month: 'short', day: 'numeric' });
    return `<button class="day-btn${isActive?' active':''}" data-day="${d}" title="${byDay[d].length} entries">${label} <span class="day-count">${byDay[d].length}</span></button>`;
  }).join('');

  body.innerHTML = `
    <div class="sight-table-wrap"><table><thead><tr>${head}</tr></thead><tbody>${rows}</tbody></table></div>
    <div class="sight-pager">${pager}</div>
  `;
  count.textContent = `${sorted.length} on ${activeDay} · ${sightingsData.length} total`;

  // Column sort.
  body.querySelectorAll('th[data-col]').forEach(th => {
    th.addEventListener('click', () => {
      const key = th.dataset.col;
      if (sightingsSort.key === key) sightingsSort.dir *= -1;
      else sightingsSort = { key, dir: 1 };
      renderSightings();
    });
  });
  // Day buttons.
  body.querySelectorAll('.day-btn').forEach(b => {
    b.addEventListener('click', () => {
      activeDay = b.dataset.day;
      renderSightings();
    });
  });
  // Position link.
  body.querySelectorAll('a.goto').forEach(a => {
    a.addEventListener('click', e => {
      e.preventDefault();
      const lat = parseFloat(a.dataset.lat), lon = parseFloat(a.dataset.lon);
      if (isFinite(lat) && isFinite(lon)) {
        map.setView([lat, lon], Math.max(map.getZoom(), 12));
        closeSightings();
      }
    });
  });
}

function openSightings() {
  document.getElementById('sightings-panel').classList.remove('hidden');
  document.body.classList.add('panel-open');
  // Let the CSS transition start, then tell Leaflet to recalc.
  setTimeout(() => map.invalidateSize(), 200);
  loadSightings();
}
function closeSightings() {
  document.getElementById('sightings-panel').classList.add('hidden');
  document.body.classList.remove('panel-open');
  setTimeout(() => map.invalidateSize(), 200);
}

document.getElementById('sightings-btn').addEventListener('click', openSightings);
document.getElementById('sightings-close').addEventListener('click', closeSightings);
document.addEventListener('keydown', e => { if (e.key === 'Escape') closeSightings(); });

// ────────────────────────────────────────────────────────────────────────────

async function onPopupOpen(ev) {
  const marker = ev.target;
  const a = marker.__aircraft;
  if (!a) return;
  const ident = (a.flight||'').trim().toUpperCase();
  if (!ident || !FA_ENABLED) return;
  const fl = await faLookup(ident, a.hex);
  // Only replace if this popup is still the open one.
  if (marker.getPopup() && marker.getPopup().isOpen()) {
    marker.setPopupContent(popupHtml(marker.__aircraft || a, fl));
  }
  // If classification changed (e.g. newly discovered police asset),
  // refresh the icon so the color updates immediately.
  const latest = marker.__aircraft || a;
  marker.setIcon(planeIcon(latest.track, latest.flight, latest.hex));
}

async function update() {
  try {
    const d = await fetch('/api/aircraft').then(r => r.json());
    const list = d.aircraft || [];
    let withPos = 0;
    const seen = new Set();
    for (const a of list) {
      if (a.lat != null && a.lon != null) {
        withPos++;
        seen.add(a.hex);
        lookup(a.hex, a.flight);
        const icon = planeIcon(a.track, a.flight, a.hex);
        let m = markers[a.hex];
        if (m) {
          m.setLatLng([a.lat, a.lon]).setIcon(icon);
        } else {
          m = L.marker([a.lat, a.lon], { icon }).addTo(map);
          m.bindPopup('');
          m.on('popupopen', onPopupOpen);
          markers[a.hex] = m;
        }
        m.__aircraft = a;
        const faIdent = (a.flight||'').trim().toUpperCase();
        const faData = faIdent ? (faCache[faIdent] && faCache[faIdent].flight) : null;
        m.setPopupContent(popupHtml(a, faData));
      }
    }
    for (const hex in markers) {
      if (!seen.has(hex)) { map.removeLayer(markers[hex]); delete markers[hex]; }
    }
    document.getElementById('info').textContent =
      `${list.length} aircraft · ${withPos} positioned · ${new Date().toLocaleTimeString()}`;
  } catch(e) {
    document.getElementById('info').textContent = 'fetch error: ' + e.message;
  }
}

update();
setInterval(update, 2000);

})();
