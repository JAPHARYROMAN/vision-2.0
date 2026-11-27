// VISION web app: title search, availability, the Viewing Shell and the queue.
// All server data is inserted with textContent or validated attributes,
// never as HTML. (ES module: strict mode is implicit.)

import { Queue } from "./queue.js";
import { Shell } from "./shell.js";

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
let currentWork = null;

const liveRegion = document.getElementById("announcer");
function announce(text) {
  liveRegion.textContent = "";
  // A fresh text node makes screen readers announce repeated messages too.
  requestAnimationFrame(() => { liveRegion.textContent = text; });
}

const queue = new Queue();
const shell = new Shell(document.getElementById("shell"), queue, announce);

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
    setView(message("Search for films, series and videos, or for something said inside a video."));
    return;
  }
  setView(message("Searching…"));
  // Titles and moments are searched in parallel; either may be empty.
  const [titles, moments] = await Promise.allSettled([
    getJSON(`/api/v1/search?q=${encodeURIComponent(q)}&limit=24`),
    getJSON(`/api/v1/moments?q=${encodeURIComponent(q)}&region=${region()}&limit=12`),
  ]);
  const nodes = [el("h1", { class: "visually-hidden" }, `Results for ${q}`)];

  const titleResults = titles.status === "fulfilled" ? titles.value.results : [];
  if (titleResults.length) {
    const list = el("ul", { class: "grid" });
    for (const w of titleResults) {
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
    nodes.push(el("h2", { class: "section-title" }, "Titles"), list);
  }

  const momentResults = moments.status === "fulfilled" ? moments.value.results : [];
  if (momentResults.length) {
    nodes.push(el("h2", { class: "section-title" }, "Moments inside videos"), renderMoments(momentResults));
  }

  if (nodes.length === 1) {
    const failed = titles.status === "rejected" && moments.status === "rejected";
    setView(message(failed ? titles.reason.message : `Nothing matches “${q}”.`));
    return;
  }
  setView(...nodes);
}

// ---------- moments ----------

function timecode(ms) {
  const t = Math.floor(ms / 1000);
  const h = Math.floor(t / 3600), m = Math.floor((t % 3600) / 60), s = t % 60;
  const mm = h ? String(m).padStart(2, "0") : String(m);
  return (h ? `${h}:` : "") + `${mm}:${String(s).padStart(2, "0")}`;
}

// snippetNodes turns "\u0002match\u0003" markers into <mark> elements without HTML parsing.
function snippetNodes(text) {
  const out = [];
  let inMark = false;
  for (const part of String(text).split(/([\u0002\u0003])/)) {
    if (part === "\u0002") { inMark = true; continue; }
    if (part === "\u0003") { inMark = false; continue; }
    if (part) out.push(inMark ? el("mark", {}, part) : document.createTextNode(part));
  }
  return out;
}

function renderMoments(hits) {
  const list = el("ol", { class: "moments" });
  for (const h of hits) {
    const at = timecode(h.startMs);
    const page = safeURL(h.deepLink) || safeURL(h.pageUrl);
    if (!page) continue;
    const embed = typeof h.embedUrl === "string" && h.embedUrl.startsWith("https://") ? h.embedUrl : "";
    const item = {
      key: embed || safeURL(h.pageUrl),
      title: h.title,
      domain: h.domain,
      url: safeURL(h.pageUrl),
      embedUrl: embed,
      seek: h.seekCapability || "NONE",
      workId: h.workId,
    };
    let action;
    if (embed) {
      action = el("button", { type: "button", class: "moment-play" }, `Play from ${at}`);
      action.addEventListener("click", () => {
        queue.setCurrent(queue.add(item));
        shell.open(item, { start: Math.floor(h.startMs / 1000), opener: action });
      });
    } else {
      action = el("a", { class: "moment-play", href: page, target: "_blank", rel: "noopener noreferrer" },
        `Open on ${h.domain} at ${at}`);
    }
    const notes = [h.domain];
    if (h.autoGenerated) notes.push("machine-made captions");
    if (h.matchedBy === "meaning") notes.push("matched by meaning");
    list.append(el("li", { class: "moment" },
      el("div", { class: "moment-head" },
        el("span", { class: "moment-time" }, at),
        el("a", { class: "moment-title", href: `#/work/${encodeURIComponent(h.workId)}` }, h.title)),
      el("p", { class: "moment-snippet", lang: h.lang && h.lang !== "und" ? h.lang : null }, ...snippetNodes(h.snippet)),
      el("div", { class: "moment-foot" }, el("span", { class: "moment-meta" }, notes.join(" · ")), action),
    ));
  }
  return list;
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

  src.addEventListener("work", (e) => {
    currentWork = JSON.parse(e.data);
    renderWorkHeader(header, currentWork);
  });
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

// queueItem turns a route into a queue entry. Only routes the resolver marked
// as verified carry an embedUrl; everything else is opened on its host.
function queueItem(r) {
  const url = safeURL(r.url);
  if (!url) return null;
  const embed = typeof r.embedUrl === "string" && r.embedUrl.startsWith("https://") ? r.embedUrl : "";
  const name = r.providerName || r.domain;
  const workTitle = currentWork ? currentWork.title : name;
  return {
    key: embed || url,
    title: r.providerName ? `${workTitle} (${name})` : workTitle,
    domain: r.domain,
    url,
    embedUrl: embed,
    seek: r.seekCapability || "NONE",
    workId: currentWork ? currentWork.id : "",
  };
}

function renderRoutes(node, routes) {
  node.replaceChildren();
  for (const [type, label] of ACCESS) {
    const items = routes.filter((r) => r.accessType === type);
    if (!items.length) continue;
    const list = el("ul", { class: "routes" });
    for (const r of items) {
      const item = queueItem(r);
      if (!item) continue;
      const logo = safeURL(r.logoUrl);
      const name = r.providerName || r.domain;
      const inline = item.embedUrl !== "";

      // Route indicator (spec Section 9): the label says exactly what happens.
      const primary = inline
        ? el("button", { type: "button", class: "route-main" },
            logo ? el("img", { src: logo, alt: "", width: 40, height: 40, referrerpolicy: "no-referrer" }) : el("span", { class: "nologo" }),
            el("span", { class: "route-name" }, name),
            el("span", { class: "route-how" }, `Play here · from ${r.domain}`))
        : el("a", { class: "route-main", href: item.url, target: "_blank", rel: "noopener noreferrer" },
            logo ? el("img", { src: logo, alt: "", width: 40, height: 40, referrerpolicy: "no-referrer" }) : el("span", { class: "nologo" }),
            el("span", { class: "route-name" }, name),
            el("span", { class: "route-how" }, `Open on ${r.domain} (new tab)`));
      if (inline) {
        primary.addEventListener("click", () => {
          queue.setCurrent(queue.add(item));
          shell.open(item, { opener: primary });
        });
      }

      const queued = queue.has(item.key);
      const add = el("button", { type: "button", class: "route-queue", "aria-label": `Add ${name} to queue` },
        queued ? "Queued" : "Add to queue");
      if (queued) add.disabled = true;
      add.addEventListener("click", () => {
        queue.add(item);
        add.textContent = "Queued";
        add.disabled = true;
        announce(`Added ${item.title} to your queue.`);
      });

      list.append(el("li", { class: inline ? "route inline" : "route" }, primary, add));
    }
    node.append(el("section", { class: "group" }, el("h2", {}, label), list));
  }
  if (!node.children.length) {
    node.append(message(`No known ways to watch in ${region()} yet.`));
  }
}

// ---------- queue panel ----------

function renderQueue() {
  const panel = document.getElementById("queue");
  const items = queue.items;
  document.getElementById("queue-count").textContent = items.length ? `(${items.length})` : "";
  const list = el("ol", { class: "queue-list" });
  items.forEach((it, i) => {
    const current = i === queue.current;
    const play = el("button", { type: "button", class: "queue-play", "aria-current": current ? "true" : null },
      el("span", { class: "queue-title" }, it.title),
      el("span", { class: "queue-how" }, it.embedUrl ? `Play here · ${it.domain}` : `Open on ${it.domain}`));
    play.addEventListener("click", () => shell.playIndex(i));
    const remove = el("button", { type: "button", class: "queue-remove", "aria-label": `Remove ${it.title} from queue` }, "Remove");
    remove.addEventListener("click", () => {
      queue.remove(i);
      announce(`Removed ${it.title} from your queue.`);
    });
    list.append(el("li", { class: current ? "current" : null }, play, remove));
  });
  const body = document.getElementById("queue-body");
  body.replaceChildren(items.length ? list : el("p", { class: "message" }, "Nothing queued yet. Use “Add to queue” on any title."));
  if (items.length) {
    const clear = el("button", { type: "button", class: "queue-clear" }, "Clear queue");
    clear.addEventListener("click", () => { queue.clear(); announce("Queue cleared."); });
    body.append(clear);
  }
  panel.hidden = false;
}

queue.addEventListener("change", renderQueue);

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
renderQueue();
route();
