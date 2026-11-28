# 0010. Browser companion

- Status: accepted
- Date: 2026-11-28

## Context

BUILD-PLAN Phase 7 adds a Manifest V3 extension that shows where a highlighted title is available, searches inside the video the user is watching, clips notes and applies blocklists. The plan asks for minimal permissions, and for the extension to send only the selected text or the current video's address, never browsing history.

Two things in the existing design did not fit an extension:

- **Authentication.** Workspace writes require same-origin requests carrying the `SameSite=Lax` session cookie (ADR 0008). Requests from an extension are cross-site. Relaxing the same-origin check for them would also expose cookie-authenticated endpoints to cross-site request forgery.
- **Addressing a video.** The index stores one canonical page URL per route. Browsers show other forms: PeerTube's `/w/<short id>` for `/videos/watch/<uuid>`, YouTube's `youtu.be` and `t=`/`si=` parameters, archive.org file paths.

## Decisions

### Companion tokens instead of cookies

1. A signed-in user connects the extension once. VISION issues a random bearer token, `vct_` plus 32 random bytes, shown once. Only its SHA-256 is stored, in `companion_tokens` (migration 000009). Tokens expire after 180 days and are swept hourly with sessions. A user can connect at most 10.
2. **A request with `Authorization: Bearer` is authenticated by the token alone. Its cookies are ignored.** A forged cross-site request therefore cannot borrow a session, so bearer requests skip the same-origin check. A browser also cannot attach an `Authorization` header cross-site without a CORS preflight, and VISION sends no CORS headers. Writes still require a JSON body.
3. **Tokens are narrower than sessions.** They cannot export or delete the account, connect further extensions, or use the review queue. These routes use a `sessionOnly` wrapper. A token can disconnect itself (`DELETE /api/v1/me/companions/current`) but no other connection.
4. **Hand-over.** The extension opens `#/companion/connect/<state>` in a new tab and injects a one-off listener into that tab only. On *Connect*, the page posts the token to its own window, restricted to its own origin. The listener checks the state, passes the token to the background worker, and the worker checks again that it came from that tab and origin. The page waits up to 5 s for an acknowledgement and revokes the token if none arrives, so a failed hand-over leaves nothing behind. The page lists exactly what the companion can and cannot do before the user connects.

Limit: another installed extension with access to the VISION site could also read the posted token. That is the same trust any extension with page access already has over the session itself.

### Minimal permissions

5. The extension declares `activeTab`, `scripting`, `contextMenus` and `storage`. Its only host permission is an optional one for the single VISION server the user configures, requested at runtime. It has no content scripts and no `tabs` or `history` permission.
6. **What leaves the browser.** *Where to watch* sends only the highlighted text, from the context menu. The popup sends the current tab's address and only when the user opens it. The video's playing time is read only when the user clips a note, and set only when they pick a search result. Requests omit cookies (`credentials: "omit"`).
7. Plain HTTP is accepted only for a server on this computer (`127.0.0.1`, `localhost`, `*.localhost`). Anywhere else requires HTTPS.

### Server additions

8. **`GET /api/v1/pages/lookup?url=`** (no sign-in needed) returns the indexed route behind an address, together with whether the user's rules block its domain (subdomains included) or its creator. `internal/lookup` builds the candidate forms of an address:
   - YouTube video id
   - PeerTube UUID, or its short base58 form decoded with PeerTube's alphabet and checked against a live instance
   - archive.org item
   - for other sites, the address without its fragment or query

   It resolves all forms in one query, and the most specific match wins.
9. **`GET /api/v1/moments?route=<id>&q=`** searches inside one video. A video has at most a few thousand windows, so both lists read that video's rows exactly. The semantic query orders by `distance + 0` to keep the planner off the global HNSW index, which, filtered to one video, would miss most rows. Region and rules do not apply, since the user is already on the page. Fusion and reranking are shared with global search.
10. Notes and queue items from the extension use the existing workspace endpoints: a `routeId` when the page is indexed, otherwise the page address and title. Blocking a site edits the saved rules.

## Consequences

- The extension works in Chrome and Edge (121+) and Firefox (128+) from one manifest. It is not published to any store; it loads unpacked from `extension/`.
- Without an account, *Where to watch* and in-video search still work. Queue, notes and blocking need a connection.
- Measured on the dev index: a short PeerTube address resolves to its route, and a search inside a 153-cue video returned 13 moments, all from that video.
- Not done: a toolbar badge saying "VISION knows this page" would need the extension to read every tab's address as the user browses, which goes against the privacy goal, so the user opens the popup instead.
