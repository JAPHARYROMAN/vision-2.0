// The Viewing Shell (spec Pillar 4, Section 9; BUILD-PLAN Phase 3).
//
// It plays verified HTTPS embeds in a sandboxed iframe and puts every control
// outside the frame: a cross-origin player cannot be restyled or stripped
// (BUILD-PLAN A1), and keyboard focus inside an iframe belongs to the iframe.
// Shortcuts therefore work whenever focus is outside the player, and visible
// buttons cover everything for keyboard and pointer users alike.

import { adapterFor } from "./adapters.js";

// "allow-fullscreen" (spec Section 9) is not a sandbox token; fullscreen is
// granted by the allow="fullscreen" permission below.
const SANDBOX = "allow-scripts allow-same-origin allow-presentation";
const ALLOW = "fullscreen; picture-in-picture; encrypted-media";

function el(tag, attrs, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") node.className = v;
    else if (k.startsWith("on")) node.addEventListener(k.slice(2), v);
    else node.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children) {
    if (c !== null && c !== undefined) node.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return node;
}

export class Shell {
  constructor(root, queue, announce) {
    this.root = root;
    this.queue = queue;
    this.announce = announce;
    this.item = null;
    this.adapter = null;
    this.frame = null;
    this.time = 0;
    this.playing = false;
    this.returnFocus = null;
    // extras(item, currentTime) may return a node shown under the controls
    // (the workspace's "Add note").
    this.extras = null;
    this.onMessage = this.onMessage.bind(this);
    this.onKey = this.onKey.bind(this);
    window.addEventListener("message", this.onMessage);
    document.addEventListener("keydown", this.onKey);
  }

  get isOpen() { return this.item !== null; }

  // open plays a queue item inline. start is in seconds.
  // alternatives lists other inline routes of the same work for "Switch source".
  open(item, { start = 0, opener = document.activeElement, alternatives = [] } = {}) {
    const adapter = adapterFor(item.embedUrl, item.seek);
    if (!adapter) return false;
    this.close({ restoreFocus: false });
    this.item = item;
    this.alternatives = alternatives.filter((a) => a && a.embedUrl && adapterFor(a.embedUrl, a.seek));
    this.adapter = adapter;
    this.time = start;
    this.playing = false;
    this.returnFocus = opener instanceof HTMLElement ? opener : null;
    this.render(start);
    this.announce(`Playing ${item.title} from ${item.domain}.`);
    this.heading.focus();
    return true;
  }

  close({ restoreFocus = true } = {}) {
    if (!this.item) return;
    this.item = null;
    this.adapter = null;
    this.frame = null;
    this.root.replaceChildren(); // removing the iframe stops playback
    this.root.hidden = true;
    document.body.classList.remove("theater");
    if (restoreFocus && this.returnFocus && document.contains(this.returnFocus)) this.returnFocus.focus();
    this.returnFocus = null;
  }

  render(start) {
    const { item, adapter } = this;
    this.heading = el("h2", { id: "shell-title", tabindex: "-1" }, item.title);
    this.frame = el("iframe", {
      class: "shell-frame",
      title: `Player: ${item.title}`,
      src: adapter.src(item.embedUrl, start),
      sandbox: SANDBOX,
      allow: ALLOW,
      referrerpolicy: "strict-origin-when-cross-origin",
    });
    this.frame.addEventListener("load", () => {
      if (this.adapter && this.adapter.controllable) this.adapter.handshake((m) => this.send(m));
    });

    const btn = (label, onclick, attrs = {}) => el("button", { type: "button", onclick, ...attrs }, label);
    this.playBtn = adapter.controllable ? btn("Play", () => this.toggle(), { "aria-describedby": "shell-help" }) : null;

    const host = el("a", { class: "shell-host", href: item.url, target: "_blank", rel: "noopener noreferrer" },
      `Open on ${item.domain}`);
    const idx = this.queue.current;
    const nextIdx = this.queue.next();
    const prevIdx = this.queue.prev();

    const controls = el("div", { class: "shell-controls", role: "group", "aria-label": "Player controls" },
      this.playBtn,
      adapter.canSeek ? btn("Back 10 s", () => this.seekBy(-10)) : null,
      adapter.canSeek ? btn("Forward 10 s", () => this.seekBy(10)) : null,
      prevIdx >= 0 ? btn("Previous", () => this.playIndex(prevIdx)) : null,
      nextIdx >= 0 ? btn("Next", () => this.playIndex(nextIdx)) : null,
      btn("Theater", () => this.toggleTheater(), { "aria-pressed": String(document.body.classList.contains("theater")) }),
      host,
      btn("Close player", () => this.close(), { class: "shell-close" }),
    );

    const help = el("p", { id: "shell-help", class: "shell-help" },
      adapter.controllable
        ? "Shortcuts when focus is outside the player: K play or pause, J and L back or forward 10 seconds, T theater, N next, Escape close."
        : `${adapter.name} controls are inside the player. Shortcuts when focus is outside it: T theater, N next, Escape close.`);

    this.root.replaceChildren(
      el("div", { class: "shell-head" },
        this.heading,
        el("p", { class: "shell-route" }, `Playing here from ${item.domain} · sandboxed player`,
          idx >= 0 ? ` · ${idx + 1} of ${this.queue.items.length} in queue` : "")),
      el("div", { class: "shell-stage" }, this.frame),
      // Lets keyboard users move past the player instead of tabbing into it.
      el("a", { class: "skip-player", href: "#shell-controls-anchor" }, "Skip past player"),
      el("span", { id: "shell-controls-anchor", tabindex: "-1" }),
      controls,
      this.switcher(),
      this.extras ? this.extras(item, () => this.time) : null,
      help,
    );
    this.root.hidden = false;
  }

  // switcher offers the work's other playable sources (mirrors, editions,
  // dubs), continuing from the current time where the new player can seek.
  switcher() {
    const others = (this.alternatives || []).filter((a) => a.embedUrl !== this.item.embedUrl);
    if (!others.length) return null;
    const sel = el("select", { id: "shell-source", "aria-label": "Switch source" },
      el("option", { value: "" }, `Playing from ${this.item.domain}${this.item.label ? " · " + this.item.label : ""}`),
      ...others.map((a, i) => el("option", { value: String(i) }, `Switch to ${a.domain}${a.label ? " · " + a.label : ""}`)));
    sel.addEventListener("change", () => {
      const next = others[Number(sel.value)];
      if (!next) return;
      const at = Math.floor(this.time);
      const all = this.alternatives;
      this.open(next, { start: at, opener: this.returnFocus, alternatives: all });
      this.announce(`Switched to ${next.domain}${at ? ` at ${Math.floor(at / 60)}:${String(at % 60).padStart(2, "0")}` : ""}.`);
    });
    return el("div", { class: "shell-switch" }, el("label", { for: "shell-source", class: "visually-hidden" }, "Switch source"), sel);
  }

  send(message) {
    if (!this.frame || !this.frame.contentWindow || !this.adapter) return;
    // Exact origin, never "*": a navigated-away frame cannot receive commands.
    this.frame.contentWindow.postMessage(message, this.adapter.origin(this.item.embedUrl));
  }

  onMessage(e) {
    if (!this.frame || !this.adapter || !this.adapter.controllable) return;
    if (e.source !== this.frame.contentWindow) return;
    if (e.origin !== this.adapter.origin(this.item.embedUrl)) return;
    const update = this.adapter.parse(e.data);
    if (!update) return;
    if (typeof update.time === "number") this.time = update.time;
    if (typeof update.playing === "boolean") {
      this.playing = update.playing;
      if (this.playBtn) this.playBtn.textContent = this.playing ? "Pause" : "Play";
    }
  }

  toggle() {
    if (!this.adapter || !this.adapter.controllable) return;
    this.adapter.command((m) => this.send(m), this.playing ? "pause" : "play");
    this.playing = !this.playing;
    if (this.playBtn) this.playBtn.textContent = this.playing ? "Pause" : "Play";
  }

  seekBy(delta) {
    if (!this.adapter || !this.adapter.canSeek) return;
    const target = Math.max(0, this.time + delta);
    this.time = target;
    if (this.adapter.controllable) {
      this.adapter.command((m) => this.send(m), "seek", target);
    } else {
      this.frame.src = this.adapter.src(this.item.embedUrl, target); // reload at the new start
    }
    this.announce(`${delta < 0 ? "Back" : "Forward"} to ${Math.floor(target / 60)}:${String(Math.floor(target % 60)).padStart(2, "0")}.`);
  }

  toggleTheater() {
    const on = document.body.classList.toggle("theater");
    const b = [...this.root.querySelectorAll("button")].find((x) => x.textContent === "Theater");
    if (b) b.setAttribute("aria-pressed", String(on));
  }

  // playIndex plays a queue item: inline when it has a verified embed,
  // otherwise it is opened on its host (a user-initiated handoff).
  playIndex(index) {
    const item = this.queue.items[index];
    if (!item) return;
    this.queue.setCurrent(index);
    if (item.embedUrl) {
      this.open(item, { opener: this.returnFocus });
    } else {
      this.close();
      window.open(item.url, "_blank", "noopener,noreferrer");
      this.announce(`Opened ${item.title} on ${item.domain} in a new tab. Your queue position is kept.`);
    }
  }

  onKey(e) {
    if (!this.isOpen || e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey) return;
    const t = e.target;
    if (t instanceof HTMLElement && (t.isContentEditable || ["INPUT", "TEXTAREA", "SELECT"].includes(t.tagName))) return;
    const key = e.key.toLowerCase();
    const handled = {
      escape: () => this.close(),
      k: () => this.toggle(),
      j: () => this.seekBy(-10),
      l: () => this.seekBy(10),
      t: () => this.toggleTheater(),
      n: () => { const i = this.queue.next(); if (i >= 0) this.playIndex(i); },
    }[key];
    if (handled) {
      e.preventDefault();
      handled();
    }
  }
}
