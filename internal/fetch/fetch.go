// Package fetch performs one Tier 1 HTTP fetch (spec Section 6): conditional
// requests, size caps, and a hard refusal to download audio or video (Law 3).
package fetch

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"

	"vision/internal/extract"
	"vision/internal/netgate"
)

// ErrMedia is returned when a URL or response is audio/video content.
var ErrMedia = errors.New("fetch: refusing to download media (Law 3)")

// Request describes one fetch.
type Request struct {
	URL          string
	ETag         string // sent as If-None-Match
	LastModified string // sent as If-Modified-Since
	MaxBytes     int64
	Accept       string
	// AllowManifest permits HLS (.m3u8) and DASH (.mpd) manifests, which are
	// text, so subtitle tracks can be found. Audio and video stay refused.
	AllowManifest bool
}

func isManifestURL(u string) bool {
	l := strings.ToLower(u)
	if i := strings.IndexAny(l, "?#"); i >= 0 {
		l = l[:i]
	}
	return strings.HasSuffix(l, ".m3u8") || strings.HasSuffix(l, ".mpd")
}

func isManifestType(ct string) bool {
	return ct == "application/vnd.apple.mpegurl" || ct == "application/x-mpegurl" || ct == "audio/mpegurl" ||
		ct == "audio/x-mpegurl" || ct == "application/dash+xml"
}

// Response is a completed fetch.
type Response struct {
	Status       int
	FinalURL     string
	Header       http.Header
	ContentType  string // media type without parameters, lower-cased
	Body         []byte // nil for 304 and error statuses
	NotModified  bool
	ETag         string
	LastModified string
}

// Do fetches req.URL with client, which must be a netgate client.
func Do(ctx context.Context, client *http.Client, req Request) (Response, error) {
	if extract.IsMediaURL(req.URL) && !(req.AllowManifest && isManifestURL(req.URL)) {
		return Response{}, ErrMedia
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return Response{}, err
	}
	accept := req.Accept
	if accept == "" {
		accept = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.5"
	}
	hreq.Header.Set("Accept", accept)
	if req.ETag != "" {
		hreq.Header.Set("If-None-Match", req.ETag)
	}
	if req.LastModified != "" {
		hreq.Header.Set("If-Modified-Since", req.LastModified)
	}

	resp, err := client.Do(hreq)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()

	out := Response{
		Status:       resp.StatusCode,
		FinalURL:     resp.Request.URL.String(),
		Header:       resp.Header,
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
	}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err == nil {
		out.ContentType = strings.ToLower(mt)
	}
	manifest := isManifestType(out.ContentType)
	if (strings.HasPrefix(out.ContentType, "video/") || strings.HasPrefix(out.ContentType, "audio/") || manifest) &&
		!(req.AllowManifest && manifest) {
		return out, ErrMedia
	}
	if extract.IsMediaURL(out.FinalURL) && !(req.AllowManifest && isManifestURL(out.FinalURL)) {
		return out, ErrMedia // a redirect landed on a media file
	}
	if resp.StatusCode == http.StatusNotModified {
		out.NotModified = true
		return out, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out, nil
	}
	max := req.MaxBytes
	if max <= 0 {
		max = 5 << 20
	}
	body, err := netgate.ReadLimited(resp.Body, max)
	if err != nil {
		return out, fmt.Errorf("fetch %s: %w", req.URL, err)
	}
	out.Body = body
	return out, nil
}
