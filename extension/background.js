// VISION companion background worker: the "Where to watch" context menu and
// the account connection hand-over (ADR 0010). It has no content scripts and
// reads no pages on its own; everything starts from a user action.

import { settings } from "./shared.js";

const MENU_ID = "vision-lookup";
const PENDING_TTL_MS = 10 * 60 * 1000;
const TOKEN_RE = /^vct_[A-Za-z0-9_-]{20,96}$/;

chrome.runtime.onInstalled.addListener(() => {
  chrome.contextMenus.create({ id: MENU_ID, title: "Where to watch “%s” on VISION", contexts: ["selection"] });
});

// Only the highlighted text leaves the page.
chrome.contextMenus.onClicked.addListener((info) => {
  if (info.menuItemId !== MENU_ID) return;
  const q = String(info.selectionText || "").replace(/\s+/g, " ").trim().slice(0, 200);
  if (!q) return;
  chrome.windows.create({ url: chrome.runtime.getURL(`lookup.html?q=${encodeURIComponent(q)}`), type: "popup", width: 460, height: 660 });
});

chrome.runtime.onMessage.addListener((msg, sender, reply) => {
  if (msg?.type === "start-connect" && sender.id === chrome.runtime.id && !sender.tab) {
    startConnect().then(reply, (e) => reply({ error: e.message }));
    return true;
  }
  if (msg?.type === "companion-token") {
    receiveToken(msg, sender).then(reply, () => reply({ ok: false }));
    return true;
  }
  return false;
});

function randomState() {
  const b = new Uint8Array(24);
  crypto.getRandomValues(b);
  return btoa(String.fromCharCode(...b)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

// startConnect opens VISION's connect page in a new tab and remembers which
// tab and state to expect the token from.
async function startConnect() {
  const { server } = await settings();
  const state = randomState();
  const tab = await chrome.tabs.create({ url: `${server}/#/companion/connect/${state}` });
  await chrome.storage.session.set({ pending: { state, tabId: tab.id, server, at: Date.now() } });
  return { ok: true };
}

async function pending() {
  const { pending: p } = await chrome.storage.session.get("pending");
  if (p && Date.now() - p.at > PENDING_TTL_MS) {
    await chrome.storage.session.remove("pending");
    return null;
  }
  return p || null;
}

function sameOrigin(url, origin) {
  try {
    return new URL(url).origin === origin;
  } catch {
    return false;
  }
}

// When the connect tab has loaded a VISION page (again after signing in),
// listen there for the token the page posts to itself.
chrome.tabs.onUpdated.addListener(async (tabId, change, tab) => {
  if (change.status !== "complete") return;
  const p = await pending();
  if (!p || p.tabId !== tabId || !sameOrigin(tab.url, p.server)) return;
  try {
    await chrome.scripting.executeScript({ target: { tabId }, func: listenForToken, args: [p.state] });
  } catch {
    // No host permission yet: the popup and options page ask for it first.
  }
});

chrome.tabs.onRemoved.addListener(async (tabId) => {
  const p = await pending();
  if (p && p.tabId === tabId) await chrome.storage.session.remove("pending");
});

// listenForToken runs in the connect page's isolated world.
function listenForToken(state) {
  if (window.__visionCompanionListening) return;
  window.__visionCompanionListening = true;
  window.addEventListener("message", async (e) => {
    if (e.source !== window || e.origin !== location.origin) return;
    const d = e.data;
    if (!d || d.type !== "vision-companion-token" || d.state !== state || typeof d.token !== "string") return;
    const res = await chrome.runtime.sendMessage({ type: "companion-token", state, token: d.token, label: String(d.label || "") });
    if (res && res.ok) window.postMessage({ type: "vision-companion-ack", state }, location.origin);
  });
}

async function receiveToken(msg, sender) {
  const p = await pending();
  if (!p || msg.state !== p.state || sender.tab?.id !== p.tabId || !sameOrigin(sender.url, p.server)) return { ok: false };
  if (!TOKEN_RE.test(msg.token)) return { ok: false };
  await chrome.storage.local.set({ server: p.server, token: msg.token, label: msg.label.slice(0, 80) });
  await chrome.storage.session.remove("pending");
  return { ok: true };
}
