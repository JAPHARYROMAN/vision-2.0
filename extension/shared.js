// Shared by the popup, the lookup window, the options page and the
// background worker. The companion talks only to the VISION server the user
// configured, with its own bearer token and never with cookies (ADR 0010).

export const DEFAULT_SERVER = "http://127.0.0.1:18080";

// validServer returns the origin of a VISION server address, or null. Plain
// HTTP is accepted only for this computer, where it never crosses a network.
export function validServer(raw) {
  let u;
  try {
    u = new URL(String(raw || "").trim());
  } catch {
    return null;
  }
  if (u.username || u.password) return null;
  const local = ["127.0.0.1", "localhost", "[::1]"].includes(u.hostname) || u.hostname.endsWith(".localhost");
  if (u.protocol === "https:" || (u.protocol === "http:" && local)) return u.origin;
  return null;
}

export function originPattern(server) {
  const u = new URL(server);
  return `${u.protocol}//${u.hostname}/*`;
}

function guessRegion() {
  const m = (navigator.language || "").match(/-([A-Za-z]{2})$/);
  return m ? m[1].toUpperCase() : "US";
}

export async function settings() {
  const s = await chrome.storage.local.get(["server", "token", "label", "region"]);
  return {
    server: validServer(s.server) || DEFAULT_SERVER,
    token: typeof s.token === "string" ? s.token : "",
    label: s.label || "",
    region: /^[A-Z]{2}$/.test(s.region || "") ? s.region : guessRegion(),
  };
}

export function hasPermission(server) {
  return chrome.permissions.contains({ origins: [originPattern(server)] });
}

// requestPermission must run inside a click handler.
export function requestPermission(server) {
  return chrome.permissions.request({ origins: [originPattern(server)] });
}

export class APIError extends Error {
  constructor(message, status) {
    super(message);
    this.status = status;
  }
}

// api calls the VISION server. With auth (the default) it sends the
// companion token when one is stored; a 401 then means the connection was
// revoked, so the token is forgotten.
export async function api(path, { method = "GET", body, auth = true } = {}) {
  const s = await settings();
  const headers = { Accept: "application/json" };
  if (auth && s.token) headers.Authorization = `Bearer ${s.token}`;
  const opts = { method, headers, credentials: "omit", cache: "no-store" };
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(s.server + path, opts);
  } catch {
    throw new APIError(`Cannot reach VISION at ${s.server}.`, 0);
  }
  if (res.status === 401 && auth && s.token) await chrome.storage.local.remove(["token", "label"]);
  if (res.status === 204) return null;
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new APIError(data.error || `Request failed (${res.status})`, res.status);
  return data;
}

// el builds DOM nodes; text always goes in as text, never as HTML.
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

// safeURL keeps only http(s) links.
export function safeURL(raw) {
  try {
    const u = new URL(raw);
    return u.protocol === "https:" || u.protocol === "http:" ? u.href : null;
  } catch {
    return null;
  }
}

export function timecode(ms) {
  const t = Math.floor(ms / 1000);
  const h = Math.floor(t / 3600), m = Math.floor((t % 3600) / 60), s = t % 60;
  return (h ? `${h}:${String(m).padStart(2, "0")}` : String(m)) + `:${String(s).padStart(2, "0")}`;
}

// snippet renders a moment excerpt whose matches the server marked with
// \u0002 ... \u0003, as text and <mark> elements.
export function snippet(text) {
  const out = el("span", { class: "snippet" });
  const parts = String(text || "").split(/([\u0002\u0003])/);
  let marked = false;
  for (const p of parts) {
    if (p === "\u0002") marked = true;
    else if (p === "\u0003") marked = false;
    else if (p) out.append(marked ? el("mark", {}, p) : document.createTextNode(p));
  }
  return out;
}
