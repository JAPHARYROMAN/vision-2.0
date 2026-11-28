// The toolbar popup: what VISION knows about the video in the current tab,
// search inside it, queue it, clip a note, and block or unblock its site.
// The tab's address is read only because the user opened the popup
// (activeTab), and only that address is sent to VISION.

import { settings, api, hasPermission, requestPermission, el, safeURL, timecode, snippet } from "./shared.js";

const main = document.getElementById("main");
const accountNode = document.getElementById("account");
document.getElementById("options").addEventListener("click", (e) => {
  e.preventDefault();
  chrome.runtime.openOptionsPage();
});

let tab = null;
let me = null; // /api/v1/me when connected

function status(text, kind = "") {
  return el("p", { class: `status ${kind}`.trim(), role: "status" }, text);
}

function setMain(...nodes) {
  main.replaceChildren(...nodes);
}

// ---------- page helpers (run in the current tab, only on request) ----------

function readVideoTime() {
  const v = [...document.querySelectorAll("video")].find((x) => x.duration > 0) || document.querySelector("video");
  return v ? Math.floor(v.currentTime * 1000) : -1;
}

function seekVideo(sec) {
  const v = [...document.querySelectorAll("video")].find((x) => x.duration > 0);
  if (!v) return false;
  v.currentTime = sec;
  v.play?.().catch(() => {});
  return true;
}

async function inTab(func, args = []) {
  try {
    const [r] = await chrome.scripting.executeScript({ target: { tabId: tab.id }, func, args });
    return r?.result;
  } catch {
    return undefined;
  }
}

// ---------- start ----------

async function start() {
  const s = await settings();
  [tab] = await chrome.tabs.query({ active: true, currentWindow: true });

  if (!(await hasPermission(s.server))) {
    const allow = el("button", { type: "button" }, `Allow VISION at ${s.server}`);
    allow.addEventListener("click", async () => {
      if (await requestPermission(s.server)) start();
    });
    setMain(el("p", {}, "The companion needs permission to talk to your VISION server."), allow,
      el("p", { class: "muted" }, "Change the server address in Settings."));
    return;
  }

  me = null;
  if (s.token) {
    try {
      me = await api("/api/v1/me");
      if (!me.signedIn) me = null;
    } catch {
      me = null;
    }
  }
  renderAccount(s);

  const url = tab?.url ? safeURL(tab.url) : null;
  if (!url) {
    setMain(el("p", { class: "muted" }, "Open a video page, or highlight a title on any page and choose “Where to watch” from the right-click menu."));
    return;
  }
  setMain(status("Checking this page…"));
  let info;
  try {
    info = await api(`/api/v1/pages/lookup?url=${encodeURIComponent(url)}`);
  } catch (err) {
    setMain(status(err.message, "error"));
    return;
  }
  renderPage(s, url, info);
}

function renderAccount(s) {
  if (me) {
    accountNode.textContent = me.profile?.displayName || s.label || "Connected";
    return;
  }
  const connect = el("button", { type: "button", class: "link" }, "Connect account");
  connect.addEventListener("click", async () => {
    const r = await chrome.runtime.sendMessage({ type: "start-connect" });
    if (r?.error) accountNode.textContent = r.error;
    else window.close();
  });
  accountNode.replaceChildren(connect);
}

// ---------- the current page ----------

function renderPage(s, url, info) {
  const parts = [];
  const r = info.route;
  if (info.blocked) parts.push(status(info.reason || "This site is blocked in your rules.", "warn"));
  if (r) {
    parts.push(el("h1", {}, r.title), el("p", { class: "muted" }, `${r.domain} · in the VISION index${r.alive ? "" : " (marked unavailable)"}`));
    const open = el("a", { href: `${s.server}/#/work/${encodeURIComponent(r.workId)}`, target: "_blank", rel: "noopener" }, "Other places to watch it");
    parts.push(el("p", {}, open));
  } else {
    parts.push(el("h1", {}, tab.title || info.domain), el("p", { class: "muted" }, `${info.domain} · not in the VISION index`));
  }

  if (r && r.captionCues > 0) parts.push(searchBox(r));
  else if (r) parts.push(el("p", { class: "muted" }, "No captions are indexed for this video, so it cannot be searched inside."));

  if (me) {
    parts.push(actions(url, info));
  } else {
    parts.push(el("p", { class: "muted" }, "Connect your account to queue this video, clip notes and block sites."));
  }
  setMain(...parts);
}

function searchBox(route) {
  const input = el("input", { type: "search", id: "q", placeholder: "Something said in this video", maxlength: 300, "aria-label": "Search inside this video" });
  const results = el("ol", { class: "moments" });
  const form = el("form", { class: "search" }, input, el("button", { type: "submit" }, "Search"));
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const q = input.value.trim();
    if (!q) return;
    results.replaceChildren(el("li", { class: "muted" }, "Searching…"));
    let data;
    try {
      data = await api(`/api/v1/moments?route=${encodeURIComponent(route.routeId)}&q=${encodeURIComponent(q)}&limit=15`);
    } catch (err) {
      results.replaceChildren(el("li", { class: "error" }, err.message));
      return;
    }
    const hits = [...data.results].sort((a, b) => a.startMs - b.startMs);
    if (!hits.length) {
      results.replaceChildren(el("li", { class: "muted" }, "Nothing found in this video's captions."));
      return;
    }
    results.replaceChildren(...hits.map((h) => {
      const jump = el("button", { type: "button", class: "moment" }, el("span", { class: "time" }, timecode(h.startMs)), " ", snippet(h.snippet));
      jump.addEventListener("click", async () => {
        const ok = await inTab(seekVideo, [Math.floor(h.startMs / 1000)]);
        if (!ok) {
          const link = safeURL(h.deepLink);
          if (link) chrome.tabs.update(tab.id, { url: link });
        }
      });
      return el("li", {}, jump);
    }));
  });
  queueMicrotask(() => input.focus());
  return el("section", {}, el("h2", {}, "Search inside this video"), form, results);
}

function actions(url, info) {
  const r = info.route;
  const out = el("section", {});
  const note = el("textarea", { id: "note", rows: 3, maxlength: 10000, placeholder: "Your note", "aria-label": "Note" });
  const noteBtn = el("button", { type: "button" }, "Clip note at current time");
  const queueBtn = el("button", { type: "button", class: "secondary" }, "Add to queue");
  const msg = el("p", { class: "status", role: "status" });
  const target = () => (r ? { routeId: r.routeId } : { pageUrl: url, title: (tab.title || info.domain).slice(0, 300) });

  noteBtn.addEventListener("click", async () => {
    const body = note.value.trim();
    if (!body) {
      msg.textContent = "Write a note first.";
      return;
    }
    const ms = await inTab(readVideoTime);
    const t = target();
    if (Number.isInteger(ms) && ms >= 0) t.startMs = ms;
    try {
      await api("/api/v1/notes", { method: "POST", body: { ...t, body } });
      note.value = "";
      msg.textContent = t.startMs !== undefined ? `Note saved at ${timecode(t.startMs)}.` : "Note saved (no playing video found, so without a time).";
    } catch (err) {
      msg.textContent = err.message;
    }
  });
  queueBtn.addEventListener("click", async () => {
    try {
      await api("/api/v1/collections/queue/items", { method: "POST", body: target() });
      msg.textContent = "Added to your queue.";
    } catch (err) {
      msg.textContent = err.message;
    }
  });

  out.append(el("h2", {}, "Your workspace"), note, el("div", { class: "row" }, noteBtn, queueBtn), blockControl(info, msg), msg);
  return out;
}

function blockControl(info, msg) {
  const rules = me.profile?.rules || {};
  const domain = info.domain;
  const listed = (rules.blockDomains || []).includes(domain);
  if (info.blocked && !listed && info.reason && !info.reason.includes("creator")) {
    return el("p", { class: "muted" }, `Blocked through a parent domain in your rules; change it on the VISION website.`);
  }
  const btn = el("button", { type: "button", class: "secondary" }, listed ? `Unblock ${domain}` : `Block ${domain}`);
  btn.addEventListener("click", async () => {
    const list = new Set(rules.blockDomains || []);
    if (listed) list.delete(domain);
    else list.add(domain);
    try {
      await api("/api/v1/me/rules", { method: "PUT", body: { ...rules, blockDomains: [...list] } });
      msg.textContent = listed ? `${domain} unblocked.` : `${domain} blocked: VISION will no longer show videos from it.`;
      start();
    } catch (err) {
      msg.textContent = err.message;
    }
  });
  return el("div", { class: "row" }, btn);
}

start();
