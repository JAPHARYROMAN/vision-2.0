// Watch queue. Signed out, it lives in localStorage. Signed in, it is the
// account's queue on the server (Phase 5), and anything queued in this
// browser beforehand is moved into it. It holds both inline ("Play here") and
// hand-off ("Open on host") items, so the user's place survives visits to
// other sites.

const KEY = "vision.queue.v1";
const CURRENT_KEY = "vision.queue.current";
const MAX = 200;

function load() {
  try {
    const raw = JSON.parse(localStorage.getItem(KEY) || "null");
    if (raw && Array.isArray(raw.items)) {
      return { items: raw.items.filter(valid).slice(0, MAX), current: Number.isInteger(raw.current) ? raw.current : -1 };
    }
  } catch {}
  return { items: [], current: -1 };
}

// Stored and server data is untrusted input on read: keep only well-formed items.
function valid(it) {
  const httpsURL = (u) => typeof u === "string" && /^https:\/\//.test(u);
  return it && typeof it.key === "string" && typeof it.title === "string" && typeof it.domain === "string" &&
    (httpsURL(it.url) || /^http:\/\//.test(it.url)) && (it.embedUrl === undefined || it.embedUrl === "" || httpsURL(it.embedUrl));
}

// fromServer maps a workspace item (with its re-resolved live route) to the
// shape the shell plays.
export function fromServer(it) {
  const live = it.live || {};
  const url = live.pageUrl || it.pageUrl;
  const embed = typeof live.embedUrl === "string" && live.embedUrl.startsWith("https://") ? live.embedUrl : "";
  return {
    id: it.id,
    key: embed || url,
    title: it.title,
    domain: live.domain || it.domain,
    url,
    embedUrl: embed,
    seek: live.seekCapability || "NONE",
    workId: it.workId || "",
    startMs: it.startMs,
    savedUrl: it.pageUrl,
    replaced: !!live.replaced,
    dead: !!live.dead,
    blocked: !!live.blocked,
  };
}

export class Queue extends EventTarget {
  constructor() {
    super();
    this.remote = null;
    this.state = load();
    // Keep tabs in sync (signed-out mode).
    window.addEventListener("storage", (e) => {
      if (e.key === KEY && !this.remote) {
        this.state = load();
        this.dispatchEvent(new Event("change"));
      }
    });
  }

  get items() { return this.state.items; }
  get current() { return this.state.current; }
  get signedIn() { return this.remote !== null; }

  // useRemote switches to the account's queue. api has list(), add(item),
  // remove(id) and order(ids). Items queued in this browser are moved over.
  async useRemote(api) {
    const local = load().items;
    this.remote = api;
    for (const it of local) {
      try { await api.add(it); } catch {}
    }
    if (local.length) localStorage.removeItem(KEY);
    await this.refresh();
    return local.length;
  }

  async refresh() {
    if (!this.remote) return;
    const items = (await this.remote.list()).map(fromServer).filter(valid);
    const currentKey = sessionStorage.getItem(CURRENT_KEY);
    this.state = { items, current: items.findIndex((i) => i.key === currentKey) };
    this.dispatchEvent(new Event("change"));
  }

  save() {
    if (this.remote) {
      const cur = this.state.items[this.state.current];
      if (cur) sessionStorage.setItem(CURRENT_KEY, cur.key);
      else sessionStorage.removeItem(CURRENT_KEY);
    } else {
      localStorage.setItem(KEY, JSON.stringify(this.state));
    }
    this.dispatchEvent(new Event("change"));
  }

  // sync runs a server call, then reloads the queue; failures are reported
  // through an "error" event and the server's state wins.
  sync(call) {
    call().catch((err) => this.dispatchEvent(new CustomEvent("error", { detail: err })))
      .finally(() => this.refresh().catch(() => {}));
  }

  has(key) { return this.state.items.some((i) => i.key === key); }

  // add appends an item unless it is already queued; returns its index.
  add(item) {
    const i = this.state.items.findIndex((x) => x.key === item.key);
    if (i >= 0) return i;
    if (this.state.items.length >= MAX) this.state.items.shift();
    this.state.items.push(item);
    this.save();
    if (this.remote) this.sync(() => this.remote.add(item));
    return this.state.items.length - 1;
  }

  remove(index) {
    if (index < 0 || index >= this.state.items.length) return;
    const [gone] = this.state.items.splice(index, 1);
    if (this.state.current > index) this.state.current--;
    else if (this.state.current === index) this.state.current = -1;
    this.save();
    if (this.remote && gone.id) this.sync(() => this.remote.remove(gone.id));
  }

  setCurrent(index) {
    this.state.current = index >= 0 && index < this.state.items.length ? index : -1;
    this.save();
  }

  next() { return this.state.current + 1 < this.state.items.length ? this.state.current + 1 : -1; }
  prev() { return this.state.current > 0 ? this.state.current - 1 : -1; }

  clear() {
    const ids = this.state.items.map((i) => i.id).filter(Boolean);
    this.state = { items: [], current: -1 };
    this.save();
    if (this.remote) this.sync(async () => { for (const id of ids) await this.remote.remove(id); });
  }
}
