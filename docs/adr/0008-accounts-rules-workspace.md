# 0008. Accounts, the intent engine's rules, and the personal workspace

- Status: accepted
- Date: 2026-11-27

## Context

Phase 5 adds what the spec calls the Adaptive Intent Engine (Pillar 3) and the Cross-Platform Personal Media Workspace (Pillar 8). The build plan's exit criterion: a user can build a cross-site queue with notes, export it, delete their account, and confirm nothing remains. Search, resolve and playback must stay login-free. There is no budget for paid identity services (ADR 0002), and personal data must be private by default, isolated with row-level security, exportable and deletable.

## Decisions

### Identity

1. **VISION is a generic OpenID Connect client.** It uses the authorization code flow with PKCE (S256), `state` and `nonce`, and an exact registered redirect URI, as RFC 9700 recommends. Discovery is lazy, so the server starts while the provider is down; sign-in then fails with a clear message and search keeps working.
2. **Tokens never reach the browser** (the backend-for-frontend pattern). The server exchanges the code, verifies the ID token, and keeps only the issuer, subject and display name. No email address is requested or stored. The browser gets an opaque random session token in a `__Host-` cookie (HttpOnly, Secure, SameSite=Lax, Path=/); the database stores only its SHA-256. Sessions last 30 days and are swept hourly.
3. **Login CSRF is blocked** by binding `state` to the browser with a short-lived cookie, and each `state` is single-use and expires after 10 minutes. The post-login return path must be a same-site relative path, so sign-in cannot become an open redirect.
4. **Development uses Dex** in Compose (in-memory, one static test account, `deploy/dex/config.yaml`). Production points `VISION_OIDC_ISSUER` at any OIDC provider. Dex can also front GitHub, Google or LDAP without code changes.

### Row-level security

5. **Request handlers reach user content only through the `vision_app` role**, which is neither a superuser nor `BYPASSRLS`. Table owners and superusers bypass row-level security, so policies on tables the app reads as their owner would not protect anything. The server checks the role at start-up and refuses one that bypasses RLS.
6. **Every workspace transaction names its user** with `set_config('vision.user_id', …, true)` (transaction-local, so pooled connections cannot leak it). Policies on `users`, `sessions`, `saved_topics`, `collections`, `collection_items` and `notes` limit reads and writes to that user; `WITH CHECK` stops writing rows for anyone else, and items must sit in one of the user's own collections. A query that forgets its user filter still cannot see another user's rows; the tests check this with raw SQL that has no filter at all.
7. **The sign-in service uses the owner role**, but only for identity tables (`users`, `sessions`, `auth_requests`); `vision_app` cannot read sign-in state at all.

### Rules and fallback

8. **Two kinds of rule.** Vetoes (blocked sites, including their subdomains, and blocked creators) are binding: they are never relaxed, and a saved veto cannot be lifted by a search. Requirements (spoken languages, kinds of video, a year range) narrow results and can be relaxed. Both are applied in SQL before ranking, in title search, moment search (in both the text and meaning lists) and resolution, so no ranking signal can override them.
9. **Fallback bands instead of empty pages.** When strict results number fewer than five, the search reruns once per requirement with only that one removed, and shows up to two bands, each headed with the requirement it relaxes ("Any spoken language, not only sw"). Bands never repeat strict results. A signed-in user's saved rules merge with ad-hoc ones from the query string.
10. **Creators** are recorded at crawl time: a PeerTube channel's federated handle (`name@host`) and the Internet Archive's `creator` field. Re-crawls merge metadata, so existing works gain creators as instances are revisited.
11. **Filtered semantic search** joins the filters inside the nearest-neighbour query and turns on pgvector's iterative index scans, so a filter cannot quietly shrink the candidate list. For selective rules the planner switches to an exact scan of the matching rows, which is both correct and cheap.

### Workspace

12. **Items and notes keep a snapshot** (title, page, site, time) and point at the canonical work. If the saved route dies or is removed (an opt-out, say), its reference is cleared and the work's best live route takes its place on read, never on a site the user blocked. With no route left, the snapshot remains and is marked as no longer available; a live route on a blocked site is labelled as such, not as dead.
13. **Each user has one queue**, plus named collections. Signed out, the queue lives in the browser; on sign-in, its items move into the account.
14. **Export** is one consistent snapshot (a read-only, repeatable-read transaction) in a documented, versioned JSON format, or Markdown for reading. It contains no internal identifiers, issuer or session data.
15. **Account deletion** deletes the user row; foreign keys cascade to every session, rule, topic, collection, item and note. Nothing is kept, and no identifier is logged.
16. **State-changing requests** must be same-origin (`Sec-Fetch-Site`, else `Origin`) and `application/json`, on top of SameSite cookies. Personal responses are `no-store`. Per-user limits: 200 topics, 100 collections, 1,000 items per collection, 5,000 notes.

## Verification

- Unit and database tests cover the flow against a test identity provider (PKCE verified, wrong nonce refused, replayed `state` refused, mismatched login cookie refused, open redirect refused, expired sessions refused), RLS isolation with raw SQL, re-resolution after route death and removal, export content, and deletion leaving zero rows.
- The exit criterion was run in a browser on 27 November 2026. A user signed in through Dex; the four items queued in the browser while signed out (makertube.net, archive.org, video.igem.org, blurt.media) moved into the account queue. A note was taken from the player at 0:10, rules were saved, and a sparse search showed a labelled fallback band. JSON and Markdown were exported, the account was deleted, and the database held no rows for that user.

## Consequences

- Searches by a signed-in user rerun once per relaxed requirement when results are sparse. Moment search embeds the query once per request, but each rerun repeats the database work. While the embedder is saturated (as during a full re-embedding), such a search can take several seconds.
- Production needs `ALTER ROLE vision_app PASSWORD …`, `VISION_APP_DATABASE_URL`, and a registered OIDC client.
- Creator blocks only match works crawled since this change, until re-crawls fill in the rest.
