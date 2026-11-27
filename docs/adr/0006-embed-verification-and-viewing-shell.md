# 0006. Embed verification and the Viewing Shell

- Status: accepted
- Date: 2026-11-27
- Amends: ADR 0001 (Node exception), ADR 0004 (framework revisit)

## Context

Phase 3 adds the Viewing Shell (sandboxed inline playback) and the embed verification job (BUILD-PLAN A2). Header checks alone cannot prove an embed plays: players refuse by referrer, region, age gate or owner setting after the frame loads. A real browser is needed, and a real browser makes its own network connections, which the clearnet gate (ADR 0003) must still govern.

## Decisions

1. **The render worker is Go, driving headless Chrome over the DevTools protocol (chromedp).** ADR 0001 allowed one Node service for Playwright; it is no longer needed. One language, one test runner, and the browser's traffic can be routed through the gate in-process.

2. **All browser traffic goes through a local egress proxy that dials with `netgate`.** Chrome runs with `--proxy-server` pointing at it and `--proxy-bypass-list=<-loopback>`, so even loopback requests go through the gate and are refused. QUIC is disabled and WebRTC is limited to proxied connections, so no UDP path bypasses the proxy. The check page itself is served by request interception at `https://embed-check.invalid/`, so it never touches the network.

3. **Verification never downloads media (Law 3).** Requests for media resources and media file extensions are aborted in the browser. "Playable" therefore means: the embed is allowed to be framed, the player page loads, a player element appears, and no host error state is shown. It deliberately stops short of decoding video. Hosts that refuse to render a player without media data are recorded as `NO_PLAYER` and stay "Open on host".

4. **Only verified embeds play inline.** The resolver exposes an embed URL only for routes whose `playback_mode` is `INLINE_SANDBOX`. Unverified and refused embeds are labelled "Open on host". Verified routes are re-checked every 14 days, and the share still passing is the Phase 3 exit metric.

5. **The web app stays plain JavaScript, now as ES modules.** ADR 0004 planned to revisit a framework at Phase 3. The shell needs a few hundred lines of DOM code, player adapters and a queue in `localStorage`. A framework would add a Node build to a Go-only toolchain for little gain. Revisit when Phase 5 adds accounts and many more screens.

6. **The sandbox is `allow-scripts allow-same-origin allow-presentation`, with `allow="fullscreen; picture-in-picture; encrypted-media"`.** Spec Section 9 lists `allow-fullscreen` as a sandbox flag; it is not one (browsers ignore it with a console error). Fullscreen is granted by the `allow` attribute. The embed checker frames embeds with exactly the same attributes as the shell, so a verified embed is verified under the shell's real restrictions.

## Consequences

- The verification origin (`embed-check.invalid`) is not the production origin. Hosts that allow-list embedding domains may pass here and fail in production, or the reverse. When VISION gets a public origin, the check page should use it.
- The render worker needs a Chrome binary: the local install for development, `chromedp/headless-shell` in containers.
- Player control (play, pause, seek) works through each host's `postMessage` protocol where one is documented and simple (YouTube, Vimeo). Other hosts get a start-time URL parameter and their own controls.
