package crawler

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"vision/internal/captions"
	"vision/internal/fetch"
	"vision/internal/moments"
	"vision/internal/sources"
)

// Caption ingestion for moment search (BUILD-PLAN A4, Phase 4).

const (
	captionRecheck    = 30 * 24 * time.Hour
	captionRetry      = 24 * time.Hour
	maxTracksPerRoute = 6
	maxHLSSegments    = 400
	captionMaxBytes   = 5 << 20
)

// CaptionBatch fetches captions for up to limit due routes.
func (c *Crawler) CaptionBatch(ctx context.Context, limit int) (int, error) {
	due, err := c.Moments.CaptionsDue(ctx, captionRecheck, limit)
	if err != nil || len(due) == 0 {
		return 0, err
	}
	sem := make(chan struct{}, c.cfg().Workers)
	var wg sync.WaitGroup
	for _, r := range due {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(r moments.CaptionRoute) {
			defer func() { <-sem; wg.Done() }()
			c.captionRoute(ctx, r)
		}(r)
	}
	wg.Wait()
	return len(due), nil
}

func (c *Crawler) captionRoute(parent context.Context, r moments.CaptionRoute) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()

	refs, err := c.captionRefs(ctx, r)
	status, total := moments.StatusOK, 0
	switch {
	case err != nil:
		if _, ok := notAdmitted(err); ok {
			status = moments.StatusBlocked
		} else {
			status = moments.StatusError
		}
	case len(refs) == 0:
		status = moments.StatusNone
	default:
		blocked, failed := 0, 0
		for _, ref := range refs {
			tracks, err := c.loadCaptionRef(ctx, ref)
			if err != nil {
				var se *HTTPStatusError
				switch {
				case errors.Is(err, errGone):
					// the file no longer exists: counts as no captions
				case errors.As(err, &se) && se.Refused():
					blocked++ // the host denies access; retrying daily will not help
				default:
					if _, ok := notAdmitted(err); ok {
						blocked++
					} else {
						failed++
					}
				}
				continue
			}
			for _, t := range tracks {
				n, _, err := c.Moments.SaveTrack(context.WithoutCancel(ctx), r.ID, t)
				if err != nil {
					c.Log.Warn("save captions", "route", r.ID, "err", err)
					failed++
					continue
				}
				total += n
			}
		}
		switch {
		case total > 0:
			status = moments.StatusOK
		case failed > 0:
			status = moments.StatusError
		case blocked > 0:
			status = moments.StatusBlocked
		default:
			status = moments.StatusNone
		}
	}
	if parent.Err() != nil {
		return // shutting down: try again next run
	}
	c.Stats.Inc("captions_" + strings.ToLower(status))
	c.Stats.Add("caption_cues", int64(total))
	if err := c.Moments.RecordCaptions(context.WithoutCancel(ctx), r.ID, status, total, captionRecheck, captionRetry); err != nil {
		c.Log.Warn("record captions", "route", r.ID, "err", err)
	}
}

// captionRefs lists a route's caption files from its source.
func (c *Crawler) captionRefs(ctx context.Context, r moments.CaptionRoute) ([]sources.CaptionRef, error) {
	var refs []sources.CaptionRef
	switch r.Via {
	case "PEERTUBE_API":
		inst, id, ok := sources.PeerTubeVideoID(r.PageURL)
		if !ok {
			break
		}
		err := c.call(ctx, sources.PeerTubeCaptionsURL(inst, id), func(ctx context.Context) error {
			var err error
			refs, err = sources.PeerTubeCaptions(ctx, c.Client, inst, id)
			return err
		})
		if err != nil {
			return nil, apiErr(err)
		}
	case "IA_API":
		id, ok := sources.ArchiveIdentifier(r.PageURL)
		if !ok {
			break
		}
		base := c.cfg().ArchiveBase
		err := c.call(ctx, sources.ArchiveMetadataURL(base, id), func(ctx context.Context) error {
			var err error
			refs, err = sources.ArchiveCaptions(ctx, c.Client, base, id)
			return err
		})
		if err != nil {
			return nil, apiErr(err)
		}
	}
	for _, t := range r.CaptionTracks {
		refs = append(refs, sources.CaptionRef{URL: t.URL, Lang: t.Lang})
	}
	if len(refs) > maxTracksPerRoute {
		refs = refs[:maxTracksPerRoute]
	}
	return refs, nil
}

// loadCaptionRef downloads and parses one caption reference. A manifest
// (HLS or DASH) may expand to several tracks.
func (c *Crawler) loadCaptionRef(ctx context.Context, ref sources.CaptionRef) ([]moments.Track, error) {
	resp, err := c.get(ctx, ref.URL, fetch.Request{
		MaxBytes: captionMaxBytes, AllowManifest: true,
		Accept: "text/vtt,application/x-subrip,application/ttml+xml,text/plain;q=0.8,*/*;q=0.5",
	})
	if err != nil {
		return nil, err
	}
	if err := statusErr(resp); err != nil {
		return nil, err
	}
	final, _ := url.Parse(resp.FinalURL)
	lower := strings.ToLower(final.Path)

	switch {
	case strings.HasSuffix(lower, ".m3u8") || strings.Contains(resp.ContentType, "mpegurl"):
		return c.loadHLS(ctx, resp.Body, final, ref)
	case strings.HasSuffix(lower, ".mpd") || resp.ContentType == "application/dash+xml":
		var out []moments.Track
		for _, t := range captions.DASHSubtitles(resp.Body, final) {
			sub, err := c.loadCaptionRef(ctx, sources.CaptionRef{URL: t.URL, Lang: firstNonEmpty(t.Lang, ref.Lang), Auto: ref.Auto})
			if err == nil {
				out = append(out, sub...)
			}
		}
		return out, nil
	}

	format := captions.Detect(resp.Body, final.Path)
	cues, err := captions.Parse(resp.Body, format)
	if err != nil {
		return nil, err
	}
	return []moments.Track{{Kind: moments.KindFor(format), Lang: ref.Lang, Auto: ref.Auto, SourceURL: ref.URL, Cues: cues}}, nil
}

// loadHLS handles both a master playlist (subtitle renditions) and a
// subtitle media playlist (WebVTT segments).
func (c *Crawler) loadHLS(ctx context.Context, body []byte, base *url.URL, ref sources.CaptionRef) ([]moments.Track, error) {
	renditions := captions.HLSSubtitles(body, base)
	if len(renditions) == 0 {
		// Maybe this already is a subtitle media playlist.
		renditions = []captions.Track{{URL: base.String(), Lang: ref.Lang, Segmented: true}}
	}
	var out []moments.Track
	for i, rend := range renditions {
		if i >= 3 {
			break
		}
		media := body
		mediaBase := base
		if rend.URL != base.String() {
			resp, err := c.get(ctx, rend.URL, fetch.Request{MaxBytes: captionMaxBytes, AllowManifest: true})
			if err != nil || statusErr(resp) != nil {
				continue
			}
			media = resp.Body
			mediaBase, _ = url.Parse(resp.FinalURL)
		}
		segs := captions.HLSSegments(media, mediaBase)
		if len(segs) == 0 || len(segs) > maxHLSSegments {
			continue
		}
		var bodies [][]byte
		for _, s := range segs {
			resp, err := c.get(ctx, s, fetch.Request{MaxBytes: 1 << 20})
			if err != nil || statusErr(resp) != nil {
				break
			}
			bodies = append(bodies, resp.Body)
		}
		if len(bodies) != len(segs) {
			continue // incomplete track: better none than a gappy one
		}
		cues := captions.JoinSegments(bodies)
		if len(cues) > 0 {
			out = append(out, moments.Track{Kind: "VTT_CAPTION", Lang: firstNonEmpty(rend.Lang, ref.Lang),
				Auto: ref.Auto, SourceURL: rend.URL, Cues: cues})
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no usable subtitle track in manifest")
	}
	return out, nil
}

// RunCaptions fetches captions until ctx ends. Before each batch it asks may,
// when set, whether to fetch now; a "no" waits a minute and asks again
// (see captionGate).
func (c *Crawler) RunCaptions(ctx context.Context, batch int, may func(context.Context) bool) error {
	for ctx.Err() == nil {
		if may != nil && !may(ctx) {
			select {
			case <-ctx.Done():
			case <-time.After(c.cfg().Idle * 12):
			}
			continue
		}
		n, err := c.CaptionBatch(ctx, batch)
		if err != nil {
			c.Log.Error("caption batch failed", "err", err)
		}
		if n == 0 || err != nil {
			select {
			case <-ctx.Done():
			case <-time.After(c.cfg().Idle * 12):
			}
		}
	}
	return nil
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
