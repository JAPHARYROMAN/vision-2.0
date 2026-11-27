// Shared DOM helpers. Server data goes in as text or validated attributes only.

export function el(tag, attrs, ...children) {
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
export function safeURL(raw) {
  if (typeof raw !== "string" || raw === "") return null;
  try {
    const u = new URL(raw, location.href);
    return u.protocol === "https:" || u.protocol === "http:" ? u.href : null;
  } catch {
    return null;
  }
}

export function typeLabel(type) {
  return { SERIES: "Series", MOVIE: "Film", EPISODE: "Episode", WEB_VIDEO: "Video" }[type] || "";
}

export function message(text) {
  return el("p", { class: "message" }, text);
}

export function timecode(ms) {
  const t = Math.floor(ms / 1000);
  const h = Math.floor(t / 3600), m = Math.floor((t % 3600) / 60), s = t % 60;
  const mm = h ? String(m).padStart(2, "0") : String(m);
  return (h ? `${h}:` : "") + `${mm}:${String(s).padStart(2, "0")}`;
}

