# VISION: Open-Web Media Access & Resolution

**VISION 2.0 • Founding Architecture & Product Specification**

*A neutral, clearnet-wide media index, universal availability resolver, and user-governed viewing workspace*

| | |
|---|---|
| **Edition** | Version 2.0 (Supersedes Founding Edition v1.0 of 23 November 2026) |
| **Date** | 26 November 2026 |
| **Status** | Proposed Product & Engineering Blueprint |

> Transcribed on 26 November 2026 from the shared Gemini Canvas document at https://share.gemini.google/THhBh1EiwC6J (13 pages) and checked against the PDF export in this folder (`VISION 2.0 White Paper.pdf`). Both renderings cut off the `media_moments` table in Section 8 at the page 8/9 break (the PDF stops even earlier, mid-way through `route_id`), so the gap is in the source document itself. The missing columns were drafted on 26 November 2026 and are marked as a draft in place.

---

## Executive Summary

VISION 2.0 represents a fundamental architectural rebuild of how people discover, resolve, and watch audiovisual media across the internet. The original Founding Edition (v1.0) proposed a passive metadata wrapper tightly bound to whitelisted platform APIs, publisher-approved feeds, and rigid compliance gates that frequently produced empty feeds and fragmented external redirects. That model left the platform permanently subservient to upstream walled gardens.

VISION 2.0 inverts that paradigm. Rather than asking permission from individual platforms to exist as a closed catalog, VISION operates as a neutral, global **clearnet media search engine and universal availability resolver**. It indexes publicly reachable video, film, series, and audio pages across the entire surface web by default, restricting indexing only when a specific site explicitly opts out via standard crawler directives or formal rejection. Simultaneously, VISION enforces an uncompromising network-layer firewall that prohibits all access to dark-web overlay networks.

For any media work—whether a feature film, independent documentary, technical lecture, or live broadcast—VISION consolidates scattered web mirrors, commercial streaming platforms, rental storefronts, and open-web hosts into a single canonical record. Users navigate through an adaptive intent engine where personal rules govern eligibility, watch playable embeds inside a hardened viewing shell, search inside public captions at the moment level, and keep a portable personal workspace across the entire web.

> **CORE ACCESS MANDATE — OPEN CLEARNET, ZERO DARK WEB, NEUTRAL INDEX**
>
> VISION imposes **zero editorial whitelisting or platform filtering across the public surface web**; any publicly reachable HTTP/HTTPS media page is eligible for indexing unless explicitly rejected by the host domain via `robots.txt`, `noindex`, or a direct opt-out notice. Conversely, **all dark-web networks and proxy gateways are hard-blocked at the network layer**. VISION never hosts, transcodes, proxies, or re-serves third-party video files; it remains strictly a neutral discovery, resolution, and navigation layer.

**Document Status & Scope:** All architectural blueprints, capacity figures, data schemas, and rollout phases in this white paper represent proposed design specifications for validation and engineering implementation. Nothing in this document claims existing commercial partnerships, completed production deployments, or formal legal opinions.

---

# PART ONE • PARADIGM SHIFT & CORE PROPOSITION

## 1. Why Version 1.0 Failed & What Version 2.0 Rebuilds

The v1.0 white paper correctly diagnosed modern media fatigue: viewers have little durable control over engagement-maximizing feeds, struggle to track evolving subjects across fragmented sites, and lose personal context whenever they switch platforms. However, v1.0 tried to solve those problems while imposing crippling self-restrictions that undermined user value before launch.

By refusing to index the open web without prior publisher contracts or narrow API approvals, v1.0 inherited every upstream quota limit, missing metadata attribute, and player restriction of major video platforms. Users were asked to configure intricate rule syntax only to encounter "honest absence" blank screens or broken availability stubs. VISION 2.0 retains the principle of user sovereignty over feeds while replacing defensive subservience with true open-web reach and decisive product leverage.

| Dimension | VISION 1.0 (Superseded Baseline) | VISION 2.0 (Rebuilt Architecture) |
|---|---|---|
| **Discovery Scope** | Closed whitelist of official APIs (YouTube, limited TikTok/Instagram endpoints) and allowlisted publisher feeds. | Unfiltered surface-web indexing across the global clearnet by default; restricted only by explicit host opt-out. |
| **Network Boundary** | Policy-gated API calls with heavy per-source legal review before ingestion. | Hard clearnet-only firewall: full surface web permitted; dark web (`.onion`, `.i2p`, Tor/I2P gateways) strictly blocked. |
| **Film & Media Access** | Static regional catalog listings via intermediary pages without live open-web route discovery. | Universal Availability Resolver aggregating commercial SVOD/AVOD/Rent/Buy deep-links alongside live open-web hosts. |
| **Strict Rule Behavior** | Withholds items on missing metadata, routinely serving dead-end blank "honest absence" feeds. | Hard exclusions remain binding, paired with tiered fallback sections showing single-constraint relaxations. |
| **Playback Surface** | Passive raw embeds or abrupt redirects leaving users exposed to third-party clutter and pop-ups. | Unified Viewing Shell with strict iframe sandboxing, overlay stripping, consistent shortcuts, and clean handoffs. |
| **Moment Search** | Deferred indefinitely behind creator-submitted transcripts and explicit publisher licensing. | Indexes public VTT/SRT captions, chapters, and page context at crawl time for immediate timestamp navigation. |
| **Engineering Posture** | Heavy governance bureaucracy; 114,000+ words dominated by caveats and administrative checklists. | Lean edge crawlers, modular Go/Rust + PostgreSQL/Redis stack, high-utility free tier, and clear commercial loops. |

## 2. Network Neutrality, Surface-Web Openness & Hosting Boundary

VISION 2.0 draws an unambiguous distinction between **network accessibility**, **content hosting**, and **user preference**. Every technical and operational layer of the platform is engineered around three structural laws:

- **Law 1 — Clearnet Openness with Explicit Opt-Out:** If a media page is publicly accessible over standard HTTP/HTTPS on the open surface web without authentication walls, VISION treats it as indexable. VISION does not act as a self-appointed editorial censor deciding which surface-web hosts are prestigious enough to include. If a site operator does not wish to be indexed, VISION immediately honors standard machine-readable signals (`robots.txt` [1], `X-Robots-Tag: noindex`) and provides a direct Domain Opt-Out Registry.
- **Law 2 — Zero Dark-Web Access:** VISION is strictly a clearnet platform. Its crawlers, URL resolvers, and client handoffs block darknet overlay domains (`.onion`, `.i2p`, `.loki`, `.zeronet`), clearnet-to-darknet proxy gateways, and non-public IP ranges at the DNS and TCP socket layers. This boundary is enforced unconditionally in infrastructure rather than left to configurable user settings.
- **Law 3 — Neutral Routing, Never Video Hosting:** VISION never downloads, stores, transcodes, proxies, or re-streams third-party video files (`.mp4`, `.m3u8`, `.mpd`, `.ts`). All audiovisual playback is delivered directly from the originating host to the user's browser—either inside VISION's sandboxed viewing shell when framing is permitted, or via an explicit external deep-link. Maintaining this clean separation keeps infrastructure costs lean and aligns VISION operationally with neutral information-location tools [14].

---

# PART TWO • THE TEN PILLARS OF VISION 2.0

## 3. Complete Product Architecture (Pillars 1–10)

VISION 2.0 replaces sprawling speculative feature catalogs with ten tightly coupled pillars. Together, they deliver an end-to-end media operating layer spanning discovery, availability resolution, safe playback, deep search, and cross-web continuity.

### Pillar 1: Open-Web Default Indexing (Opt-Out Governance)

VISION continuously crawls and indexes publicly reachable video, film, and audio pages across the global surface web—parsing `schema.org` (`VideoObject`, `Movie`, `TVEpisode`), OpenGraph tags, XML video sitemaps, RSS/Atom feeds, and standard HTML player markup. No prior API partnership is required for a site to be discoverable. Indexing halts exclusively when a domain rejects access via `robots.txt`, page-level `noindex` directives, or a verified domain opt-out/takedown notice.

### Pillar 2: Universal Availability Resolution & Direct Deep-Linking

When a user searches for a title such as *Movie X*, VISION resolves every live access path across the global internet in a single unified drawer. It combines commercial streaming registries (subscription SVOD, free ad-supported FAST/AVOD, digital rental, and digital purchase) with live open-web hosts, public-domain archives, and creator-direct embeds. Every route displays its exact access category, regional status, audio/subtitle languages, resolution when known, and a verified deep-link or playable embed.

### Pillar 3: Adaptive Intent Engine (Strict Rules Without Dead-End Feeds)

Users configure persistent Saved Topics and ad-hoc searches using plain language or lightweight toggles. Hard boundaries—excluded creators, blocked domains, mandatory spoken languages, spoiler filters, and content types—run deterministically before ranking so engagement signals can never override a user veto. However, when strict rules yield zero or sparse results, VISION avoids dead-end empty screens: exact matches always appear first, followed by a clearly separated fallback band naming the single constraint relaxation (such as enabling subtitled editions or widening date bounds) that unlocks valid results.

### Pillar 4: Unified Viewing Shell & Sandboxed Playback

Because an unfiltered surface web includes sites crowded with aggressive overlays, redirect scripts, and inconsistent player controls, VISION renders embeddable media inside a hardened Viewing Shell. Using strict iframe sandboxing, Content Security Policy rules [3], and clean surrounding chrome, VISION strips visual clutter, blocks autoplay hijacks and unauthorized pop-up windows, and standardizes theater mode, keyboard shortcuts, and queue controls across disparate underlying hosts.

### Pillar 5: Deep Semantic & Moment-Level Search

Discovery operates inside the timeline of a video, not merely across clickbait titles. During open-web indexing, VISION extracts publicly exposed WebVTT/SRT subtitle tracks, creator chapter markers, and surrounding transcript text into a hybrid full-text and semantic index. Users can query a specific spoken phrase, technical command, or scene description and jump straight to the matching timestamp via supported player parameters or explicit time-offset markers.

### Pillar 6: Canonical Media Graph & Multi-Source Deduplication

An open clearnet crawl inevitably encounters dozens of mirrors, reuploads, dubbed editions, and trailers for the same work. VISION resolves disparate URLs into a single Canonical Work entity. Feeds display one clean card per work while attaching a **Route Switcher** that lets users toggle instantaneously between alternate host domains, higher-resolution sources, original versus dubbed audio tracks, or separate derivative clips and critiques.

### Pillar 7: Real-Time Topic & Event Intelligence

For active subjects—major film releases, software launches, sporting events, or breaking developments—chronological streams drown viewers in repetitive reaction uploads. VISION clusters newly indexed items into structured event timelines that separate primary sources (official announcements, full demos, original releases) from derivative commentary, reviews, and factual corrections. Users can execute a three-minute catch-up checkpoint and see exactly what changed since their last visit.

### Pillar 8: Cross-Platform Personal Media Workspace

VISION gives users one persistent memory layer independent of any single video platform. Viewers build multi-site watch queues, topic collections, timestamped private notes, and saved availability watchlists. All personal data belongs strictly to the user and exports cleanly to JSON or Markdown. If an upstream website deletes a hosted video or changes its URL structure, VISION preserves the user's notes and automatically resolves active replacement routes from the Canonical Media Graph.

### Pillar 9: Optional Browser Companion for Live Web Augmentation

An optional, minimal-permission browser extension extends VISION onto external websites [6]. On any surface-web page, users can highlight a film title to pull up instant global availability, trigger moment search over an embedded video's public captions, clip a timestamped note into their VISION workspace, or apply their VISION creator/domain blocklists directly on external pages without transmitting unrelated browsing history.

### Pillar 10: Lean Edge Infrastructure & Value-Aligned Monetization

VISION avoids bloated microservice sprawl and third-party media bandwidth costs by running distributed lightweight edge crawlers, a PostgreSQL/Redis operational core, and hybrid text/vector search. A generous free tier provides unrestricted surface-web discovery and availability routing, while revenue flows from **VISION Pro Subscriptions** (unlimited automated topic monitors, deep moment search, AI briefings, multi-device sync) and transparently disclosed **direct-to-provider affiliate routing** for commercial rentals and streaming sign-ups [15].

---

# PART THREE • SURFACE-WEB CRAWLER & AVAILABILITY RESOLVER ARCHITECTURE

## 4. End-to-End Ingestion & Resolution Pipeline

VISION's discovery backend consists of two decoupled engines united by the Canonical Media Graph: an asynchronous **Surface-Web Crawler** that maps public media continuously, and a low-latency **Real-Time Availability Resolver** that verifies and streams live watching routes whenever a user opens a title.

| Pipeline Stage | Primary Component | Core Responsibilities & Enforcement Boundaries |
|---|---|---|
| **Stage 1** | Frontier & Clearnet Gatekeeper | Ingests sitemaps, feeds, Common Crawl deltas, and JIT user search seeds. Enforces hard dark-web TLD/gateway blocks, socket-level private IP filtering, `robots.txt` cache checks, and Domain Rejection Registry drops pre-connect. |
| **Stage 2** | Dual-Tier Adaptive Fetcher | **Tier 1 (Go/Rust HTTP/2):** Handles ~85% of static/SSR pages with conditional caching and per-host politeness. **Tier 2 (Playwright Pool):** Renders JS-heavy SPAs selectively while aborting all binary `video/*` and `audio/*` payloads. |
| **Stage 3** | Media, Caption & Frame Extractor | Parses JSON-LD, OpenGraph, `<video>`, and `<iframe>` sources; extracts public VTT/SRT subtitle segments; probes `X-Frame-Options` and CSP `frame-ancestors` headers to classify inline sandbox vs. external handoff routes. |
| **Stage 4** | Canonical Graph & Hybrid Indexer | Links verified IDs (IMDb, TMDB, Wikidata) and clusters unlinked web pages by normalized title, year, and runtime (±3%). Classifies mirrors, editions, trailers, and commentary; indexes text + captions for BM25 and semantic retrieval. |
| **Stage 5** | Real-Time Availability Resolver | Serves L1 Redis manifests (<15ms) or executes parallel fan-out across commercial catalog APIs, VISION's open-web index, and live JIT probes. Runs lightweight `HEAD` liveness verification and streams verified routes via SSE. |

## 5. Hard Clearnet-Only Firewall & Opt-Out Governance

Enforcing unrestricted surface-web access alongside an absolute zero-dark-web mandate requires deterministic controls at the network socket layer—never soft string matching in application code. Every outbound URL processed by the crawler, JIT probe, or user-submitted link resolver passes through a four-step pre-connect gate:

1. **Scheme & Port Restriction:** Permits exclusively `http://` and `https://` on standard web ports (`80`, `443`, `8080`, `8443`). All alternative schemes (`file://`, `ftp://`, `gopher://`, `magnet:`) are rejected immediately.
2. **Darknet Overlay & Proxy Gateway Blocklist:** Rejects all non-ICANN darknet top-level domains (`.onion`, `.i2p`, `.loki`, `.bit`, `.zeronet`) and maintains a continuously updated blocklist of clearnet-to-Tor/I2P bridge proxies (such as `*.onion.ly`, `*.onion.ws`, and `*.i2p.xyz`).
3. **Socket-Level DNS & CIDR Validation (Anti-SSRF):** Resolves hostnames prior to TCP connection and blocks loopback, private, link-local, and multicast address ranges (`127.0.0.0/8`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `169.254.0.0/16`, `::1/128`, `fc00::/7`). Re-validates the resolved IP on every HTTP `301/302/307/308` redirect to eliminate DNS-rebinding attacks.
4. **Explicit Site Rejection Gate:** Checks the host against the Redis-backed `domain_policies` cache. If the site's `robots.txt` disallows `VISIONBot` for the target path [1], or if the domain is marked `OPTED_OUT` in VISION's Domain Rejection Registry, the URL is discarded before any fetch occurs.

## 6. Dual-Tier Adaptive Fetching & Media Extraction

Rendering every webpage in a full headless browser is economically unviable at global web scale, yet purely static HTTP crawlers miss modern JavaScript-driven video players. VISION resolves this through adaptive tiering while strictly upholding the zero-video-hosting boundary:

- **Tier 1 — High-Throughput Static Workers (Go / Rust):** Processes approximately 85% of surface-web traffic using multiplexed HTTP/2 connections, Brotli/Gzip streaming decompression, and HTTP conditional requests (`ETag`, `If-Modified-Since`) per RFC 9111 [2]. Per-domain token buckets enforce polite request pacing (default 1 request/second unless `Crawl-delay` dictates slower cadence).
- **Tier 2 — Sandboxed Headless Chromium Pool (Playwright):** Invoked selectively when Tier 1 detects an empty single-page application container, dynamic player bootstrap scripts, or obfuscated embed loaders. Request interception immediately aborts all binary media downloads (`video/*`, `audio/*`, `font/*`) while capturing resolved `<iframe>` endpoints, JSON metadata responses, and public caption tracks.
- **Embed Capability Probing:** For every discovered player URL, the extractor inspects HTTP response headers—specifically `X-Frame-Options` and the CSP `frame-ancestors` directive [5]. Pages permitting cross-origin framing are tagged `INLINE_SANDBOX`; pages restricting framing are tagged `EXTERNAL_HANDOFF` so users never hit broken grey iframe errors.
- **Caption & Moment Segmentation:** Public `<track kind="captions|subtitles">` files (`.vtt`, `.srt`) and structured chapter manifests are parsed into normalized timestamped segments (`start_ms`, `end_ms`, `lang`, `text`) and indexed alongside page context to enable moment-level search without storing raw video bytes.

## 7. Canonical Media Graph & Universal Availability Resolver

Once extracted, every discovered URL enters the **Canonical Media Graph**. Deterministic linking merges records carrying verified identifiers (IMDb, TMDB, Wikidata, ISAN, or `rel="canonical"` headers). Unlinked surface-web pages are clustered using composite fingerprints combining normalized title tokens, release year, duration bucket (±3% tolerance), and primary creator metadata. Each edge receives an explicit relationship classification: `FULL_WORK`, `MIRROR_HOST`, `EDITION_VARIANT`, `TRAILER_CLIP`, or `COMMENTARY_REVIEW`.

When a viewer requests *Movie X* via `GET /api/v1/resolve/:canonicalId?region=XX`, the Universal Availability Resolver executes a multi-tier fan-out designed for sub-second perceived speed:

| Resolution Layer | Access Categories | Cache TTL | Verification & Delivery Behavior |
|---|---|---|---|
| **L1 Edge Cache (Redis)** | Unified cached manifest | 15–60 min | Returns warm regional route lists in <15ms; triggers background async refresh if nearing expiry. |
| **Commercial Registries** (TMDB / Watchmode / Direct Feeds) | `SUBSCRIPTION`, `AD_SUPPORTED`, `RENT`, `BUY` | 6 hours | Resolves regional storefront availability, pricing tiers, and direct provider links with required attribution [7]. |
| **VISION Open-Web Graph** (Indexed Surface Web) | `FREE_OPEN`, `PUBLIC_DOMAIN`, `CREATOR_DIRECT` | 1 hour | Retrieves all active surface-web hosts, mirrors, and embeds; runs lightweight `HEAD` liveness checks to drop dead `404/410` links. |
| **Live JIT Web Probe** (On-Demand Expansion) | Freshly published open-web hosts & mirrors | 30 min | Triggered automatically on cache miss or sparse route count (<2 live routes); streams newly verified endpoints to the UI via Server-Sent Events (SSE). |

## 8. Core Relational & Index Data Contracts

To keep operational overhead low for a lean engineering team, VISION uses PostgreSQL as its authoritative system of record—leveraging native full-text search [10], row-level security for private user records [11], and `pgvector` for semantic moment embeddings—paired with Redis for crawl frontier queues, domain opt-out filters, and L1 availability caching.

```sql
-- 1. Domain Governance (Clearnet Opt-Outs, Darknet Blocks & Politeness)
CREATE TABLE domain_policies (
    domain            TEXT PRIMARY KEY,
    status            TEXT NOT NULL DEFAULT 'ALLOWED', -- 'ALLOWED' | 'OPTED_OUT' | 'DARKNET_BLOCKED'
    robots_txt_raw    TEXT,
    robots_cached_at  TIMESTAMPTZ,
    crawl_delay_ms    INT NOT NULL DEFAULT 1000,
    opt_out_reason    TEXT,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 2. Canonical Media Works (Movies, Series, Episodes & Web Videos)
CREATE TABLE canonical_works (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    work_type         TEXT NOT NULL, -- 'MOVIE' | 'SERIES' | 'EPISODE' | 'WEB_VIDEO'
    title             TEXT NOT NULL,
    release_year      INT,
    runtime_sec       INT,
    external_ids      JSONB NOT NULL DEFAULT '{}', -- {"imdb": "tt...", "tmdb": 12345}
    metadata          JSONB NOT NULL DEFAULT '{}',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 3. Discovered Surface-Web Availability Routes & Embed Endpoints
CREATE TABLE availability_routes (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    work_id           UUID NOT NULL REFERENCES canonical_works(id) ON DELETE CASCADE,
    source_domain     TEXT NOT NULL REFERENCES domain_policies(domain),
    page_url          TEXT NOT NULL UNIQUE,
    embed_url         TEXT,                 -- Verified iframe/player endpoint
    relation_type     TEXT NOT NULL,        -- 'FULL_WORK' | 'MIRROR_HOST' | 'EDITION_VARIANT' | 'TRAILER_CLIP'
    access_type       TEXT NOT NULL,        -- 'FREE_OPEN' | 'AD_SUPPORTED' | 'SUBSCRIPTION' | 'RENT' | 'BUY'
    playback_mode     TEXT NOT NULL,        -- 'INLINE_SANDBOX' | 'EXTERNAL_HANDOFF'
    regions           TEXT[] NOT NULL DEFAULT '{GLOBAL}',
    price_info        JSONB,                -- {"amount": 3.99, "currency": "USD", "quality": "4K"}
    audio_langs       TEXT[] DEFAULT '{}',
    subtitle_langs    TEXT[] DEFAULT '{}',
    is_alive          BOOLEAN NOT NULL DEFAULT TRUE,
    last_verified_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 4. Moment-Level Caption & Chapter Segments (No Video Storage)
CREATE TABLE media_moments (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    route_id          UUID NOT NULL REFERENCES availability_routes(id) ON DELETE CASCADE,
    source_kind       TEXT NOT NULL,        -- 'CHAPTER' | 'VTT_CAPTION' | 'SRT_CAPTION'
    lang              TEXT NOT NULL,
    start_ms          INT NOT NULL,
    -- ---------------------------------------------------------------------------------------
    -- SOURCE DOCUMENT ENDS HERE. Both the shared canvas and the PDF export cut this table off
    -- at the page 8/9 break (the PDF stops mid-way through route_id). Everything below is a
    -- DRAFT added on 26 November 2026 to complete the table. It follows Section 6 (segments
    -- carry start_ms, end_ms, lang, text), Section 4 Stage 4 (BM25 + semantic retrieval) and
    -- the Section 8 intro (native full-text search [10] + pgvector). Treat it as proposed.
    -- Requires: CREATE EXTENSION IF NOT EXISTS vector;
    -- ---------------------------------------------------------------------------------------
    end_ms            INT,                          -- NULL only for a final CHAPTER whose runtime is unknown
    text              TEXT NOT NULL,                -- Caption line or chapter title; escaped as untrusted data at render time (Section 9)
    segment_index     INT NOT NULL,                 -- Ordinal position within the source track, for ordered playback and neighbour lookup
    source_url        TEXT,                         -- Public .vtt/.srt file or chapter manifest the segment was parsed from
    text_tsv          TSVECTOR GENERATED ALWAYS AS (to_tsvector('simple', text)) STORED,
                                                    -- Lexical index for BM25-style retrieval [10]; per-language configs can be
                                                    -- layered later as expression indexes keyed on lang
    embedding         VECTOR(768),                  -- pgvector semantic embedding; NULL until the async embed job runs.
                                                    -- Dimension is illustrative and follows the chosen embedding model
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (end_ms IS NULL OR end_ms >= start_ms),
    UNIQUE (route_id, source_kind, lang, start_ms)  -- idempotent re-crawls: same segment, same row
);

-- DRAFT indexes for media_moments (same provenance note as above)
CREATE INDEX media_moments_route_time_idx ON media_moments (route_id, start_ms);                     -- timeline jumps and chapter navigation
CREATE INDEX media_moments_text_tsv_idx   ON media_moments USING GIN (text_tsv);                      -- full-text moment search
CREATE INDEX media_moments_embedding_idx  ON media_moments USING hnsw (embedding vector_cosine_ops);  -- semantic moment search
```

---

# PART FOUR • VIEWING SHELL, SECURITY, ECONOMICS & DELIVERY

## 9. Unified Viewing Shell, Security & Client Protection

Indexing the open surface web without editorial gatekeeping shifts protective responsibility from upstream censorship to **robust client-side isolation**. VISION ensures users can explore open-web media safely through four layered safeguards modeled on OWASP ASVS controls [13]:

- **Hardened Iframe Sandboxing:** Every `INLINE_SANDBOX` player loads inside a restricted iframe using explicit `sandbox="allow-scripts allow-same-origin allow-presentation allow-fullscreen"` permissions—deliberately omitting `allow-popups`, `allow-top-navigation`, and `allow-modals` by default so malicious third-party player wrappers cannot hijack the browser tab or spawn adware windows.
- **Strict Cross-Origin Messaging & CSP:** VISION enforces Content Security Policy Level 3 [3] and validates both message origin and session binding on any `postMessage` player events per the WHATWG HTML Standard [4]. All crawled titles, descriptions, and caption strings are strictly escaped as untrusted data to eliminate cross-site scripting (XSS).
- **Transparent Route Indicators & Clean Handoffs:** Before clicking any result, users see an unmistakable route label (*Play in Shell* vs. *Open on Host Domain*), the exact target domain, and access type. When a site blocks framing via `X-Frame-Options`, VISION opens the destination cleanly in a hardened external tab (`rel="noopener noreferrer"`) while keeping the user's active queue, topic position, and notes intact.
- **Three-Tier Identity & Private Workspace Security:** Public search and availability resolution work with zero login friction. An optional VISION account (protected via modern OAuth 2.0 best practices [12]) synchronizes saved topics, collections, and W3C-aligned timestamped annotations [8]. Accessibility follows WCAG 2.2 AA standards across keyboard navigation, focus containment around embedded players, and caption-aware discovery filters [9].

## 10. Neutral Intermediary Compliance & Takedown Operations

Operating a global surface-web index requires clear legal and operational hygiene without regressing into v1.0's pre-emptive censorship. Because VISION neither hosts media files nor selects content editorially, its compliance model mirrors established neutral search engines:

- **Automated Site Opt-Out & De-Indexing:** Any domain owner can stop VISION from crawling or listing their site immediately via standard `robots.txt` exclusion rules [1] or by submitting a verified domain-level rejection through VISION's self-service webmaster portal. Opted-out domains purge all associated routes and caption segments within 24 hours.
- **Reactive Notice-and-Takedown Workflow:** VISION maintains a designated copyright agent and structured notice-and-takedown procedure aligned with information-location tool safe harbor frameworks (such as 17 U.S.C. § 512(d) in the United States) [14]. Valid URL-specific legal notices result in prompt removal of the targeted route record from VISION's index while preserving counter-notice rights and maintaining accurate user tombstone records for private notes.
- **Privacy by Minimization:** User topic histories, watchlists, and personal notes are private by default, isolated via PostgreSQL Row Security Policies [11], never sold to advertisers or publishers, and fully exportable or deletable on demand. Jurisdiction-specific legal counsel review precedes commercial expansion into each target market.

## 11. Business Model & Lean Unit Economics

VISION 2.0 eliminates the heavy licensing and compliance overhead that weighed down v1.0's financial model. Because third-party video bandwidth never touches VISION servers and Tier 1 static crawling runs cheaply on commodity cloud compute, marginal cost per active user stays minimal.

| Tier / Revenue Stream | Included Capabilities | Commercial Integrity Rule |
|---|---|---|
| **VISION Free** ($0 / month) | Unrestricted surface-web search, Universal Availability Resolver (all global routes), Sandboxed Viewing Shell, up to 5 Saved Topics, and local browser queues/collections. | Full access to the open surface-web index; hard user exclusions are never gated behind payment. |
| **VISION Pro** (Illustrative $8 / month) | Unlimited Saved Topics, real-time Living Topic event alerts, deep semantic moment search, AI multi-source briefings, cross-device sync, and portable workspace backups. | Transparent monthly billing with instant self-service cancellation and full JSON/Markdown export on downgrade. |
| **Provider Referrals** (Disclosed Affiliate Links) | Optional referral commissions when users choose commercial rental, purchase, or SVOD subscription links via the Availability Resolver. | Conspicuously labeled per FTC disclosure standards [15]; never hides free/open-web routes or overrides user ordering. |

**Illustrative Lean Capacity Model:** Unlike v1.0's $90,000/month fixed overhead, a focused founding team running lean Go/Rust crawlers and managed PostgreSQL/Redis infrastructure targets an illustrative fixed monthly envelope of ~35,000 planning units. At 100,000 monthly active users with 6% Pro conversion (6,000 subscribers at 8 units = 48,000 gross / ~45,600 net after payment fees) and ~10,000 in variable compute, proxy-free clearnet egress, and AI inference costs, contribution reaches ~35,600—achieving operational break-even near **100,000 active users** before factoring in referral revenue. All figures remain planning illustrations to be replaced by measured telemetry during pilot operation.

## 12. Phased Engineering & Launch Roadmap

VISION 2.0 ships in four rapid, outcome-driven phases rather than prolonged theoretical planning cycles. Every phase delivers a live, testable capability on the open web:

| Phase | Target Milestone | Core Deliverables & Exit Criteria |
|---|---|---|
| **Phase 1** (Weeks 1–8) | Clearnet Crawler & Resolver Alpha | Deploy Go/Rust Tier 1 crawler with hard clearnet/darknet firewall, `robots.txt` cache, Domain Rejection Registry, PostgreSQL schema, commercial catalog integration, and live Availability Resolver API with SSE streaming. |
| **Phase 2** (Weeks 9–16) | Viewing Shell & Adaptive Feeds Beta | Launch Unified Viewing Shell (hardened iframe sandbox + CSP), Adaptive Intent Engine with tiered rule fallbacks, Canonical Route Switcher, and public caption indexing for Moment Search. Open public beta. |
| **Phase 3** (Weeks 17–24) | Workspace, Living Topics & Pro Launch | Ship cross-device Personal Media Workspace (queues, timestamped notes, JSON/Markdown export), Living Topic event clustering, AI comparison briefs, Browser Companion v1, and VISION Pro subscriptions. |
| **Phase 4** (Months 7–12) | Global Scale & Ecosystem Growth | Expand distributed edge crawl clusters across regions, refine multilingual moment search and phonetic entity clustering, add collaborative watchlists, and scale transparent referral routing. |

## 13. Technical Glossary

- **Clearnet (Surface Web):** Publicly addressable websites reachable over standard ICANN DNS and HTTP/HTTPS protocols without darknet overlay software.
- **Clearnet Gatekeeper:** The pre-connect network firewall enforced by VISION crawlers and resolvers that blocks all darknet TLDs (`.onion`, `.i2p`), Tor/I2P bridge gateways, and private/local IP ranges.
- **Opt-Out Governance:** VISION's default indexing posture under which any public surface-web media page is indexable unless excluded by `robots.txt`, `noindex`, or a direct domain rejection.
- **Canonical Media Graph:** The deduplicated knowledge layer linking disparate surface-web URLs, mirrors, editions, trailers, and commercial storefronts to one unified media work.
- **Universal Availability Resolver:** The real-time fan-out engine that compiles, verifies liveness for, and ranks all legitimate commercial and open-web routes to watch a requested title.
- **Sandboxed Viewing Shell:** VISION's hardened browser player container that isolates third-party embeds via strict iframe sandboxing and CSP to block pop-ups, redirects, and UI clutter.
- **JIT Web Probe:** Just-In-Time crawl execution triggered on demand when a user searches for a title with sparse cached availability routes, streaming newly verified links via SSE.

## References

1. RFC 9309: Robots Exclusion Protocol. RFC Editor. https://www.rfc-editor.org/rfc/rfc9309.html
2. RFC 9111: HTTP Caching. RFC Editor. https://www.rfc-editor.org/rfc/rfc9111.html
3. W3C Content Security Policy Level 3. World Wide Web Consortium. https://www.w3.org/TR/CSP3/
4. WHATWG HTML Standard: Cross-Document Messaging. WHATWG. https://html.spec.whatwg.org/multipage/web-messaging.html
5. Content Security Policy: `frame-ancestors` directive. MDN Web Docs. https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Content-Security-Policy/frame-ancestors
6. Content Scripts. Chrome for Developers. https://developer.chrome.com/docs/extensions/develop/concepts/content-scripts
7. Movie Watch Providers. The Movie Database Developer Documentation. https://developer.themoviedb.org/reference/movie-watch-providers
8. Web Annotation Data Model. World Wide Web Consortium. https://www.w3.org/TR/annotation-model/
9. Web Content Accessibility Guidelines (WCAG) 2.2. World Wide Web Consortium. https://www.w3.org/TR/WCAG22/
10. PostgreSQL Documentation: Full Text Search Introduction. PostgreSQL Global Development Group. https://www.postgresql.org/docs/18/textsearch-intro.html
11. PostgreSQL Documentation: Row Security Policies. PostgreSQL Global Development Group. https://www.postgresql.org/docs/18/ddl-rowsecurity.html
12. RFC 9700: Best Current Practice for OAuth 2.0 Security. RFC Editor. https://www.rfc-editor.org/rfc/rfc9700.html
13. OWASP Application Security Verification Standard (ASVS). OWASP Foundation. https://asvs.owasp.org/
14. Section 512 of Title 17: Online Service Provider Safe Harbors and Notice-and-Takedown System. U.S. Copyright Office. https://www.copyright.gov/512/
15. FTC's Endorsement Guides: What People Are Asking. Federal Trade Commission. https://www.ftc.gov/business-guidance/resources/ftcs-endorsement-guides-what-people-are-asking
