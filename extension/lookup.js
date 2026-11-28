// "Where to watch": the highlighted text is searched as a title, and the
// chosen result is resolved for the user's region, with their rules applied
// when the companion is connected.

import { settings, api, hasPermission, requestPermission, el, safeURL } from "./shared.js";

const main = document.getElementById("main");
const q = (new URLSearchParams(location.search).get("q") || "").slice(0, 200);

const ACCESS = {
  FREE_OPEN: "Free", PUBLIC_DOMAIN: "Public domain", CREATOR_DIRECT: "From the creator", AD_SUPPORTED: "Free with ads",
  SUBSCRIPTION: "Subscription", RENT: "Rent", BUY: "Buy",
};
const TYPES = { MOVIE: "Film", SERIES: "Series", EPISODE: "Episode", WEB_VIDEO: "Video" };

function link(href, text) {
  const u = safeURL(href);
  return u ? el("a", { href: u, target: "_blank", rel: "noopener noreferrer" }, text) : el("span", {}, text);
}

async function start() {
  const s = await settings();
  document.title = `${q} · Where to watch · VISION`;
  if (!q) {
    main.replaceChildren(el("p", { class: "muted" }, "Highlight a title on a page, then choose “Where to watch” from the right-click menu."));
    return;
  }
  if (!(await hasPermission(s.server))) {
    const allow = el("button", { type: "button" }, `Allow VISION at ${s.server}`);
    allow.addEventListener("click", async () => { if (await requestPermission(s.server)) start(); });
    main.replaceChildren(el("p", {}, "The companion needs permission to talk to your VISION server."), allow);
    return;
  }
  main.replaceChildren(el("p", { class: "status" }, `Searching for “${q}”…`));
  let data;
  try {
    data = await api(`/api/v1/search?q=${encodeURIComponent(q)}&limit=6`);
  } catch (err) {
    main.replaceChildren(el("p", { class: "status error" }, err.message));
    return;
  }
  const works = (data.results || []).slice(0, 6);
  if (!works.length) {
    main.replaceChildren(el("h1", {}, q), el("p", { class: "muted" }, "VISION has no title by that name."),
      el("p", {}, link(`${s.server}/#/search/${encodeURIComponent(q)}`, "Search VISION, including moments inside videos")));
    return;
  }
  const list = el("ul", { class: "works" });
  const detail = el("section", { class: "detail" });
  works.forEach((w, i) => {
    const meta = [TYPES[w.type], w.year].filter(Boolean).join(" · ");
    const pick = el("button", { type: "button", class: "work", "aria-pressed": String(i === 0) },
      el("span", { class: "title" }, w.title), meta ? el("span", { class: "muted" }, ` ${meta}`) : null);
    pick.addEventListener("click", () => {
      list.querySelectorAll("button").forEach((b) => b.setAttribute("aria-pressed", String(b === pick)));
      resolve(s, w, detail);
    });
    list.append(el("li", {}, pick));
  });
  main.replaceChildren(el("h1", {}, `“${q}”`), list, detail);
  resolve(s, works[0], detail);
}

async function resolve(s, work, node) {
  node.replaceChildren(el("p", { class: "status" }, `Checking where to watch in ${s.region}…`));
  let m;
  try {
    m = await api(`/api/v1/resolve/${encodeURIComponent(work.id)}?region=${s.region}`);
  } catch (err) {
    node.replaceChildren(el("p", { class: "status error" }, err.message));
    return;
  }
  const routes = m.routes || [];
  const commercial = routes.filter((r) => r.tier === "commercial");
  const open = routes.filter((r) => r.tier !== "commercial");
  const parts = [el("h2", {}, work.title, work.year ? ` (${work.year})` : "")];
  if (!routes.length) parts.push(el("p", { class: "muted" }, `No known way to watch it in ${s.region}.`));
  if (commercial.length) {
    const byAccess = new Map();
    for (const r of commercial) {
      const k = ACCESS[r.accessType] || r.accessType;
      if (!byAccess.has(k)) byAccess.set(k, []);
      byAccess.get(k).push(r);
    }
    const dl = el("dl", { class: "routes" });
    for (const [k, rs] of byAccess) {
      dl.append(el("dt", {}, k), el("dd", {}, ...rs.flatMap((r, i) => [i ? ", " : null, link(r.url, r.providerName || r.domain)])));
    }
    parts.push(el("h3", {}, "Streaming services and stores"), dl);
  }
  if (open.length) {
    parts.push(el("h3", {}, "Open web"), el("ul", { class: "open" }, ...open.slice(0, 8).map((r) =>
      el("li", {}, link(r.url, r.domain), el("span", { class: "muted" }, ` · ${ACCESS[r.accessType] || r.accessType}`)))));
  }
  if (m.attribution?.length) parts.push(el("p", { class: "muted small" }, m.attribution.join(" ")));
  parts.push(el("p", {}, link(`${s.server}/#/work/${encodeURIComponent(work.id)}`, "Open in VISION")));
  node.replaceChildren(...parts);
}

start();
