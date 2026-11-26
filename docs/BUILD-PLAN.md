# VISION 2.0 — Technical Review & Build Plan

*Companion to [VISION-2.0-Founding-Architecture.md](VISION-2.0-Founding-Architecture.md). Written 26 November 2026.*

## Scope decision

VISION is built as a non-commercial project. **Section 11 of the spec (Business Model & Lean Unit Economics) and the monetization half of Pillar 10 are out of scope**: no Pro tier, no affiliate routing, no paid gating. Every feature in this plan is available to every user. Infrastructure choices below are sized for a small team on a modest budget.

---

## Part A — Technical issues in the spec

Ordered by how much they would hurt if left alone. Each has a recommended fix.

### A1. The Viewing Shell cannot strip overlays from embedded players

Pillar 4 and Section 9 promise that the shell "strips visual clutter" and does "overlay stripping". A cross-origin iframe's content cannot be read or modified by the parent page; that is the browser's same-origin policy, and no CSP or sandbox flag changes it. What the shell *can* do:

- Restrict the iframe with `sandbox` flags (block pop-ups, top navigation, modals).
- Control everything *around* the iframe: queue, notes, keyboard shortcuts, theater mode.
- Use each host's official player API over `postMessage` (YouTube IFrame API, Vimeo Player.js, PeerTube embed API) for play/pause/seek.

**Fix:** reword the spec to "isolates" rather than "strips". Ad overlays *inside* a player stay. Build per-host player adapters behind one interface (`play`, `pause`, `seek(ms)`, `onTime`) and fall back to "no remote control" for unknown hosts.

**Related:** `allow-scripts allow-same-origin` together is safe only while the framed content is on a *different* origin from VISION. Never frame VISION-origin content with both flags, or the frame can remove its own sandbox.

### A2. Header probing does not tell you whether an embed will actually play

Section 6 classifies routes as `INLINE_SANDBOX` vs `EXTERNAL_HANDOFF` from `X-Frame-Options` and `frame-ancestors`. That is necessary but not sufficient:

- Many players allow framing by header, then refuse to play based on the embedding domain or `Referer` (domain allowlists, "embedding disabled by owner", age gates, region locks).
- Headers on the *page* URL differ from headers on the *embed* URL. Probe the embed URL.

**Fix:** add a third state, `EMBED_UNVERIFIED`, and a periodic Playwright check that loads the embed inside a test page on the VISION origin and confirms the player reaches a ready state. Prefer oEmbed endpoints where they exist; they return the official embed HTML and often an explicit "embeddable" signal.

### A3. `HEAD` liveness checks give false positives

Section 7 drops dead links on `404/410`. Many video hosts return `200` for removed or private videos (a "video unavailable" page), some reject `HEAD` with `405`, and some serve soft-404s.

**Fix:** per-host liveness rules. Use oEmbed or the host's public API where available (a removed YouTube or Vimeo video fails oEmbed). Fall back to `GET` with a small byte range plus content checks for known "unavailable" markers. Track `consecutive_failures` and only mark `is_alive = false` after several failures spread over time.

### A4. Caption availability is much thinner than Pillar 5 assumes

Public `<track>` elements with `.vtt`/`.srt` files are uncommon on large platforms:

- **YouTube** does not expose caption files publicly; the official API only lets the *video owner* download captions.
- Many players load captions through JavaScript or inside HLS/DASH manifests, not `<track>` tags.

Hosts that *do* expose captions well: **PeerTube** (public API), **Internet Archive**, **Vimeo** (often in player config), many university, conference and government video sites, and self-hosted players using `<track>`.

**Fix:** start moment search with hosts that expose captions cleanly. Add an HLS/DASH manifest parser: subtitle playlists in `.m3u8` and `.mpd` are text, not video, so reading them stays inside Law 3. Chapters from page markup (YouTube descriptions, `schema.org` `Clip`/`hasPart`) are a cheap secondary signal.

### A5. Timestamp jumps only work where the player supports a start parameter

Pillar 5 promises "jump straight to the matching timestamp". This works for YouTube (`?start=` / `&t=`), Vimeo (`#t=`), PeerTube (`?start=`), and native `<video>` (`#t=` media fragments), and via `postMessage` seek APIs. Unknown players cannot be seeked.

**Fix:** record a `seek_capability` per host adapter (`URL_PARAM`, `PLAYER_API`, `NONE`). Show the timestamp as text when seeking is unsupported.

### A6. Caption segments will dominate the database

One hour of captions is roughly 600–1,000 cue lines. One million indexed videos is therefore on the order of a billion rows in `media_moments`, and embedding every line is wasteful because single lines lack context.

**Fix:**
- Keep cue-level rows for full-text search and exact timestamp jumps.
- Add a `moment_windows` table with roughly 30-second overlapping windows; embed *windows*, not lines. This cuts vector count by about 10–20×.
- Use `halfvec` (pgvector) to halve vector storage, and a smaller embedding model (384 dimensions) unless quality testing says otherwise.
- Partition `media_moments` by hash of `route_id` once it passes roughly 100 million rows.

### A7. "Index the entire surface web" is not a launch target

No small project can crawl the whole web. Common Crawl gives URL seeds, but the frontier needs focus.

**Fix:** a prioritised frontier. Order of seeding:
1. XML video sitemaps and `robots.txt` `Sitemap:` entries.
2. Pages with `schema.org` `VideoObject` / `Movie` / `TVEpisode` found in Common Crawl's structured-data extracts.
3. PeerTube federation (instance lists are public; each instance has an API).
4. Internet Archive and other public-domain collections.
5. User-submitted URLs and JIT probes.

Re-crawl by observed change rate, not on a fixed schedule.

### A8. The anti-SSRF gate in Section 5 has gaps

- **Time-of-check / time-of-use:** resolving a hostname, checking the IP, then letting the HTTP client resolve again allows DNS rebinding. **Pin the checked IP** and connect to it directly (custom dialer), sending the original `Host` and SNI.
- **Missing ranges:** add `0.0.0.0/8`, `100.64.0.0/10` (CGNAT), `198.18.0.0/15`, `224.0.0.0/4`, `240.0.0.0/4`, `fe80::/10`, `::/128`, and IPv4-mapped IPv6 (`::ffff:0:0/96`, checked by unwrapping to IPv4).
- Apply the same gate to **Playwright**: route all browser traffic through an egress proxy that enforces it, since the headless browser makes its own connections.
- Cap response size, redirect count (for example 5), and total fetch time.

### A9. Canonical matching by title, year and runtime will over-merge

Section 7 clusters unlinked pages by normalised title, year and runtime ±3%. Runtime is missing on most web pages, and titles collide constantly (remakes, same-name documentaries, episode titles).

**Fix:** only auto-merge on verified IDs (IMDb, TMDB, Wikidata, ISAN). Everything else becomes a *candidate* edge with a confidence score, shown as "possibly the same work" until confirmed by stronger evidence. Keep a manual review queue. A wrong merge is worse than a missed one, because it sends users to the wrong video.

### A10. Commercial availability data has real limits without money

- **TMDB Watch Providers** is free for non-commercial use and is the right choice now that monetization is out of scope. It requires JustWatch attribution, and it gives a provider list per region, **not direct deep links** into each service.
- Watchmode and similar services with deep links are paid.

**Fix:** use TMDB for "available on Netflix in TZ"-style data. Build deep links per provider from known URL patterns where stable; otherwise link to the provider's search page for the title.

### A11. Two backend languages is unnecessary overhead

The spec names Go/Rust. Pick one. **Go** is the better fit here: mature HTTP/2, good concurrency for crawling, fast builds, simple deployment, and a large crawling/scraping ecosystem. Use Rust later only for a measured hot spot.

### A12. Features that need recurring paid compute

"AI briefings" and "AI comparison briefs" (Pillar 7, Phase 3) require LLM inference on every request. Without revenue, either run a small local model on your own hardware or defer these features. Embeddings for moment search are a one-time cost per window and can run on CPU with a small model.

---

## Part B — Build plan

### Stack

| Layer | Choice | Why |
|---|---|---|
| Crawler, resolver, API | Go | One language for all backend services |
| Headless rendering | Playwright (Node) as a separate worker | Only for JS-heavy pages, behind the egress proxy |
| Database | PostgreSQL 17/18 + pgvector | System of record, full-text search, vectors, row-level security |
| Cache & queues | Redis (or Valkey) | Frontier queues, domain policy cache, L1 resolver cache |
| Web app | TypeScript + SvelteKit (or Next.js) | SSR for search pages, SSE support |
| Embeddings | Small open model (e.g. 384-dim) on CPU | No per-request cost |
| Browser extension | Manifest V3, TypeScript | Chrome and Firefox |
| Infra | Docker Compose on one or two VPS hosts to start | Cheap; move to more nodes only when measured load requires it |

### Repository layout

```
vision/
  docs/                  spec, this plan, ADRs (architecture decision records)
  db/migrations/         SQL migrations (golang-migrate or similar)
  cmd/
    crawler/             frontier + Tier 1 fetcher
    resolver/            availability API + SSE
    indexer/             extraction, captions, canonical graph
    embedder/            moment-window embeddings
  internal/
    netgate/             SSRF / clearnet gate (shared by every fetcher)
    robots/              robots.txt fetch, parse, cache (RFC 9309)
    extract/             JSON-LD, OpenGraph, <video>/<iframe>, oEmbed
    captions/            VTT/SRT/HLS/DASH subtitle parsers
    hosts/               per-host adapters (liveness, seek, embed rules)
  render-worker/         Playwright service
  web/                   SvelteKit app (search, title page, viewing shell)
  extension/             browser companion
  deploy/                docker-compose, config
```

### Phase 0 — Foundations (≈2 weeks)

- Repo layout, Go module, migrations tooling, Docker Compose with Postgres + Redis.
- Apply the four spec tables plus the drafted `media_moments`; add `moment_windows`, `consecutive_failures`, `seek_capability`, `EMBED_UNVERIFIED`.
- `internal/netgate` with IP pinning and the full blocked-range list (A8), with unit tests covering every range, IPv4-mapped IPv6, redirects, and darknet TLDs.
- `internal/robots` per RFC 9309 with caching into `domain_policies`.
- CI: lint, unit tests, migration check.

**Exit:** a test suite proves no fetch can reach a private IP, a darknet domain, or a disallowed path.

### Phase 1 — Availability resolver for known titles (≈4 weeks)

- Import TMDB metadata for a starting catalogue (popular films and series), storing TMDB/IMDb/Wikidata IDs in `canonical_works`.
- TMDB Watch Providers integration per region, cached 6 hours, with attribution.
- `GET /api/v1/resolve/:canonicalId?region=XX` with L1 Redis cache and SSE streaming of late results.
- Minimal web app: search titles, open a title page, see routes grouped by access type.

**Exit:** for any title in the catalogue, a user sees where it is legally available in their region in under a second from cache.

### Phase 2 — Open-web crawler, first slice (≈6 weeks)

- Prioritised frontier (A7), starting with video sitemaps, PeerTube instances and Internet Archive.
- Tier 1 Go fetcher with per-domain token buckets, conditional requests, size/time caps.
- Extraction: JSON-LD, OpenGraph, `<video>`, `<iframe>`, oEmbed.
- Link to canonical works **by verified ID only** (A9); store everything else as unlinked `WEB_VIDEO` works.
- Per-host liveness rules (A3).
- Domain opt-out registry: a simple form plus DNS-TXT or file-based verification, purging within 24 hours.

**Exit:** a steady crawl of a few hundred thousand video pages, fresh within a week, with zero gate violations in logs.

### Phase 3 — Viewing Shell (≈4 weeks)

- Sandboxed iframe container, CSP Level 3, `postMessage` origin checks.
- Host adapters for YouTube, Vimeo, PeerTube, Internet Archive, native `<video>` (A1, A5).
- Embed verification job in the render worker (A2).
- Route labels ("Play here" / "Open on host"), hardened external handoff, queue that persists across both.
- WCAG 2.2 AA pass on the shell: keyboard control, focus management around the iframe.

**Exit:** embeds that VISION marks playable actually play in a real browser, at a rate measured by the verification job.

### Phase 4 — Moment search (≈6 weeks)

- Caption parsers: VTT, SRT, HLS and DASH subtitle tracks (A4).
- `media_moments` cue rows with full-text index; `moment_windows` with embeddings (A6).
- Hybrid ranking: full-text score combined with vector similarity (reciprocal rank fusion is simple and works well).
- Search UI with timestamped results that seek where supported.
- Render worker for JS-loaded captions on hosts that need it.

**Exit:** a spoken-phrase query over the captioned corpus returns the right moment in the top results for a hand-built test set of queries.

### Phase 5 — Intent engine and personal workspace (≈5 weeks)

- Accounts via OAuth 2.0 / OIDC sign-in, following RFC 9700; search and resolve stay login-free.
- Hard exclusions (creators, domains, languages, content types) applied before ranking; fallback band naming the single relaxed constraint.
- Saved topics, queues, collections, timestamped notes; row-level security on all user tables.
- Export to JSON and Markdown; full account deletion.
- Notes survive dead routes by re-resolving to the canonical work.

**Exit:** a user can build a cross-site queue with notes, export it, delete their account, and confirm nothing remains.

### Phase 6 — Canonical graph expansion and topic timelines (≈6 weeks)

- Candidate-edge matching with confidence scores and a review queue (A9).
- Route switcher across mirrors, editions, dubs.
- Event clustering for active topics, separating primary sources from commentary.
- Optional: local-model summaries if hardware allows (A12); otherwise defer.

### Phase 7 — Browser companion (≈4 weeks)

- Manifest V3 extension: highlight a title for availability, moment search on the current embed, clip a note, apply blocklists.
- Minimal permissions; only sends the selected text or current video URL, never browsing history.

### Phase 8 — Scale-out (ongoing)

- Partition `media_moments`; read replicas; move the crawler to more nodes by measured need.
- Multilingual text search configs per language.
- Wider frontier from Common Crawl structured-data extracts.

### Cross-cutting work in every phase

- **Observability:** structured logs, metrics (fetch rates, gate rejections, resolver latency, embed success rate), alerts.
- **Takedown handling:** an intake form and an admin action that removes a route and its moments, with an audit log.
- **Security:** dependency scanning, secrets out of the repo, output escaping of every crawled string.
- **Decision records:** one short ADR in `docs/adr/` for each choice that changes the spec, starting with A1, A9, A11 and the removal of monetization.

### Rough total

About 9–10 months of focused work for one experienced full-stack engineer to reach the end of Phase 7, or roughly half that with two to three people working in parallel on crawler, web app and search. Estimates assume part-time interruptions are not included.
