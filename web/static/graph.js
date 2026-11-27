// Phase 6 views: topic timelines, "possibly the same work", and the
// reviewers' merge queue. Server data is inserted as text only.

import { el, safeURL, message, timecode } from "./ui.js";

async function call(method, url, body) {
  const opts = { method, headers: { Accept: "application/json" }, credentials: "same-origin" };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(url, opts);
  if (res.status === 204) return null;
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || `Request failed (${res.status})`);
  return data;
}

const RELATION_TEXT = {
  FULL_WORK: "",
  MIRROR_HOST: "Mirror",
  EDITION_VARIANT: "Edition",
  TRAILER_CLIP: "Trailer or clip",
  COMMENTARY_REVIEW: "Commentary or review",
};

const LANG = (() => {
  try { return new Intl.DisplayNames([navigator.language || "en"], { type: "language" }); } catch { return null; }
})();
export function langName(code) {
  try { return (LANG && LANG.of(code)) || code; } catch { return code; }
}

// routeLabel says what a route is beyond the full work: "Mirror", "Edition ·
// French audio", "Trailer or clip".
export function routeLabel(r) {
  const parts = [];
  if (RELATION_TEXT[r.relationType]) parts.push(RELATION_TEXT[r.relationType]);
  if (Array.isArray(r.audioLangs) && r.audioLangs.length) parts.push(`${r.audioLangs.map(langName).join(", ")} audio`);
  if (Array.isArray(r.subtitleLangs) && r.subtitleLangs.length) parts.push(`${r.subtitleLangs.map(langName).join(", ")} subtitles`);
  return parts.join(" · ");
}

// ---------- possibly the same work ----------

export async function relatedSection(workId) {
  const data = await call("GET", `/api/v1/works/${encodeURIComponent(workId)}/related`).catch(() => null);
  const list = (data && data.possiblySame) || [];
  if (!list.length) return null;
  const ul = el("ul", { class: "plain-list" });
  for (const c of list) {
    const o = c.b;
    const meta = [o.year, o.runtimeSec ? timecode(o.runtimeSec * 1000) : null, (o.domains || []).join(", ")].filter(Boolean).join(" · ");
    ul.append(el("li", {}, el("a", { href: `#/work/${encodeURIComponent(o.id)}` }, o.title), el("span", { class: "card-meta" }, ` ${meta}`)));
  }
  return el("section", { class: "related", "aria-labelledby": "related-h" },
    el("h2", { id: "related-h" }, "Possibly the same work"),
    el("p", { class: "field-help" }, "Not confirmed: these match on evidence such as length, description or captions, and wait for review before being joined."),
    ul);
}

// ---------- timelines ----------

const ROLE_TEXT = { PRIMARY: "Primary sources", COMMENTARY: "Commentary and reviews", CORRECTIONS: "Corrections" };

function day(iso) {
  return new Date(iso).toLocaleDateString(undefined, { day: "numeric", month: "short" });
}

function itemNode(it, ctx) {
  const link = safeURL(it.pageUrl);
  const embed = typeof it.embedUrl === "string" && it.embedUrl.startsWith("https://") ? it.embedUrl : "";
  const title = embed
    ? el("button", { type: "button", class: "link-button timeline-play" }, it.title)
    : el("a", { href: link || "#", target: "_blank", rel: "noopener noreferrer" }, it.title);
  if (embed) {
    title.addEventListener("click", () => ctx.shell.open({ key: embed, title: it.title, domain: it.domain, url: link, embedUrl: embed,
      seek: it.seekCapability || "NONE", workId: it.workId }, { opener: title }));
  }
  return el("li", { class: it.new ? "timeline-item new" : "timeline-item" },
    el("span", { class: "card-meta" }, day(it.published)), " ",
    it.new ? el("span", { class: "badge" }, "New") : null, it.new ? " " : null,
    title, el("span", { class: "card-meta" }, ` · ${it.domain}`),
    it.role !== "PRIMARY" ? el("span", { class: "role-reason" }, ` (${it.roleReason})`) : null);
}

export function renderTimeline(tl, ctx, heading) {
  const nodes = [el("h1", {}, heading)];
  const summary = [`${tl.items} videos from the last ${tl.days} days in ${tl.events.length} events`];
  if (tl.since) summary.push(tl.new ? `${tl.new} new since your last visit on ${day(tl.since)}` : `nothing new since your last visit on ${day(tl.since)}`);
  nodes.push(el("p", { class: "rules-line" }, summary.join(" · ") + "."));
  nodes.push(el("p", { class: "field-help" },
    tl.byMeaning ? "Videos are grouped by meaning and date. " : "Videos are grouped by title words and date. ",
    "Commentary and corrections are recognised by simple rules on titles and descriptions, with the reason shown; everything else is listed as a primary source. A guide, not a verdict."));

  const multi = tl.events.filter((e) => e.primary.length + e.commentary.length + e.corrections.length > 1);
  const single = tl.events.filter((e) => e.primary.length + e.commentary.length + e.corrections.length === 1);
  // Catch-up: events with something new come first.
  multi.sort((a, b) => (b.new > 0) - (a.new > 0));
  for (const e of multi) {
    const sec = el("section", { class: e.new ? "event new" : "event" },
      el("h2", { class: "event-title" }, e.label),
      el("p", { class: "card-meta" }, `${day(e.start)}${day(e.start) !== day(e.end) ? " to " + day(e.end) : ""}`,
        e.new ? ` · ${e.new} new` : ""));
    for (const [key, list] of [["PRIMARY", e.primary], ["CORRECTIONS", e.corrections], ["COMMENTARY", e.commentary]]) {
      if (!list.length) continue;
      const ul = el("ul", { class: "timeline-list" }, ...list.map((it) => itemNode(it, ctx)));
      if (key === "COMMENTARY" && list.length > 3) {
        sec.append(el("details", {}, el("summary", {}, `${ROLE_TEXT[key]} (${list.length})`), ul));
      } else {
        sec.append(el("h3", {}, ROLE_TEXT[key]), ul);
      }
    }
    nodes.push(sec);
  }
  if (single.length) {
    nodes.push(el("section", { class: "event" },
      el("h2", { class: "event-title" }, `Other videos (${single.length})`),
      el("ul", { class: "timeline-list" }, ...single.flatMap((e) => [...e.primary, ...e.corrections, ...e.commentary]).map((it) => itemNode(it, ctx)))));
  }
  if (!tl.events.length) nodes.push(message("No recent videos match this topic."));
  return nodes;
}

export async function showTimeline(view, q, ctx) {
  view.replaceChildren(message("Building the timeline…"));
  try {
    const tl = await call("GET", `/api/v1/timeline?q=${encodeURIComponent(q)}&days=30`);
    view.replaceChildren(...renderTimeline(tl, ctx, `Timeline: ${q}`));
    document.title = `${q} timeline · VISION`;
  } catch (err) {
    view.replaceChildren(message(err.message));
  }
}

export async function showTopicTimeline(view, id, ctx) {
  view.replaceChildren(message("Building the timeline…"));
  try {
    const d = await call("GET", `/api/v1/topics/${encodeURIComponent(id)}/timeline?days=30`);
    view.replaceChildren(...renderTimeline(d.timeline, ctx, d.topic.name));
    document.title = `${d.topic.name} · VISION`;
  } catch (err) {
    view.replaceChildren(message(err.message));
  }
}

// ---------- review queue ----------

const RELATIONS = [["MIRROR_HOST", "Same work (mirror or copy)"], ["EDITION_VARIANT", "Edition or dub"], ["TRAILER_CLIP", "Trailer or clip"], ["COMMENTARY_REVIEW", "Commentary or review"]];

function side(s) {
  const link = safeURL(s.pageUrl);
  const meta = [s.type === "WEB_VIDEO" ? null : s.type, s.year, s.runtimeSec ? timecode(s.runtimeSec * 1000) : null,
    s.language ? langName(s.language) : null, (s.domains || []).join(", ")].filter(Boolean).join(" · ");
  return el("div", { class: "review-side" },
    el("a", { href: `#/work/${encodeURIComponent(s.id)}` }, s.title),
    el("p", { class: "card-meta" }, meta),
    link ? el("a", { href: link, target: "_blank", rel: "noopener noreferrer", class: "card-meta" }, "Open the page") : null);
}

export async function showReview(view, account, announce, offset = 0) {
  if (!account.state.reviewer) {
    view.replaceChildren(message("Only reviewers can see the merge queue."));
    return;
  }
  document.title = "Review · VISION";
  view.replaceChildren(message("Loading…"));
  let data;
  try {
    data = await call("GET", `/api/v1/review?offset=${offset}`);
  } catch (err) {
    view.replaceChildren(message(err.message));
    return;
  }
  const list = el("ol", { class: "review-list", start: offset + 1 });
  const pending = [];
  for (const c of data.candidates) {
    const rel = el("select", { "aria-label": "Relation" }, ...RELATIONS.map(([v, t]) => el("option", { value: v, selected: v === c.proposedRelation }, t)));
    const status = el("span", { class: "form-status", role: "status" });
    const yes = el("button", { type: "button" }, "Same work: merge");
    const no = el("button", { type: "button", class: "secondary" }, "Different works");
    const li = el("li", { class: "review-item" },
      el("div", { class: "review-pair" }, side(c.a), side(c.b)),
      el("p", { class: "card-meta" }, `Score ${(c.score * 100).toFixed(0)}%`),
      el("ul", { class: "evidence" }, ...c.evidence.map((e) =>
        el("li", { class: e.weight > 0 ? "for" : e.weight < 0 ? "against" : "" }, `${e.weight > 0 ? "+" : e.weight < 0 ? "−" : "·"} ${e.detail}`))),
      el("div", { class: "review-actions" }, rel, yes, no, status));
    const act = async (fn, done) => {
      yes.disabled = no.disabled = true;
      try {
        await fn();
        status.textContent = done;
        li.classList.add("decided");
        announce(done);
      } catch (err) {
        status.textContent = err.message;
        yes.disabled = no.disabled = false;
      }
    };
    const confirmIt = () => act(() => call("POST", `/api/v1/review/${c.id}/confirm`, { relation: rel.value }), "Merged.");
    yes.addEventListener("click", confirmIt);
    no.addEventListener("click", () => act(() => call("POST", `/api/v1/review/${c.id}/reject`, {}), "Kept apart."));
    pending.push({ li, confirmIt });
    list.append(li);
  }
  const all = el("button", { type: "button" }, "Merge every pair on this page");
  all.addEventListener("click", async () => {
    if (!confirm(`Merge all ${pending.length} pairs shown on this page? Each can be undone from the list of recent merges.`)) return;
    for (const p of pending) if (!p.li.classList.contains("decided")) await p.confirmIt();
  });
  const nav = el("p", {},
    offset > 0 ? el("a", { href: `#/review/${Math.max(0, offset - 25)}` }, "Previous page") : null, " ",
    offset + 25 < data.total ? el("a", { href: `#/review/${offset + 25}` }, "Next page") : null);
  view.replaceChildren(
    el("h1", {}, "Possibly the same work"),
    el("p", { class: "field-help" }, `${data.total} pairs wait for review, strongest evidence first. Nothing is merged without a reviewer; every merge can be undone.`),
    data.candidates.length ? all : null, list, nav, await mergesSection(announce));
}

async function mergesSection(announce) {
  const data = await call("GET", "/api/v1/review/merges").catch(() => ({ merges: [] }));
  const ul = el("ul", { class: "plain-list" });
  for (const m of data.merges) {
    const undo = el("button", { type: "button", class: "link-button" }, "Undo");
    undo.addEventListener("click", async () => {
      try {
        await call("POST", `/api/v1/review/merges/${m.absorbed}/undo`, {});
        undo.replaceWith(el("span", { class: "card-meta" }, " undone"));
        announce("Merge undone.");
      } catch (err) {
        undo.textContent = err.message;
      }
    });
    ul.append(el("li", {}, `“${m.absorbedTitle}” into `, el("a", { href: `#/work/${m.survivor}` }, m.survivorTitle), " ", undo));
  }
  return el("section", {}, el("h2", {}, "Recent merges"), data.merges.length ? ul : message("None yet."));
}
