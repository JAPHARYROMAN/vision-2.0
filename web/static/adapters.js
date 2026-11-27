// Player adapters (BUILD-PLAN A1, A5). An adapter builds the embed URL for a
// start time and, where the host documents a simple postMessage protocol,
// controls the player. The shell never reads or alters the player's contents;
// cross-origin frames are isolated by the browser.
//
// Security: messages are sent only to the adapter's exact origin (never "*"),
// and accepted only from that origin AND from the shell's own iframe window.

function withParams(rawURL, params) {
  const u = new URL(rawURL);
  for (const [k, v] of Object.entries(params)) {
    if (v === null || v === undefined) u.searchParams.delete(k);
    else u.searchParams.set(k, String(v));
  }
  return u.href;
}

function seconds(n) {
  return Math.max(0, Math.floor(Number(n) || 0));
}

// ---------- YouTube (IFrame API over raw postMessage) ----------

const youtube = {
  name: "YouTube",
  match: (u) => /^https:\/\/(www\.)?youtube(-nocookie)?\.com\/embed\//.test(u),
  controllable: true,
  src(embedURL, start) {
    return withParams(embedURL, {
      enablejsapi: 1,
      origin: location.origin,
      playsinline: 1,
      rel: 0,
      start: start > 0 ? seconds(start) : null,
    });
  },
  origin: (embedURL) => new URL(embedURL).origin,
  // Commands follow the IFrame API's postMessage wire format.
  command(send, cmd, arg) {
    const call = { play: ["playVideo", []], pause: ["pauseVideo", []], seek: ["seekTo", [seconds(arg), true]] }[cmd];
    if (call) send(JSON.stringify({ event: "command", func: call[0], args: call[1] }));
  },
  handshake(send) {
    send(JSON.stringify({ event: "listening", id: "vision-shell", channel: "widget" }));
  },
  // Returns {time, playing} updates from player messages.
  parse(data) {
    let msg;
    try { msg = typeof data === "string" ? JSON.parse(data) : data; } catch { return null; }
    if (!msg || msg.event !== "infoDelivery" || !msg.info) return null;
    const out = {};
    if (typeof msg.info.currentTime === "number") out.time = msg.info.currentTime;
    if (typeof msg.info.playerState === "number") out.playing = msg.info.playerState === 1;
    return out;
  },
};

// ---------- Vimeo (player.js postMessage protocol) ----------

const vimeo = {
  name: "Vimeo",
  match: (u) => /^https:\/\/player\.vimeo\.com\/video\/\d+/.test(u),
  controllable: true,
  src(embedURL, start) {
    const u = new URL(embedURL);
    u.hash = start > 0 ? `t=${seconds(start)}s` : "";
    return u.href;
  },
  origin: () => "https://player.vimeo.com",
  command(send, cmd, arg) {
    const msg = { play: { method: "play" }, pause: { method: "pause" }, seek: { method: "setCurrentTime", value: seconds(arg) } }[cmd];
    if (msg) send(JSON.stringify(msg));
  },
  handshake(send) {
    for (const ev of ["timeupdate", "play", "pause"]) send(JSON.stringify({ method: "addEventListener", value: ev }));
  },
  parse(data) {
    let msg;
    try { msg = typeof data === "string" ? JSON.parse(data) : data; } catch { return null; }
    if (!msg || typeof msg.event !== "string") return null;
    if (msg.event === "timeupdate" && msg.data && typeof msg.data.seconds === "number") return { time: msg.data.seconds };
    if (msg.event === "play") return { playing: true };
    if (msg.event === "pause") return { playing: false };
    return null;
  },
};

// ---------- start-time only (PeerTube, Internet Archive, others) ----------

function startParamAdapter(name, match, param) {
  return {
    name,
    match,
    controllable: false,
    src: (embedURL, start) => withParams(embedURL, { [param]: start > 0 ? seconds(start) : null }),
    origin: (embedURL) => new URL(embedURL).origin,
  };
}

const peertube = startParamAdapter("PeerTube", (u) => /^https:\/\/[^/]+\/videos\/embed\//.test(u), "start");
const archive = startParamAdapter("Internet Archive", (u) => /^https:\/\/archive\.org\/embed\//.test(u), "start");

const generic = {
  name: "Player",
  match: () => true,
  controllable: false,
  src: (embedURL) => embedURL,
  origin: (embedURL) => new URL(embedURL).origin,
};

const adapters = [youtube, vimeo, peertube, archive];

// adapterFor picks the adapter for an embed URL. Only HTTPS embeds are accepted.
export function adapterFor(embedURL, seekCapability) {
  let u;
  try { u = new URL(embedURL); } catch { return null; }
  if (u.protocol !== "https:") return null;
  const a = adapters.find((x) => x.match(u.href)) || generic;
  // Seeking by URL needs a host that honours the parameter.
  const canSeekByURL = a === generic ? false : seekCapability === "URL_PARAM" || a.controllable;
  return { ...a, canSeek: a.controllable || canSeekByURL };
}
