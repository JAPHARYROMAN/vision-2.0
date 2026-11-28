// Browser companion pages (Phase 7, ADR 0010): connecting the extension to
// an account, and listing or disconnecting connected extensions.
//
// Connecting: the extension opens #/companion/connect/<state> and listens on
// this tab. On "Connect", this page asks the server for a companion token and
// posts it to its own window (target origin: this origin only), where the
// extension's content script receives it, checks the state, and answers with
// an acknowledgement. Without an answer the token is revoked straight away,
// so a token never outlives a failed hand-over.

import { el, message } from "./ui.js";
import { signInURL } from "./workspace.js";

const STATE_RE = /^[A-Za-z0-9_-]{16,64}$/;
const ACK_TIMEOUT_MS = 5000;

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

const api = {
  list: () => call("GET", "/api/v1/me/companions").then((d) => d.companions || []),
  create: (label) => call("POST", "/api/v1/me/companions", { label }),
  revoke: (id) => call("DELETE", `/api/v1/me/companions/${encodeURIComponent(id)}`, {}),
};

function defaultLabel() {
  const ua = navigator.userAgent;
  const browser = /Edg\//.test(ua) ? "Edge" : /Firefox\//.test(ua) ? "Firefox" : /Chrome\//.test(ua) ? "Chrome" : "Browser";
  const os = /Windows/.test(ua) ? "Windows" : /Mac OS X/.test(ua) ? "macOS" : /Android/.test(ua) ? "Android" : /Linux/.test(ua) ? "Linux" : "";
  return os ? `${browser} on ${os}` : browser;
}

function waitForAck(state) {
  return new Promise((resolve) => {
    const done = (ok) => {
      window.removeEventListener("message", onMessage);
      clearTimeout(timer);
      resolve(ok);
    };
    const onMessage = (e) => {
      if (e.source !== window || e.origin !== location.origin) return;
      const d = e.data;
      if (d && d.type === "vision-companion-ack" && d.state === state) done(true);
    };
    const timer = setTimeout(() => done(false), ACK_TIMEOUT_MS);
    window.addEventListener("message", onMessage);
  });
}

const CAN = [
  "Show where a title you highlight is available, with your rules applied",
  "Tell you whether the video you are watching is in VISION, and search inside it",
  "Add the video to your queue and clip timestamped notes",
  "Block or unblock the current site in your rules",
];
const CANNOT = [
  "See your browsing history or any page you do not act on",
  "Export or delete your account, or connect other devices",
  "Review merges in the canonical graph",
];

export function showConnect(view, account, announce, state) {
  document.title = "Connect the browser companion · VISION";
  if (!STATE_RE.test(state)) {
    view.replaceChildren(message("This connection link is incomplete. Start again from the extension's Connect button."));
    return;
  }
  if (!account.signedIn) {
    const p = message("");
    p.append(el("a", { href: signInURL() }, "Sign in"), " to connect the VISION browser companion to your account.");
    view.replaceChildren(el("h1", {}, "Connect the browser companion"), p);
    return;
  }
  const label = el("input", { id: "cmp-label", maxlength: 80, value: defaultLabel() });
  const status = el("p", { class: "form-status", role: "status" });
  const connect = el("button", { type: "submit" }, "Connect");
  const form = el("form", { class: "inline-form" }, el("label", { for: "cmp-label" }, "Name this browser"), label, connect);
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    connect.disabled = true;
    status.textContent = "Connecting…";
    let created;
    try {
      created = await api.create(label.value.trim());
    } catch (err) {
      status.textContent = err.message;
      connect.disabled = false;
      return;
    }
    const acked = waitForAck(state);
    // Only this window, on this origin, receives the token.
    window.postMessage({ type: "vision-companion-token", state, token: created.token, label: created.companion.label }, location.origin);
    created.token = null;
    if (await acked) {
      form.remove();
      status.textContent = "Connected. You can close this tab; the extension is ready.";
      announce("Browser companion connected.");
    } else {
      await api.revoke(created.companion.id).catch(() => {});
      status.textContent = "The extension did not answer, so nothing was connected. Make sure the VISION companion is installed and allowed on this site, then use its Connect button again.";
      connect.disabled = false;
    }
  });
  view.replaceChildren(
    el("h1", {}, "Connect the browser companion"),
    el("p", {}, `Signed in as ${account.name}. The companion will act for this account.`),
    el("h2", {}, "It can"), el("ul", {}, ...CAN.map((t) => el("li", {}, t))),
    el("h2", {}, "It cannot"), el("ul", {}, ...CANNOT.map((t) => el("li", {}, t))),
    el("p", { class: "field-help" }, "It only sends VISION the text you highlight or the address of the video you ask about. You can disconnect it here or from your workspace at any time."),
    form, status);
  label.focus();
}

// companionsSection lists connected extensions in the workspace.
export function companionsSection(announce) {
  const box = el("section", { "aria-labelledby": "cmp-h" }, el("h2", { id: "cmp-h" }, "Browser companion"));
  const render = async () => {
    let list;
    try {
      list = await api.list();
    } catch {
      box.replaceChildren(box.firstChild, message("Could not load connected browsers."));
      return;
    }
    const intro = el("p", { class: "field-help" },
      "The VISION extension shows availability for highlighted titles, searches inside the video you are watching and clips notes. " +
      "Install it from the extension folder of the VISION source, then use its Connect button.");
    if (!list.length) {
      box.replaceChildren(box.firstChild, intro, el("p", { class: "message" }, "No browser connected."));
      return;
    }
    const ul = el("ul", { class: "plain-list" });
    for (const c of list) {
      const off = el("button", { type: "button", class: "link-button" }, "Disconnect");
      off.addEventListener("click", async () => {
        await api.revoke(c.id).catch((err) => announce(err.message));
        announce(`${c.label} disconnected.`);
        render();
      });
      const used = new Date(c.lastUsedAt).toLocaleDateString();
      ul.append(el("li", {}, c.label, el("span", { class: "card-meta" }, ` · last used ${used}`), " ", off));
    }
    box.replaceChildren(box.firstChild, intro, ul);
  };
  render();
  return box;
}
