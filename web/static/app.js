// VISION Phase 1 web app: title search and availability.
// All server data is inserted with textContent or validated attributes,
// never as HTML.
"use strict";

const view = document.getElementById("view");
const form = document.getElementById("search-form");
const input = document.getElementById("q");
const regionInput = document.getElementById("region");
const attribution = document.getElementById("attribution");

const ACCESS = [
  ["FREE_OPEN", "Free"],
  ["PUBLIC_DOMAIN", "Public domain"],
  ["CREATOR_DIRECT", "From the creator"],
  ["AD_SUPPORTED", "Free with ads"],
  ["SUBSCRIPTION", "Stream with a subscription"],
  ["RENT", "Rent"],
  ["BUY", "Buy"],
];

const STATE_TEXT = {
  fresh: "updated just now",
  cached: "recently checked",
  stale: "could not refresh, showing older data",
  unavailable: "source unreachable",
  not_applicable: "not applicable",
};

const TIER_TEXT = {
  commercial: "Streaming services and stores",
  open_web: "Open web",
  l1_cache: "Cached result",
};

let activeStream = null;

// ---------- helpers ----------

function el(tag, attrs, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") node.className = v;
    else node.setAttribute(k, v);
  }
  for (const c of children) {
    if (c === null || c === undefined) continue;
    node.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return node;
}

// Only http(s) URLs may become links or images.
function safeURL(raw) {
  if (typeof raw !== "string" || raw === "") return null;
  try {
    const u = new URL(raw, location.href);
    return u.protocol === "https:" || u.protocol === "http:" ? u.href : null;
  } catch {
    return null;
  }
}

function typeLabel(type) {
  return { SERIES: "Series", MOVIE: "Film", EPISODE: "Episode", WEB_VIDEO: "Video" }[type] || "";
}

function setView(...nodes) {
  view.replaceChildren(...nodes);
}

function message(text) {
  return el("p", { class: "message" }, text);
}

function region() {
  const r = (regionInput.value || "").trim().toUpperCase();
  return /^[A-Z]{2}$/.test(r) ? r : "US";
}

function initRegion() {
  let r = localStorage.getItem("vision.region");
  if (!r) {
    const m = (navigator.language || "").match(/-([A-Za-z]{2})$/);
    r = m ? m[1].toUpperCase() : "US";
  }
  regionInput.value = r;
  regionInput.addEventListener("change", () => {
    regionInput.value = region();
    localStorage.setItem("vision.region", regionInput.value);
    route();
  });
}

async function getJSON(url) {
  const res = await fetch(url, { headers: { Accept: "application/json" } });
  const body = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(body.error || `Request failed (${res.status})`);
  return body;
}

// ---------- search ----------

async function showSearch(q) {
  input.value = q;
  if (!q) {
    setView(message("Search for a film or series to see where you can watch it."));
    return;
  }
  setView(message("Searching…"));
  try {
    const { results } = await getJSON(`/api/v1/search?q=${encodeURIComponent(q)}&limit=24`);
    if (!results.length) {
      setView(message(`No titles match “${q}”.`));
      return;
    }
    const list = el("ul", { class: "grid" });
    for (const w of results) {
      const poster = safeURL(w.posterUrl);
      list.append(
        el("li", {},
          el("a", { class: "card", href: `#/work/${encodeURIComponent(w.id)}` },
            poster ? el("img", { src: poster, alt: "", loading: "lazy", referrerpolicy: "no-referrer" }) : el("div", { class: "noposter" }),
            el("span", { class: "card-title" }, w.title),
            el("span", { class: "card-meta" }, [w.year, typeLabel(w.type)].filter(Boolean).join(" · ")),
          ),
        ),
      );
    }
    setView(el("h1", { class: "visually-hidden" }, `Results for ${q}`), list);
  } catch (err) {
    setView(message(err.message));
  }
}

// ---------- title page ----------

function showWork(id) {
  if (activeStream) activeStream.close();
  attribution.textContent = "";

  const header = el("section", { class: "work" }, message("Loading…"));
  const status = el("p", { class: "status" }, `Finding where to watch in ${region()}…`);
  const groups = el("div", { class: "groups" });
  setView(header, status, groups);

  const routes = [];
  const layers = {};
  const src = new EventSource(`/api/v1/resolve/${encodeURIComponent(id)}?region=${region()}`);
  activeStream = src;

  src.addEventListener("work", (e) => renderWorkHeader(header, JSON.parse(e.data)));
  src.addEventListener("layer", (e) => {
    const layer = JSON.parse(e.data);
    layers[layer.tier] = layer;
    routes.push(...(layer.routeList || []));
    renderRoutes(groups, routes);
    renderStatus(status, layers, false);
  });
  src.addEventListener("done", (e) => {
    const m = JSON.parse(e.data);
    src.close();
    routes.length = 0;
    routes.push(...m.routes);
    renderRoutes(groups, routes);
    for (const l of m.layers || []) layers[l.tier] = l;
    renderStatus(status, layers, true, m.fromCache);
    attribution.textContent = (m.attribution || []).join(" ");
  });
  src.addEventListener("error", (e) => {
    src.close();
    let text = "Could not load availability.";
    try { if (e.data) text = JSON.parse(e.data).error || text; } catch {}
    if (!routes.length) {
      // The work may not exist: EventSource hides HTTP status, so ask once.
      getJSON(`/api/v1/works/${encodeURIComponent(id)}`)
        .then(() => { status.textContent = text; })
        .catch((err) => setView(message(err.message)));
    } else {
      status.textContent = text;
    }
  });
}

function renderWorkHeader(node, w) {
  const poster = safeURL(w.posterUrl);
  const meta = [w.year, typeLabel(w.type), w.runtimeSec ? `${Math.round(w.runtimeSec / 60)} min` : null]
    .filter(Boolean).join(" · ");
  node.replaceChildren(
    poster ? el("img", { class: "poster", src: poster, alt: `Poster for ${w.title}`, referrerpolicy: "no-referrer" }) : el("div", { class: "noposter poster" }),
    el("div", { class: "work-text" },
      el("h1", {}, w.title),
      el("p", { class: "card-meta" }, meta),
      w.overview ? el("p", { class: "overview" }, w.overview) : null,
    ),
  );
  document.title = `${w.title} · VISION`;
}

function renderRoutes(node, routes) {
  node.replaceChildren();
  for (const [type, label] of ACCESS) {
    const items = routes.filter((r) => r.accessType === type);
    if (!items.length) continue;
    const list = el("ul", { class: "routes" });
    for (const r of items) {
      const href = safeURL(r.url);
      const logo = safeURL(r.logoUrl);
      const name = r.providerName || r.domain;
      list.append(
        el("li", {},
          el("a", { class: "route", href: href || "#", target: "_blank", rel: "noopener noreferrer" },
            logo ? el("img", { src: logo, alt: "", width: 40, height: 40, referrerpolicy: "no-referrer" }) : el("span", { class: "nologo" }),
            el("span", { class: "route-name" }, name),
            el("span", { class: "route-how" }, `Open on ${r.domain}`),
          ),
        ),
      );
    }
    node.append(el("section", { class: "group" }, el("h2", {}, label), list));
  }
  if (!node.children.length) {
    node.append(message(`No known ways to watch in ${region()} yet.`));
  }
}

function renderStatus(node, layers, done, fromCache) {
  const parts = Object.values(layers)
    .filter((l) => l.tier !== "l1_cache")
    .map((l) => `${TIER_TEXT[l.tier] || l.tier}: ${STATE_TEXT[l.state] || l.state}`);
  if (fromCache) parts.unshift("Cached result");
  node.textContent = done ? `${region()} · ${parts.join(" · ")}` : `Still checking… ${parts.join(" · ")}`;
}

// ---------- routing ----------

function route() {
  const hash = location.hash || "#/";
  const work = hash.match(/^#\/work\/([0-9a-fA-F-]{36})$/);
  if (work) return showWork(work[1]);
  const search = hash.match(/^#\/search\/(.*)$/);
  if (activeStream) activeStream.close();
  attribution.textContent = "";
  document.title = "VISION";
  return showSearch(search ? decodeURIComponent(search[1]) : "");
}

form.addEventListener("submit", (e) => {
  e.preventDefault();
  const q = input.value.trim();
  if (q) location.hash = `#/search/${encodeURIComponent(q)}`;
});

window.addEventListener("hashchange", route);
initRegion();
route();
