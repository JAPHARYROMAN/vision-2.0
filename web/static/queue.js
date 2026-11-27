// Watch queue, kept in localStorage until accounts arrive in Phase 5. It holds
// both inline ("Play here") and hand-off ("Open on host") items, so the user's
// place survives visits to other sites.

const KEY = "vision.queue.v1";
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

// Stored data is untrusted input on read: keep only well-formed items.
function valid(it) {
  const httpsURL = (u) => typeof u === "string" && /^https:\/\//.test(u);
  return it && typeof it.key === "string" && typeof it.title === "string" && typeof it.domain === "string" &&
    (httpsURL(it.url) || /^http:\/\//.test(it.url)) && (it.embedUrl === undefined || it.embedUrl === "" || httpsURL(it.embedUrl));
}

export class Queue extends EventTarget {
  constructor() {
    super();
    this.state = load();
    // Keep tabs in sync.
    window.addEventListener("storage", (e) => {
      if (e.key === KEY) {
        this.state = load();
        this.dispatchEvent(new Event("change"));
      }
    });
  }

  get items() { return this.state.items; }
  get current() { return this.state.current; }

  save() {
    localStorage.setItem(KEY, JSON.stringify(this.state));
    this.dispatchEvent(new Event("change"));
  }

  has(key) { return this.state.items.some((i) => i.key === key); }

  // add appends an item unless it is already queued; returns its index.
  add(item) {
    const i = this.state.items.findIndex((x) => x.key === item.key);
    if (i >= 0) return i;
    if (this.state.items.length >= MAX) this.state.items.shift();
    this.state.items.push(item);
    this.save();
    return this.state.items.length - 1;
  }

  remove(index) {
    if (index < 0 || index >= this.state.items.length) return;
    this.state.items.splice(index, 1);
    if (this.state.current > index) this.state.current--;
    else if (this.state.current === index) this.state.current = -1;
    this.save();
  }

  setCurrent(index) {
    this.state.current = index >= 0 && index < this.state.items.length ? index : -1;
    this.save();
  }

  next() { return this.state.current + 1 < this.state.items.length ? this.state.current + 1 : -1; }
  prev() { return this.state.current > 0 ? this.state.current - 1 : -1; }

  clear() {
    this.state = { items: [], current: -1 };
    this.save();
  }
}
