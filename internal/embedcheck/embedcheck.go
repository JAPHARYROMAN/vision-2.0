// Package embedcheck decides whether an embed URL can play inside VISION's
// Viewing Shell (BUILD-PLAN A2, ADR 0006).
//
// Two stages:
//
//  1. Probe: one gated HTTP request for the embed URL. A page that forbids
//     framing (X-Frame-Options, CSP frame-ancestors) or fails is settled here.
//  2. Browser: headless Chrome loads the embed in a sandboxed iframe on a
//     placeholder page, with every request going through the gated egress
//     proxy and every media request aborted, then watches for a player or a
//     host error message.
package embedcheck

import (
	"net/http"
	"strings"
)

// Result is a check outcome, matching availability_routes.embed_check_result.
type Result string

const (
	OK                Result = "OK"                  // framing allowed, player rendered, no error shown
	XFODeny           Result = "XFO_DENY"            // X-Frame-Options forbids framing
	CSPFrameAncestors Result = "CSP_FRAME_ANCESTORS" // CSP frame-ancestors forbids framing
	HTTPError         Result = "HTTP_ERROR"          // embed URL answered 4xx/5xx
	LoadFailed        Result = "LOAD_FAILED"         // the frame did not load
	PlayerError       Result = "PLAYER_ERROR"        // the host showed an error (removed, private, blocked embedding)
	NoPlayer          Result = "NO_PLAYER"           // the page loaded but no player appeared
	Timeout           Result = "TIMEOUT"             // nothing conclusive in time
	Blocked           Result = "BLOCKED"             // refused by VISION's rules (gate, robots) or a bot challenge
	Insecure          Result = "INSECURE"            // plain-HTTP embed: cannot play inside the HTTPS shell
)

// PlaybackMode maps a result to the route's playback mode. An empty string
// means "inconclusive: keep the current mode and re-check soon".
func (r Result) PlaybackMode() string {
	switch r {
	case OK:
		return "INLINE_SANDBOX"
	case XFODeny, CSPFrameAncestors, HTTPError, PlayerError, NoPlayer, Insecure:
		return "EXTERNAL_HANDOFF"
	}
	return ""
}

// Conclusive reports whether the result settles the route's mode.
func (r Result) Conclusive() bool { return r.PlaybackMode() != "" }

// FramingAllowed reads X-Frame-Options and CSP frame-ancestors from a
// response. VISION's production origin is not known to embed hosts, so only
// directives that allow any HTTPS origin count as permission.
func FramingAllowed(h http.Header) (bool, Result) {
	for _, v := range h.Values("X-Frame-Options") {
		switch strings.ToUpper(strings.TrimSpace(v)) {
		case "DENY", "SAMEORIGIN":
			return false, XFODeny
		}
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(v)), "ALLOW-FROM") {
			return false, XFODeny // obsolete and origin-specific
		}
	}
	for _, csp := range h.Values("Content-Security-Policy") {
		for _, directive := range strings.Split(csp, ";") {
			fields := strings.Fields(strings.TrimSpace(directive))
			if len(fields) == 0 || !strings.EqualFold(fields[0], "frame-ancestors") {
				continue
			}
			allowed := false
			for _, src := range fields[1:] {
				switch strings.ToLower(src) {
				case "*", "https:", "https://*":
					allowed = true
				}
			}
			if !allowed {
				return false, CSPFrameAncestors
			}
		}
	}
	return true, ""
}

// ProbeResult classifies the first-stage response. ok=false means the result
// is final; ok=true means framing is allowed and the browser stage should run.
func ProbeResult(status int, h http.Header) (Result, bool) {
	if status < 200 || status >= 400 {
		return HTTPError, false
	}
	if allowed, why := FramingAllowed(h); !allowed {
		return why, false
	}
	return "", true
}

// IsCaptionRequest reports whether a browser request is for a caption file.
func IsCaptionRequest(resourceType, rawURL string) bool {
	if !strings.HasPrefix(rawURL, "https://") {
		return false
	}
	if strings.EqualFold(resourceType, "TextTrack") {
		return true
	}
	u := strings.ToLower(rawURL)
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	return strings.HasSuffix(u, ".vtt") || strings.HasSuffix(u, ".srt") || strings.HasSuffix(u, ".ttml")
}

// detectScript runs inside the embed frame and returns "", "OK", "PLAYER_ERROR"
// or "BLOCKED". It is polled until it returns a verdict or time runs out.
const detectScript = `(() => {
  const visible = (e) => !!e && (e.offsetWidth > 0 || e.offsetHeight > 0 || e.getClientRects().length > 0);
  // Web-component players (such as the Internet Archive's <play-av>) keep their
  // <video> and messages inside open shadow roots, so search those too.
  const roots = [document];
  for (let i = 0; i < roots.length && roots.length < 200; i++) {
    for (const el of roots[i].querySelectorAll('*')) if (el.shadowRoot) roots.push(el.shadowRoot);
  }
  const any = (sels) => roots.some(r => sels.some(s => visible(r.querySelector(s))));
  const text = roots.map(r => ((r === document ? r.body : r) || {}).textContent || '').join(' ').toLowerCase();
  const challenge = ["sign in to confirm you're not a bot", "confirm you're not a bot", "verify you are human",
                     "checking your browser", "enable javascript and cookies"];
  if (challenge.some(m => text.includes(m))) return 'BLOCKED';
  if (any(['.ytp-error', '.vp-error', '.vp-alert', '.vjs-error-display:not(.vjs-hidden)',
           '.jw-error', '.jw-state-error', '.error-screen', '.player-error'])) return 'PLAYER_ERROR';
  const errorText = ['video unavailable', 'this video is unavailable', 'video not found', 'this video is private',
                     'not available in your country', 'playback on other websites has been disabled',
                     'embedding disabled', 'this video does not exist', 'this video has been removed',
                     'item is not available', 'this item is no longer available'];
  if (errorText.some(m => text.includes(m))) return 'PLAYER_ERROR';
  if (any(['video', '.html5-video-player', '.vp-player-layout', '.vp-video-wrapper', '.video-js',
           '.jwplayer', 'play-av', 'peertube-player', '.plyr', '.mejs__container'])) return 'OK';
  return '';
})()`

// checkPage is the placeholder page that frames the embed exactly as the
// Viewing Shell does (same sandbox and allow attributes).
func checkPage(embedURL string) string {
	return `<!doctype html><html><head><meta charset="utf-8"><title>embed check</title></head>
<body style="margin:0"><iframe id="player" title="player" width="960" height="540"
 sandbox="allow-scripts allow-same-origin allow-presentation"
 allow="fullscreen; picture-in-picture; encrypted-media"
 referrerpolicy="strict-origin-when-cross-origin"
 src="` + htmlAttr(embedURL) + `"></iframe></body></html>`
}

func htmlAttr(s string) string {
	return strings.NewReplacer(`&`, "&amp;", `"`, "&quot;", `<`, "&lt;", `>`, "&gt;").Replace(s)
}
