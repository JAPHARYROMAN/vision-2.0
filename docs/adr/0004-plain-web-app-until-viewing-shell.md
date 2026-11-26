# 0004. Plain web app until the Viewing Shell

- Status: accepted
- Date: 2026-11-26

## Context

The build plan names SvelteKit (or Next.js) for the web app. Phase 1 needs only two screens: search results and a title page that renders availability as it streams in. A framework adds a Node build, a second deployable and a dependency tree before there is UI complexity to justify it.

## Decision

Phase 1 ships plain HTML, CSS and JavaScript in `web/static`, embedded into the Go server binary. All server data is inserted with `textContent` or validated URL attributes, and the server sends a strict Content Security Policy (`script-src 'self'`, no inline script).

## Consequences

- One binary serves the API and the app; no Node toolchain is needed yet.
- Revisit in Phase 3. The Viewing Shell (sandboxed iframes, player adapters, queues) is the point where a component framework pays for itself. Moving then means porting two small screens.
- Changes to `web/static` need a server rebuild, because the files are embedded.
