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

// Draw configured regions as translucent yellow polygons so you can see
// which neighborhoods get unioned into a session's Regions column. The
// config ships a GeoJSON FeatureCollection and Leaflet renders it natively
// — polygon holes (unincorporated enclaves etc.) are respected.
fetch('/api/regions').then(r => r.json()).then(fc => {
  if (!fc || !Array.isArray(fc.features)) return;
  const regionColor = cfg.region_color || '#fc3';
  L.geoJSON(fc, {
    style: (feature) => {
      const c = (feature.properties && feature.properties.color) || regionColor;
      return { color: c, weight: 2, fillColor: c, fillOpacity: 0.06, interactive: false };
    },
    onEachFeature: (feature, layer) => {
      const name = feature.properties && feature.properties.name;
      if (!name) return;
      const b = layer.getBounds();
      L.marker([b.getNorth(), b.getCenter().lng], {
        icon: L.divIcon({
          className: 'region-label',
          html: `<div>${name}</div>`,
          iconSize: [1, 1],
        }),
        interactive: false,
      }).addTo(map);
    },
  }).addTo(map);
}).catch(() => {});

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

// Aircraft size categories drive icon shape. Resolved from adsbdb's icao_type.
const HEAVY_TYPES = new Set([
  'B741','B742','B743','B744','B748','B752','B753','B762','B763','B764',
  'B772','B773','B77F','B77L','B77W','B788','B789','B78X',
  'A306','A30B','A310','A332','A333','A337','A338','A339','A33F',
  'A342','A343','A345','A346','A359','A35K','A388',
  'C5','C5M','C17','C141','KC10','KDC','KC30','KC46','KC35','C30J',
  'IL76','IL96','AN24','AN26','AN12','AN70','AN12','AN22','AN24','AN26','AN70','AN72','AN12',
  'MD11','DC10','L101',
]);
const JET_TYPES = new Set([
  'B736','B737','B738','B739','B73G','B73H','B73J','B73Q','B73N','B73M','B73C','B731','B732','B733','B734','B735',
  'A318','A319','A320','A321','A20N','A21N','A19N','A318','A19N',
  'A220','BCS1','BCS3','BCS','CS10','CS30',
  'E135','E140','E145','E170','E75L','E75S','E175','E190','E195','E290','E295','E45X','E135','E145',
  'CRJ1','CRJ2','CRJ7','CRJ9','CRJX','CL30','CL35','CL60','CL65','CL85',
  'GL5T','GL7T','GLEX','G150','G280','G450','G500','G550','G650','GLF5','GLF6',
  'C25A','C25B','C25C','C25M','C500','C501','C525','C526','C550','C551','C552','C560','C56X','C650','C68A','C680','C700','C750',
  'LJ24','LJ25','LJ31','LJ35','LJ40','LJ45','LJ55','LJ60','LJ70','LJ75','LJ85',
  'HA4T','HDJT','HFB3','HJT','MD80','MD82','MD83','MD87','MD88','MD90','MD11','DC9','DC8',
  'F900','FA50','FA10','FA20','FA7X','F2TH','F8X','FA8X','F100','F70','F70','PRM1','PC24',
  'B190','B350','C30','BE40','BE9X','BE9L','BE9T','BE10','BE20','BE30',
]);
const LIGHT_TYPES = new Set([
  // Cessna pistons and small singles
  'C140','C150','C152','C162','C170','C172','C175','C177','C180','C182','C185','C188','C195','C205','C206','C207','C210','C310','C337',
  // Pipers
  'P28A','P28B','P28R','P28S','P28T','PA22','PA24','PA25','PA28','PA32','PA34','PA38','PA44','PA46','PA60','PA31','PA31T',
  // Beech pistons
  'BE17','BE18','BE19','BE23','BE24','BE33','BE35','BE36','BE55','BE56','BE58','BE60','BE76','BE77','BE95','BE99','BE9L',
  // Cirrus, Diamond, Mooney, Grumman
  'SR20','SR22','SR2T','DA20','DA40','DA42','DA50','DA62','DV20','M20','M20J','M20K','M20P','M20T','M20R','M20V',
  'AA1','AA5','GA7','GA8',
  // Light turboprops & seaplanes
  'TBM7','TBM8','TBM9','PC12','M600','EPIC','LEG','DHC2','DHC3','DHC6','PC6','C208','C208B','C406','AT3','AT4',
  // Other GA
  'RV4','RV6','RV7','RV8','RV9','RV10','RV12','RV14','EXP','EXP2','EXP3',
]);
const GLIDER_TYPES = new Set([
  'GLID','ASK','ASW','AS21','AS22','AS25','AS28','AS33','DUOD','LS4','LS6','LS7','LS8','LS10',
  'JS1','JS3','PIK','VENT','ARCU','DGFX','DG10','DG30','DG40','DG50','DG80','DG10','DG13','DG40','DG80',
  'GROB','HORN','HS09','PLT3','PLT4','PLT5','SZD','SZ48','SZ51','SZ55','SZ56',
]);

function aircraftCategory(hex) {
  const e = enrich[hex];
  const ac = e && e.aircraft;
  if (!ac) return 'jet';                                   // sane default
  const t = (ac.icao_type || '').toUpperCase().trim();
  if (isHeli(hex))           return 'heli';
  if (HEAVY_TYPES.has(t))    return 'heavy';
  if (LIGHT_TYPES.has(t))    return 'light';
  if (GLIDER_TYPES.has(t))   return 'glider';
  if (JET_TYPES.has(t))      return 'jet';
  // Heuristic fallbacks by prefix.
  if (/^B7[4-9]/.test(t) || /^A3[34589]/.test(t) || /^A38/.test(t)) return 'heavy';
  if (/^B73/.test(t) || /^A22/.test(t) || /^A31/.test(t) || /^A32/.test(t) || /^E1[0-9][0-9]/.test(t) || /^CRJ/.test(t)) return 'jet';
  if (/^C1[0-9][0-9]/.test(t) || /^P28/.test(t) || /^PA/.test(t) || /^BE[1-9]/.test(t) || /^DA/.test(t) || /^SR2/.test(t) || /^M20/.test(t)) return 'light';
  return 'jet';
}

// Per-category SVG bodies (single black "fill" placeholder applied via {fill}).
// Each path is drawn pointing north; planeIcon rotates the whole SVG.
const ICON_SVG = {
  light: ({fill,stroke}) => `
    <path d="M0,-7 L1.2,-2 L8,1 L8,2 L1.2,2 L0.8,5 L2.5,7 L2.5,7.5 L0,7 L-2.5,7.5 L-2.5,7 L-0.8,5 L-1.2,2 L-8,2 L-8,1 L-1.2,-2 Z"
          fill="${fill}" stroke="${stroke}" stroke-width="0.5"/>`,
  jet: ({fill,stroke}) => `
    <path d="M0,-10 L2,-2 L10,2 L10,4 L2,2 L1,8 L4,10 L4,11 L0,10 L-4,11 L-4,10 L-1,8 L-2,2 L-10,4 L-10,2 L-2,-2 Z"
          fill="${fill}" stroke="${stroke}" stroke-width="0.6"/>`,
  heavy: ({fill,stroke}) => `
    <path d="M0,-11 L2.5,-3 L11.5,3 L11.5,5 L2.7,3 L1,9 L4.5,11 L4.5,12 L0,11 L-4.5,12 L-4.5,11 L-1,9 L-2.7,3 L-11.5,5 L-11.5,3 L-2.5,-3 Z"
          fill="${fill}" stroke="${stroke}" stroke-width="0.7"/>
    <circle cx="-5.5" cy="2.4" r="1" fill="${stroke}"/>
    <circle cx="5.5"  cy="2.4" r="1" fill="${stroke}"/>`,
  glider: ({fill,stroke}) => `
    <path d="M0,-6 L1,-1 L11,1 L11,1.6 L1,1.6 L0.6,5 L2,7 L2,7.5 L0,7 L-2,7.5 L-2,7 L-0.6,5 L-1,1.6 L-11,1.6 L-11,1 L-1,-1 Z"
          fill="${fill}" stroke="${stroke}" stroke-width="0.4"/>`,
  heli: ({fill,stroke}) => `
    <line x1="-11" y1="-8" x2="11" y2="-8" stroke="${fill}" stroke-width="1.4"/>
    <line x1="-11" y1="-8" x2="11" y2="-8" stroke="${fill}" stroke-width="1.4" transform="rotate(35)"/>
    <path d="M-2,-3 L2,-3 L3,3 L2,7 L4,7 L4,8 L-4,8 L-4,7 L-2,7 L-3,3 Z"
          fill="${fill}" stroke="${stroke}" stroke-width="0.4"/>
    <circle cx="0" cy="0" r="1.2" fill="${stroke}"/>`,
};
// Per-category base icon size in px (heavy bigger than light, etc.)
const ICON_SIZE = { light: 26, jet: 33, heavy: 40, glider: 32, heli: 36 };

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
  const cat = classify(hex);
  const c = CATEGORY_COLORS[cat] || CATEGORY_COLORS.commercial;
  const acCat = aircraftCategory(hex);
  const scale = iconScale();
  const baseSz = ICON_SIZE[acCat] || ICON_SIZE.jet;
  const sz = Math.round(baseSz * scale);
  const anchor = Math.round(sz / 2);
  const fontSz = Math.max(9, Math.round(15 * scale));
  const labelOffX = Math.round(14 * scale);
  const labelOffY = Math.round(-12 * scale);
  const body = (ICON_SVG[acCat] || ICON_SVG.jet)({ fill: c.fill, stroke: c.stroke });
  const svg = `<svg width="${sz}" height="${sz}" viewBox="-12 -12 24 24" style="transform: rotate(${h}deg)">${body}</svg>`;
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

// ─── Tracked Aircraft Activity Log panel ───────────────────────────────────

// Session paths: user checks the box on a row → we fetch the path for that
// session and drop a random-color polyline on the map. Unchecking removes
// the layer. Re-renders of the table (sort click, day change, auto-refresh)
// preserve state because the checkbox's initial `checked` attr is derived
// from whether activePaths currently holds the session id.
const activePaths = new Map(); // sessionId -> L.polyline
const PATH_COLOR = '#ff8800';  // bright orange, stands out on OSM tiles

// Label text prefers tail number, then callsign, then falls back to hex.
function pathLabel(sess) {
  const tail = (sess && sess.tail || '').trim();
  if (tail && tail !== '—') return tail;
  const cs = (sess && sess.callsign || '').trim();
  if (cs) return cs;
  return (sess && sess.hex) || '';
}

async function togglePath(sessionId, checked, sess) {
  if (!checked) {
    const pl = activePaths.get(sessionId);
    if (pl) { map.removeLayer(pl); activePaths.delete(sessionId); }
    return;
  }
  if (activePaths.has(sessionId)) return;
  try {
    const r = await fetch('/api/sessions/' + sessionId + '/path');
    if (!r.ok) throw new Error('HTTP ' + r.status);
    const pts = await r.json();
    if (!Array.isArray(pts) || pts.length < 2) {
      console.log('squawkd: session', sessionId, 'has', (pts||[]).length, 'path point(s); nothing to draw');
      return;
    }
    const latlngs = pts.map(p => [p.lat, p.lon]);
    const pl = L.polyline(latlngs, { color: PATH_COLOR, weight: 3, opacity: 0.9 }).addTo(map);
    const label = pathLabel(sess);
    if (label) {
      pl.bindTooltip(label, { permanent: true, direction: 'center', className: 'path-label' });
    }
    activePaths.set(sessionId, pl);
  } catch (e) {
    console.warn('squawkd: path fetch failed for session', sessionId, e);
  }
}

function fmtClock(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (isNaN(d)) return '—';
  return d.toLocaleTimeString([], { hour:'2-digit', minute:'2-digit', second:'2-digit' });
}
// Session End is missing for live (still-visible) aircraft; we treat them
// as "now" for sorting so they appear alongside the most recent finalized
// rows instead of sinking to one end of the table.
function endSortKey(r) { return r.end_ts || new Date().toISOString(); }

const SIGHT_COLS = [
  { key: 'path',     label: 'Show Path', sort: (a,b)=>0, sortable: false,
    render: r => r.id
      ? `<input type="checkbox" class="path-toggle" data-sid="${r.id}"${activePaths.has(r.id)?' checked':''} title="Show flight path on map">`
      : '' },
  { key: 'start_ts', label: 'Start',    sort: (a,b)=>(a.start_ts||'').localeCompare(b.start_ts||''),
    render: r => fmtClock(r.start_ts) },
  { key: 'end_ts',   label: 'End',      sort: (a,b)=>endSortKey(a).localeCompare(endSortKey(b)),
    render: r => r.end_ts ? fmtClock(r.end_ts) : '<span class="live">live</span>' },
  { key: 'category', label: 'Category', sort: (a,b)=>(a.category||'').localeCompare(b.category||''),
    render: r => `<span class="cat-${r.category||'commercial'}">${r.category||''}</span>` },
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
let sightingsSort = { key: 'start_ts', dir: -1 }; // newest session first by default
let activeDay = null;                             // YYYY-MM-DD or null for "all"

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
    body.innerHTML = '<div style="padding:20px;color:#888">No sightings yet. Military and emergency-services aircraft will appear here as they are identified.</div>';
    count.textContent = '0 sessions';
    return;
  }

  // Bucket by the local calendar day the session started on.
  const byDay = {};
  for (const r of sightingsData) {
    const d = new Date(r.start_ts);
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
    const sortable = c.sortable !== false;
    const active = sortable && c.key === sightingsSort.key;
    const arrow = active ? (sightingsSort.dir > 0 ? '▲' : '▼') : '';
    const attr = sortable ? ` data-col="${c.key}"` : ' class="no-sort"';
    return `<th${attr}>${c.label}<span class="sort-arrow">${arrow}</span></th>`;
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
  count.textContent = `${sorted.length} on ${activeDay} · ${sightingsData.length} total sessions`;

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
  // Path checkbox. Hand the row's session object to togglePath so it can
  // label the polyline with tail or callsign without a second fetch.
  const byId = new Map(sorted.map(r => [r.id, r]));
  body.querySelectorAll('.path-toggle').forEach(cb => {
    cb.addEventListener('change', () => {
      const sid = parseInt(cb.dataset.sid, 10);
      if (!isFinite(sid)) return;
      togglePath(sid, cb.checked, byId.get(sid));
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

let sightingsRefreshTimer = null;

function openSightings() {
  document.getElementById('sightings-panel').classList.remove('hidden');
  document.body.classList.add('panel-open');
  setTimeout(() => map.invalidateSize(), 200);
  loadSightings();
  // Auto-refresh while the panel is visible so newly logged sightings appear
  // without a manual reload (and the day-pager shows a new day after midnight).
  if (sightingsRefreshTimer == null) {
    sightingsRefreshTimer = setInterval(() => {
      if (!document.getElementById('sightings-panel').classList.contains('hidden')) {
        loadSightings();
      }
    }, 15000);
  }
}
function closeSightings() {
  document.getElementById('sightings-panel').classList.add('hidden');
  document.body.classList.remove('panel-open');
  setTimeout(() => map.invalidateSize(), 200);
  if (sightingsRefreshTimer != null) {
    clearInterval(sightingsRefreshTimer);
    sightingsRefreshTimer = null;
  }
  // Reset so reopening the panel lands on today (not whatever day was last viewed).
  activeDay = null;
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
