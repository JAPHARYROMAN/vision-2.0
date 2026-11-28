// Accounts and the personal workspace (Phase 5): sign-in state, saved rules,
// saved topics, collections, timestamped notes, export and account deletion.
// Like the rest of the app, server data is inserted as text, never as HTML.

import { el, safeURL, message, timecode, typeLabel } from "./ui.js";
import { fromServer } from "./queue.js";
import { companionsSection } from "./companion.js";

// ---------- API ----------

async function call(method, url, body) {
  const opts = { method, headers: { Accept: "application/json" }, credentials: "same-origin" };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(url, opts);
  if (res.status === 204) return null;
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    const err = new Error(data.error || `Request failed (${res.status})`);
    err.status = res.status;
    throw err;
  }
  return data;
}

export const api = {
  me: () => call("GET", "/api/v1/me"),
  saveRules: (r) => call("PUT", "/api/v1/me/rules", r),
  deleteAccount: () => call("DELETE", "/api/v1/me", { confirm: true }),
  logout: () => call("POST", "/auth/logout", {}),
  topics: () => call("GET", "/api/v1/topics").then((d) => d.topics),
  saveTopic: (t) => call("POST", "/api/v1/topics", t),
  deleteTopic: (id) => call("DELETE", `/api/v1/topics/${encodeURIComponent(id)}`),
  collections: () => call("GET", "/api/v1/collections").then((d) => d.collections),
  collection: (id) => call("GET", `/api/v1/collections/${encodeURIComponent(id)}`),
  createCollection: (name) => call("POST", "/api/v1/collections", { name }),
  deleteCollection: (id) => call("DELETE", `/api/v1/collections/${encodeURIComponent(id)}`),
  addItem: (id, target) => call("POST", `/api/v1/collections/${encodeURIComponent(id)}/items`, target),
  removeItem: (id, item) => call("DELETE", `/api/v1/collections/${encodeURIComponent(id)}/items/${encodeURIComponent(item)}`),
  order: (id, ids) => call("PUT", `/api/v1/collections/${encodeURIComponent(id)}/order`, { ids }),
  notes: (work) => call("GET", "/api/v1/notes" + (work ? `?work=${encodeURIComponent(work)}` : "")).then((d) => d.notes),
  createNote: (n) => call("POST", "/api/v1/notes", n),
  updateNote: (id, body) => call("PUT", `/api/v1/notes/${encodeURIComponent(id)}`, { body }),
  deleteNote: (id) => call("DELETE", `/api/v1/notes/${encodeURIComponent(id)}`),
};

// targetOf turns a queue/shell item into a workspace target.
export function targetOf(item, startMs) {
  const t = { pageUrl: item.url, title: item.title };
  if (item.workId) t.workId = item.workId;
  if (Number.isInteger(startMs) && startMs >= 0) t.startMs = startMs;
  return t;
}

// The queue's server backend.
export const remoteQueue = {
  list: () => api.collection("queue").then((c) => c.items || []),
  add: (item) => api.addItem("queue", targetOf(item, item.startMs)),
  remove: (id) => api.removeItem("queue", id),
  order: (ids) => api.order("queue", ids),
};

// ---------- account state ----------

export class Account extends EventTarget {
  constructor() {
    super();
    this.state = { signedIn: false, accounts: false };
  }
  get signedIn() { return this.state.signedIn; }
  get rules() { return (this.state.profile && this.state.profile.rules) || {}; }
  get name() { return (this.state.profile && this.state.profile.displayName) || "Your account"; }

  async load() {
    try {
      this.state = await api.me();
    } catch {
      this.state = { signedIn: false, accounts: false };
    }
    this.dispatchEvent(new Event("change"));
    return this.state;
  }
}

export function signInURL() {
  return `/auth/login?return=${encodeURIComponent("/" + (location.hash || "#/"))}`;
}

// renderAccountArea fills the header's account slot.
export function renderAccountArea(node, account, announce) {
  if (!account.state.accounts) {
    node.replaceChildren();
    return;
  }
  if (!account.signedIn) {
    node.replaceChildren(el("a", { class: "account-link", href: signInURL() }, "Sign in"));
    return;
  }
  const out = el("button", { type: "button", class: "account-out" }, "Sign out");
  out.addEventListener("click", async () => {
    await api.logout().catch(() => {});
    announce("Signed out.");
    location.assign("/");
  });
  node.replaceChildren(el("a", { class: "account-link", href: "#/me" }, "Workspace"),
    account.state.reviewer ? el("a", { class: "account-link", href: "#/review" }, "Review") : null, out);
}

// ---------- rules summary and fallback bands (search page) ----------

const TYPE_TEXT = { MOVIE: "films", SERIES: "series", EPISODE: "episodes", WEB_VIDEO: "web videos" };

export function rulesSummary(r) {
  const parts = [];
  if (r.blockDomains && r.blockDomains.length) parts.push(`${r.blockDomains.length} blocked site${r.blockDomains.length > 1 ? "s" : ""}`);
  if (r.blockCreators && r.blockCreators.length) parts.push(`${r.blockCreators.length} blocked creator${r.blockCreators.length > 1 ? "s" : ""}`);
  if (r.languages && r.languages.length) parts.push(`spoken in ${r.languages.join(", ")}`);
  if (r.types && r.types.length) parts.push(`only ${r.types.map((t) => TYPE_TEXT[t] || t).join(", ")}`);
  if (r.yearFrom || r.yearTo) parts.push(`years ${r.yearFrom || "any"} to ${r.yearTo || "any"}`);
  return parts.join(" · ");
}

// fallbackSection renders bands that each relax one named requirement.
export function fallbackSection(bands, renderResults) {
  const nodes = [];
  for (const b of bands || []) {
    if (!b.results || !b.results.length) continue;
    nodes.push(el("section", { class: "fallback" },
      el("h3", { class: "fallback-title" }, `If you relax one rule: ${b.label}`),
      el("p", { class: "fallback-note" }, "These do not meet all your rules. Your blocked sites and creators still apply."),
      renderResults(b.results)));
  }
  return nodes;
}

// ---------- notes on a title page ----------

export function notesPanel(account, workId, workTitle, announce) {
  const box = el("section", { class: "notes-panel", "aria-labelledby": "notes-h" }, el("h2", { id: "notes-h" }, "Your notes"));
  if (!account.signedIn) {
    if (account.state.accounts) box.append(el("p", { class: "message" }, el("a", { href: signInURL() }, "Sign in"), " to keep private, timestamped notes."));
    else return null;
    return box;
  }
  const list = el("ul", { class: "notes" });
  const refresh = async () => {
    const ns = await api.notes(workId).catch(() => []);
    list.replaceChildren(...ns.map((n) => noteItem(n, refresh, announce)));
    if (!ns.length) list.append(el("li", { class: "message" }, "No notes on this title yet. Add one from the player at the current time, or here."));
  };
  box.append(list, noteForm(async (body) => {
    await api.createNote({ workId, title: workTitle, pageUrl: undefined, body }).catch((e) => { throw e; });
    announce("Note saved.");
    refresh();
  }, "Note on this title"));
  refresh();
  return box;
}

function noteItem(n, refresh, announce) {
  const live = n.live || {};
  const where = live.blocked ? "On a site you blocked" : live.dead ? "No longer available anywhere VISION knows"
    : live.replaced && live.pageUrl ? `Original gone; now plays from ${live.domain}` : n.domain;
  const link = safeURL(live.pageUrl || n.pageUrl);
  const at = Number.isInteger(n.startMs) ? timecode(n.startMs) : null;
  const del = el("button", { type: "button", class: "link-button" }, "Delete");
  del.addEventListener("click", async () => {
    await api.deleteNote(n.id).catch(() => {});
    announce("Note deleted.");
    refresh();
  });
  return el("li", { class: "note" },
    el("div", { class: "note-head" },
      at ? el("span", { class: "moment-time" }, at) : null,
      link ? el("a", { href: link, target: "_blank", rel: "noopener noreferrer" }, n.title) : el("span", {}, n.title),
      el("span", { class: "card-meta" }, where)),
    el("p", { class: "note-body" }, n.body),
    del);
}

function noteForm(onSave, label) {
  const id = `nf-${Math.random().toString(36).slice(2, 8)}`;
  const ta = el("textarea", { id, rows: 3, maxlength: 10000, required: true });
  const status = el("span", { class: "form-status", role: "status" });
  const f = el("form", { class: "note-form" },
    el("label", { for: id }, label), ta,
    el("div", {}, el("button", { type: "submit" }, "Save note"), status));
  f.addEventListener("submit", async (e) => {
    e.preventDefault();
    const body = ta.value.trim();
    if (!body) return;
    try {
      await onSave(body);
      ta.value = "";
      status.textContent = "";
    } catch (err) {
      status.textContent = err.message;
    }
  });
  return f;
}

// shellNoteControl is added to the Viewing Shell: a note at the current time.
export function shellNoteControl(account, announce) {
  return (item, currentTime) => {
    if (!account.signedIn) return null;
    const btn = el("button", { type: "button" }, "Add note");
    const wrap = el("div", { class: "shell-note" }, btn);
    btn.addEventListener("click", () => {
      const startMs = Math.max(0, Math.floor(currentTime() * 1000));
      btn.hidden = true;
      const f = noteForm(async (body) => {
        await api.createNote({ ...targetOf(item, startMs), body });
        announce(`Note saved at ${timecode(startMs)}.`);
        f.remove();
        btn.hidden = false;
        btn.focus();
      }, `Note at ${timecode(startMs)} on ${item.title}`);
      wrap.append(f);
      f.querySelector("textarea").focus();
    });
    return wrap;
  };
}

// saveTopicButton saves the current search as a topic.
export function saveTopicButton(account, q, announce) {
  if (!account.signedIn) return null;
  const b = el("button", { type: "button", class: "save-topic" }, "Save this search as a topic");
  b.addEventListener("click", async () => {
    try {
      await api.saveTopic({ name: q, query: q });
      b.textContent = "Saved as a topic";
      b.disabled = true;
      announce("Search saved as a topic.");
    } catch (err) {
      b.textContent = err.message;
    }
  });
  return b;
}

// collectionPicker saves a title to one of the user's collections.
export function collectionPicker(account, target, announce) {
  if (!account.signedIn) return null;
  const sel = el("select", { "aria-label": "Collection" }, el("option", { value: "" }, "Save to a collection…"));
  const status = el("span", { class: "form-status", role: "status" });
  api.collections().then((cs) => {
    for (const c of cs) sel.append(el("option", { value: c.id }, c.kind === "QUEUE" ? "Queue" : c.name));
  }).catch(() => {});
  sel.addEventListener("change", async () => {
    if (!sel.value) return;
    const name = sel.selectedOptions[0].textContent;
    try {
      await api.addItem(sel.value, target());
      status.textContent = `Saved to ${name}.`;
      announce(`Saved to ${name}.`);
    } catch (err) {
      status.textContent = err.message;
    }
    sel.value = "";
  });
  return el("div", { class: "collection-picker" }, sel, status);
}

// ---------- workspace page ----------

export async function showWorkspace(view, account, ctx) {
  const { announce, queue, shell } = ctx;
  if (!account.signedIn) {
    view.replaceChildren(message(account.state.accounts ? "" : "Accounts are not enabled on this server."));
    if (account.state.accounts) view.firstChild.append(el("a", { href: signInURL() }, "Sign in"), " to use your workspace: saved rules, topics, collections and notes.");
    return;
  }
  document.title = "Your workspace · VISION";
  const sections = el("div", { class: "workspace" });
  view.replaceChildren(el("h1", {}, account.name), sections);

  sections.append(rulesForm(account, announce));
  const topicsBox = el("section", { "aria-labelledby": "topics-h" }, el("h2", { id: "topics-h" }, "Saved topics"));
  const colBox = el("section", { "aria-labelledby": "cols-h" }, el("h2", { id: "cols-h" }, "Collections"));
  const notesBox = el("section", { "aria-labelledby": "allnotes-h" }, el("h2", { id: "allnotes-h" }, "All notes"));
  sections.append(topicsBox, colBox, notesBox, companionsSection(announce), dataSection(account, announce));

  // Topics.
  const renderTopics = async () => {
    const ts = await api.topics().catch(() => []);
    const list = el("ul", { class: "plain-list" });
    for (const t of ts) {
      const del = el("button", { type: "button", class: "link-button" }, "Delete");
      del.addEventListener("click", async () => { await api.deleteTopic(t.id); announce("Topic deleted."); renderTopics(); });
      list.append(el("li", {}, el("a", { href: `#/topic/${encodeURIComponent(t.id)}` }, t.name),
        el("span", { class: "card-meta" }, " · "), el("a", { href: `#/search/${encodeURIComponent(t.query)}`, class: "card-meta" }, "search"),
        t.name !== t.query ? el("span", { class: "card-meta" }, ` “${t.query}”`) : null, " ", del));
    }
    topicsBox.replaceChildren(topicsBox.firstChild, ts.length ? list : el("p", { class: "message" }, "None yet. Use “Save this search as a topic” on any search."));
  };

  // Collections.
  const renderCollections = async () => {
    const cs = await api.collections().catch(() => []);
    const wrap = el("div", { class: "collections" });
    for (const c of cs) {
      const full = await api.collection(c.id).catch(() => ({ items: [] }));
      const items = full.items || [];
      const list = el("ol", { class: "queue-list" });
      for (const raw of items) {
        const it = fromServer(raw);
        const status = it.blocked ? "On a site you blocked" : it.dead ? "No longer available anywhere VISION knows"
          : it.replaced ? `Original gone; now from ${it.domain}` : it.domain;
        const play = it.embedUrl
          ? el("button", { type: "button", class: "queue-play" }, el("span", { class: "queue-title" }, it.title), el("span", { class: "queue-how" }, `Play here · ${status}`))
          : el("a", { class: "queue-play", href: safeURL(it.url) || "#", target: "_blank", rel: "noopener noreferrer" },
              el("span", { class: "queue-title" }, it.title), el("span", { class: "queue-how" }, it.dead || it.blocked ? status : `Open on ${it.domain}`));
        if (it.embedUrl) play.addEventListener("click", () => shell.open(it, { start: Math.floor((it.startMs || 0) / 1000), opener: play }));
        const rm = el("button", { type: "button", class: "queue-remove", "aria-label": `Remove ${it.title}` }, "Remove");
        rm.addEventListener("click", async () => {
          await api.removeItem(c.id, it.id);
          announce(`Removed ${it.title}.`);
          if (c.kind === "QUEUE") queue.refresh();
          renderCollections();
        });
        list.append(el("li", {}, play, rm));
      }
      const head = el("h3", {}, c.kind === "QUEUE" ? "Queue" : c.name, el("span", { class: "card-meta" }, ` (${items.length})`));
      const box = el("div", { class: "collection" }, head, items.length ? list : el("p", { class: "message" }, "Empty."));
      if (c.kind !== "QUEUE") {
        const del = el("button", { type: "button", class: "link-button" }, "Delete collection");
        del.addEventListener("click", async () => {
          if (!confirm(`Delete the collection “${c.name}” and its ${items.length} items?`)) return;
          await api.deleteCollection(c.id);
          announce("Collection deleted.");
          renderCollections();
        });
        box.append(del);
      }
      wrap.append(box);
    }
    const name = el("input", { id: "newcol", maxlength: 200, required: true });
    const f = el("form", { class: "inline-form" }, el("label", { for: "newcol" }, "New collection"), name, el("button", { type: "submit" }, "Create"));
    f.addEventListener("submit", async (e) => {
      e.preventDefault();
      if (!name.value.trim()) return;
      await api.createCollection(name.value.trim()).catch((err) => announce(err.message));
      announce("Collection created.");
      renderCollections();
    });
    colBox.replaceChildren(colBox.firstChild, wrap, f);
  };

  // Notes.
  const renderNotes = async () => {
    const ns = await api.notes().catch(() => []);
    const list = el("ul", { class: "notes" }, ...ns.map((n) => noteItem(n, renderNotes, announce)));
    notesBox.replaceChildren(notesBox.firstChild, ns.length ? list : el("p", { class: "message" }, "No notes yet. Open a video and choose “Add note”."));
  };

  await Promise.all([renderTopics(), renderCollections(), renderNotes()]);
}

function csv(list) { return (list || []).join(", "); }
function parseList(s) { return s.split(/[,\n]/).map((x) => x.trim()).filter(Boolean); }

function rulesForm(account, announce) {
  const r = account.rules;
  const field = (id, label, value, help) => [
    el("label", { for: id }, label),
    el("input", { id, value: value || "", "aria-describedby": `${id}-help` }),
    el("p", { id: `${id}-help`, class: "field-help" }, help),
  ];
  const types = ["MOVIE", "SERIES", "EPISODE", "WEB_VIDEO"].map((t) =>
    el("label", { class: "check" }, el("input", { type: "checkbox", value: t, checked: (r.types || []).includes(t) }), " ", typeLabel(t)));
  const status = el("p", { class: "form-status", role: "status" });
  const f = el("form", { class: "rules-form" },
    el("p", { class: "field-help" }, "Blocks are never relaxed. If your other rules leave few results, VISION shows what relaxing one of them would add, and says which."),
    ...field("r-domains", "Blocked sites", csv(r.blockDomains), "Comma-separated, such as example.com. Subdomains are blocked too."),
    ...field("r-creators", "Blocked creators", csv(r.blockCreators), "Channel handles such as name@host, as shown on videos."),
    ...field("r-langs", "Spoken languages", csv(r.languages), "Two-letter codes, such as sw, en. Empty means any."),
    el("fieldset", {}, el("legend", {}, "Only these kinds (none ticked means all)"), ...types),
    ...field("r-from", "From year", r.yearFrom || "", "Optional."),
    ...field("r-to", "To year", r.yearTo || "", "Optional."),
    el("button", { type: "submit" }, "Save rules"), status);
  f.addEventListener("submit", async (e) => {
    e.preventDefault();
    const num = (id) => { const v = f.querySelector(`#${id}`).value.trim(); return v ? Number(v) : 0; };
    const body = {
      blockDomains: parseList(f.querySelector("#r-domains").value),
      blockCreators: parseList(f.querySelector("#r-creators").value),
      languages: parseList(f.querySelector("#r-langs").value),
      types: [...f.querySelectorAll("fieldset input:checked")].map((x) => x.value),
      yearFrom: num("r-from"),
      yearTo: num("r-to"),
    };
    try {
      const saved = await api.saveRules(body);
      account.state.profile.rules = saved;
      status.textContent = "Saved. Every search you run now applies these rules.";
      announce("Rules saved.");
    } catch (err) {
      status.textContent = err.message;
    }
  });
  return el("section", { "aria-labelledby": "rules-h" }, el("h2", { id: "rules-h" }, "Your rules"), f);
}

function dataSection(account, announce) {
  const del = el("button", { type: "button", class: "danger" }, "Delete my account");
  const status = el("p", { class: "form-status", role: "status" });
  del.addEventListener("click", async () => {
    const typed = prompt("This deletes your account, rules, topics, collections, queue and notes. It cannot be undone. Type DELETE to confirm.");
    if (typed !== "DELETE") {
      status.textContent = "Not deleted.";
      return;
    }
    try {
      await api.deleteAccount();
      announce("Your account and everything in it has been deleted.");
      location.assign("/#/deleted");
    } catch (err) {
      status.textContent = err.message;
    }
  });
  return el("section", { "aria-labelledby": "data-h" },
    el("h2", { id: "data-h" }, "Your data"),
    el("p", {}, "Everything VISION keeps for you, in a portable format: ",
      el("a", { href: "/api/v1/me/export?format=json", download: "" }, "Download JSON"), " · ",
      el("a", { href: "/api/v1/me/export?format=markdown", download: "" }, "Download Markdown")),
    el("p", { class: "field-help" }, "VISION stores only your sign-in identifier, display name and what you save here. No email address, no viewing history."),
    del, status);
}
