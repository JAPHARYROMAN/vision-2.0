// Package hosts holds per-host liveness rules (BUILD-PLAN A3). Many video
// hosts answer 200 for removed videos, so a status code alone cannot prove a
// route is alive. Each rule names the URL to check (usually an oEmbed or
// metadata API) and how to read the answer. Network access stays with the
// caller, which applies the clearnet gate, robots.txt and politeness to the
// check URL like any other fetch.
package hosts

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

// Verdict is the outcome of one liveness check.
type Verdict int

const (
	Unknown Verdict = iota // inconclusive (5xx, network error, unexpected answer)
	Alive
	Dead
)

func (v Verdict) String() string {
	return [...]string{"unknown", "alive", "dead"}[v]
}

// Check is a planned liveness check.
type Check struct {
	Host string // rule name, for logs and metrics
	URL  string
	// Definitive is true when a Dead answer comes from an authoritative API
	// rather than a heuristic, so fewer repeated failures are needed.
	Definitive bool
	interpret  func(status int, body []byte) Verdict
}

// Interpret reads the response to the check URL.
func (c Check) Interpret(status int, body []byte) Verdict { return c.interpret(status, body) }

// Plan picks the liveness rule for a route.
func Plan(pageURL, embedURL string) Check {
	for _, r := range rules {
		if c, ok := r(pageURL, embedURL); ok {
			return c
		}
	}
	return generic(pageURL)
}

var rules = []func(page, embed string) (Check, bool){youtube, vimeo, peertube, archive}

// ---------- YouTube ----------

var youtubeIDRE = regexp.MustCompile(`^https://(?:www\.|m\.)?(?:youtube(?:-nocookie)?\.com/(?:embed/|shorts/|watch\?(?:.*&)?v=)|youtu\.be/)([\w-]{11})`)

func youtube(page, embed string) (Check, bool) {
	id := firstMatch(youtubeIDRE, embed, page)
	if id == "" {
		return Check{}, false
	}
	watch := "https://www.youtube.com/watch?v=" + id
	return Check{
		Host:       "youtube",
		URL:        "https://www.youtube.com/oembed?format=json&url=" + url.QueryEscape(watch),
		Definitive: true,
		interpret: func(status int, _ []byte) Verdict {
			switch status {
			case 200, 401, 403: // 401/403: exists, but embedding is disabled
				return Alive
			case 400, 404:
				return Dead
			}
			return Unknown
		},
	}, true
}

// ---------- Vimeo ----------

var vimeoIDRE = regexp.MustCompile(`^https://(?:player\.)?vimeo\.com/(?:video/)?(\d{5,12})(?:[/?#]|$)`)

func vimeo(page, embed string) (Check, bool) {
	id := firstMatch(vimeoIDRE, embed, page)
	if id == "" {
		return Check{}, false
	}
	return Check{
		Host:       "vimeo",
		URL:        "https://vimeo.com/api/oembed.json?url=" + url.QueryEscape("https://vimeo.com/"+id),
		Definitive: true,
		interpret: func(status int, _ []byte) Verdict {
			switch status {
			case 200:
				return Alive
			case 404:
				return Dead
			}
			return Unknown // 403 = domain-restricted privacy: exists, cannot tell more
		},
	}, true
}

// ---------- PeerTube ----------

var peertubeRE = regexp.MustCompile(`^(https://[^/]+)/(?:videos/watch/|w/|videos/embed/)([\w-]{8,36})(?:[/?#]|$)`)

func peertube(page, embed string) (Check, bool) {
	for _, u := range []string{page, embed} {
		m := peertubeRE.FindStringSubmatch(u)
		if m == nil {
			continue
		}
		return Check{
			Host:       "peertube",
			URL:        m[1] + "/api/v1/videos/" + m[2],
			Definitive: true,
			interpret: func(status int, body []byte) Verdict {
				switch status {
				case 200:
					var v struct {
						Privacy struct {
							ID int `json:"id"`
						} `json:"privacy"`
					}
					if json.Unmarshal(body, &v) != nil {
						return Unknown
					}
					if v.Privacy.ID == 1 {
						return Alive
					}
					return Dead // now private or unlisted
				case 403, 404, 410:
					return Dead
				}
				return Unknown
			},
		}, true
	}
	return Check{}, false
}

// ---------- Internet Archive ----------

var archiveRE = regexp.MustCompile(`^https://archive\.org/(?:details|embed)/([A-Za-z0-9._-]{1,100})`)

func archive(page, embed string) (Check, bool) {
	id := firstMatch(archiveRE, page, embed)
	if id == "" {
		return Check{}, false
	}
	return Check{
		Host:       "archive",
		URL:        "https://archive.org/metadata/" + id,
		Definitive: true,
		interpret: func(status int, body []byte) Verdict {
			if status != 200 {
				return Unknown
			}
			trimmed := bytes.TrimSpace(body)
			if bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("[]")) {
				return Dead // identifier no longer exists
			}
			var m struct {
				IsDark bool  `json:"is_dark"`
				Files  []any `json:"files"`
			}
			if json.Unmarshal(body, &m) != nil {
				return Unknown
			}
			if m.IsDark {
				return Dead // withdrawn from public access
			}
			return Alive
		},
	}, true
}

// ---------- generic pages ----------

// unavailableMarkers are phrases hosts show on a 200 page for removed videos.
var unavailableMarkers = []string{
	"video unavailable",
	"this video is unavailable",
	"this video has been removed",
	"this video is no longer available",
	"video not found",
	"the video you are looking for does not exist",
	"content is not available",
}

func generic(page string) Check {
	return Check{
		Host: "generic",
		URL:  page,
		interpret: func(status int, body []byte) Verdict {
			switch {
			case status == 404 || status == 410:
				return Dead
			case status >= 200 && status < 300:
				lower := bytes.ToLower(body)
				for _, m := range unavailableMarkers {
					if bytes.Contains(lower, []byte(m)) {
						return Dead
					}
				}
				return Alive
			}
			return Unknown
		},
	}
}

func firstMatch(re *regexp.Regexp, candidates ...string) string {
	for _, c := range candidates {
		if m := re.FindStringSubmatch(strings.TrimSpace(c)); m != nil {
			return m[len(m)-1]
		}
	}
	return ""
}
