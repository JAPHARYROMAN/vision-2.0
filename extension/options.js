import { settings, validServer, hasPermission, requestPermission, api } from "./shared.js";

const $ = (id) => document.getElementById(id);

async function load() {
  const s = await settings();
  $("server").value = s.server;
  $("region").value = s.region;
  await renderAccount();
}

async function renderAccount() {
  const s = await settings();
  const connect = $("connect"), disconnect = $("disconnect"), status = $("account-status");
  if (!(await hasPermission(s.server))) {
    status.textContent = `Not allowed to reach ${s.server} yet. Save the server address to grant access.`;
    connect.hidden = false;
    disconnect.hidden = true;
    return;
  }
  if (!s.token) {
    status.textContent = "Not connected. Without an account, “Where to watch” and in-video search still work.";
    connect.hidden = false;
    disconnect.hidden = true;
    return;
  }
  try {
    const me = await api("/api/v1/me");
    if (!me.signedIn) throw new Error("revoked");
    status.textContent = `Connected as ${me.profile?.displayName || "your account"} (${s.label || "this browser"}).`;
    connect.hidden = true;
    disconnect.hidden = false;
  } catch (err) {
    status.textContent = err.status === 0 ? err.message : "The connection was revoked. Connect again.";
    connect.hidden = false;
    disconnect.hidden = true;
  }
}

$("server-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const server = validServer($("server").value);
  const region = $("region").value.trim().toUpperCase();
  const out = $("server-status");
  if (!server) {
    out.textContent = "Enter an https address, or http://127.0.0.1:<port> for VISION on this computer.";
    return;
  }
  const before = await settings();
  if (!(await requestPermission(server))) {
    out.textContent = "Permission was not granted, so the companion cannot reach that server.";
    return;
  }
  const next = { server };
  if (/^[A-Z]{2}$/.test(region)) next.region = region;
  await chrome.storage.local.set(next);
  // A token belongs to one server.
  if (before.server !== server) await chrome.storage.local.remove(["token", "label"]);
  out.textContent = "Saved.";
  renderAccount();
});

$("connect").addEventListener("click", async () => {
  const s = await settings();
  if (!(await hasPermission(s.server)) && !(await requestPermission(s.server))) return;
  const r = await chrome.runtime.sendMessage({ type: "start-connect" });
  if (r?.error) $("account-status").textContent = r.error;
});

$("disconnect").addEventListener("click", async () => {
  try {
    await api("/api/v1/me/companions/current", { method: "DELETE", body: {} });
  } catch {
    // Already revoked or unreachable: forget it locally either way.
  }
  await chrome.storage.local.remove(["token", "label"]);
  renderAccount();
});

chrome.storage.onChanged.addListener((changes, area) => {
  if (area === "local" && ("token" in changes)) renderAccount();
});

load();
