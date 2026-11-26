package extract

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func page(t *testing.T, rawURL, body string, hdr http.Header) Page {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	if hdr == nil {
		hdr = http.Header{}
	}
	return HTML(u, []byte(body), hdr)
}

func TestJSONLDVideoObject(t *testing.T) {
	p := page(t, "https://videos.example.org/watch/123?ref=x", `<!doctype html><html><head>
<title>Fallback title</title>
<link rel="canonical" href="/watch/123">
<script type="application/ld+json">
{"@context":"https://schema.org","@type":"VideoObject","name":"Intro to &amp; Go",
 "description":"A talk.","thumbnailUrl":["/t.jpg"],"uploadDate":"2025-03-01",
 "duration":"PT1H2M3S","embedUrl":"https://videos.example.org/videos/embed/abc-123",
 "contentUrl":"https://cdn.example.org/v.mp4","inLanguage":"EN",
 "caption":{"@type":"MediaObject","contentUrl":"/subs/en.vtt","encodingFormat":"text/vtt","inLanguage":"en"}}
</script></head><body></body></html>`, nil)

	if p.CanonicalURL != "https://videos.example.org/watch/123" {
		t.Fatalf("canonical = %q", p.CanonicalURL)
	}
	v := p.Video
	if v == nil {
		t.Fatal("no video")
	}
	if v.Via != ViaJSONLD || v.Title != "Intro to & Go" || v.DurationSec != 3723 || v.Language != "en" {
		t.Fatalf("video = %+v", v)
	}
	if v.ThumbnailURL != "https://videos.example.org/t.jpg" || v.EmbedURL != "https://videos.example.org/videos/embed/abc-123" {
		t.Fatalf("urls = %q %q", v.ThumbnailURL, v.EmbedURL)
	}
	if len(v.Captions) != 1 || v.Captions[0].URL != "https://videos.example.org/subs/en.vtt" {
		t.Fatalf("captions = %+v", v.Captions)
	}
}

func TestJSONLDGraphMovieWithNestedVideoAndIDs(t *testing.T) {
	p := page(t, "https://films.example.com/night", `<script type="application/ld+json">
{"@context":"https://schema.org","@graph":[
  {"@type":"WebSite","name":"Films"},
  {"@type":"Movie","name":"Night of the Living Dead","sameAs":["https://www.imdb.com/title/tt0063350/","https://www.wikidata.org/wiki/q1049276"],
   "video":{"@type":"VideoObject","embedUrl":"https://archive.org/embed/night_of_the_living_dead","duration":"PT1H36M"}}
]}</script>`, nil)
	v := p.Video
	if v == nil {
		t.Fatal("no video")
	}
	if v.SchemaType != "Movie" || v.Trailer || v.Title != "Night of the Living Dead" || v.DurationSec != 5760 {
		t.Fatalf("video = %+v", v)
	}
	if v.ExternalIDs["imdb"] != "tt0063350" || v.ExternalIDs["wikidata"] != "Q1049276" {
		t.Fatalf("ids = %v", v.ExternalIDs)
	}
}

func TestMovieTrailerIsMarked(t *testing.T) {
	p := page(t, "https://news.example.com/x", `<script type="application/ld+json">
{"@type":"Movie","name":"Big Film","sameAs":"https://www.themoviedb.org/movie/603-the-matrix",
 "trailer":{"@type":"VideoObject","name":"Official clip","embedUrl":"https://www.youtube.com/embed/abcdefghijk"}}</script>`, nil)
	if p.Video == nil || !p.Video.Trailer || p.Video.ExternalIDs["tmdb_movie"] != "603" {
		t.Fatalf("video = %+v", p.Video)
	}
}

func TestMoviePageWithoutMediaIsNotAVideo(t *testing.T) {
	p := page(t, "https://db.example.com/m/1", `<script type="application/ld+json">{"@type":"Movie","name":"Metadata only"}</script>`, nil)
	if p.Video != nil {
		t.Fatalf("expected no video, got %+v", p.Video)
	}
}

func TestBrokenJSONLDFallsBackToOpenGraph(t *testing.T) {
	p := page(t, "https://site.example/v/9", `<head>
<script type="application/ld+json">{ not json </script>
<meta property="og:type" content="video.movie">
<meta property="og:title" content="OG Title">
<meta property="og:image" content="https://site.example/i.jpg">
<meta property="og:video:secure_url" content="https://site.example/embed/9">
<meta property="og:video:type" content="text/html">
<meta property="video:duration" content="95">
<meta property="og:url" content="https://site.example/v/9">
</head>`, nil)
	v := p.Video
	if v == nil || v.Via != ViaOpenGraph || v.EmbedURL != "https://site.example/embed/9" || v.SchemaType != "Movie" || v.DurationSec != 95 {
		t.Fatalf("video = %+v", v)
	}
}

func TestOpenGraphFillsJSONLDGaps(t *testing.T) {
	p := page(t, "https://site.example/v/1", `<head>
<script type="application/ld+json">{"@type":"VideoObject","name":"LD name","embedUrl":"https://site.example/e/1"}</script>
<meta property="og:image" content="/thumb.png"><meta property="og:description" content="From OG">
</head>`, nil)
	v := p.Video
	if v.Title != "LD name" || v.Description != "From OG" || v.ThumbnailURL != "https://site.example/thumb.png" {
		t.Fatalf("video = %+v", v)
	}
}

func TestOGVideoFileIsContentNotEmbed(t *testing.T) {
	p := page(t, "https://a.example/", `<meta property="og:video" content="https://cdn.a.example/movie.mp4">`, nil)
	if p.Video == nil || p.Video.ContentURL == "" || p.Video.EmbedURL != "" {
		t.Fatalf("video = %+v", p.Video)
	}
}

func TestVideoTagWithTracks(t *testing.T) {
	p := page(t, "https://uni.example.edu/lectures/7", `<title>Lecture 7</title>
<video poster="p.jpg" controls>
  <source src="lec7.webm" type="video/webm">
  <track kind="captions" srclang="EN" src="lec7.en.vtt">
  <track kind="chapters" src="lec7.chapters.vtt">
  <track src="lec7.sw.vtt" srclang="sw">
</video>`, nil)
	v := p.Video
	if v == nil || v.Via != ViaVideoTag || v.ContentURL != "https://uni.example.edu/lectures/lec7.webm" || v.Title != "Lecture 7" {
		t.Fatalf("video = %+v", v)
	}
	if len(v.Captions) != 2 || v.Captions[0].Lang != "en" || v.Captions[1].Kind != "subtitles" {
		t.Fatalf("captions = %+v (chapters must be excluded; default kind is subtitles)", v.Captions)
	}
}

func TestKnownPlayerIframes(t *testing.T) {
	cases := map[string]bool{
		"https://www.youtube.com/embed/dQw4w9WgXcQ":                                  true,
		"https://www.youtube-nocookie.com/embed/dQw4w9WgXcQ":                         true,
		"https://player.vimeo.com/video/76979871":                                    true,
		"https://archive.org/embed/night_of_the_living_dead":                         true,
		"https://tube.example.net/videos/embed/9c9de5e8-0a1e-484a-b099-e80766180a6d": true,
		"https://ads.example.com/frame.html":                                         false,
		"http://www.youtube.com/embed/dQw4w9WgXcQ":                                   false, // insecure
	}
	for src, want := range cases {
		p := page(t, "https://blog.example/post", `<iframe title="Player" src="`+src+`"></iframe>`, nil)
		if got := p.Video != nil; got != want {
			t.Errorf("%s: video=%v want %v", src, got, want)
		}
	}
}

func TestRobotsDirectives(t *testing.T) {
	p := page(t, "https://x.example/", `<meta name="robots" content="NOINDEX, follow">`, nil)
	if !p.NoIndex || p.NoFollow {
		t.Fatalf("meta robots: %+v", p)
	}
	p = page(t, "https://x.example/", `<meta name="visionbot" content="none">`, nil)
	if !p.NoIndex || !p.NoFollow {
		t.Fatalf("visionbot none: %+v", p)
	}
	h := http.Header{}
	h.Add("X-Robots-Tag", "googlebot: noindex")
	if p = page(t, "https://x.example/", ``, h); p.NoIndex {
		t.Fatal("a directive scoped to another bot must not apply")
	}
	h.Add("X-Robots-Tag", "VisionBot: noindex")
	if p = page(t, "https://x.example/", ``, h); !p.NoIndex {
		t.Fatal("visionbot-scoped header must apply")
	}
	h = http.Header{"X-Robots-Tag": {"noindex, nofollow"}}
	if p = page(t, "https://x.example/", ``, h); !p.NoIndex || !p.NoFollow {
		t.Fatal("unscoped header must apply")
	}
}

func TestCanonicalMustBeSameSite(t *testing.T) {
	p := page(t, "https://mirror.example/v/1", `<link rel="canonical" href="https://other-site.example/v/1">`, nil)
	if p.CanonicalURL != "https://mirror.example/v/1" {
		t.Fatalf("cross-site canonical accepted: %q", p.CanonicalURL)
	}
	p = page(t, "https://www.site.example/v/1?utm=1", `<link rel="canonical" href="https://site.example/v/1">`, nil)
	if p.CanonicalURL != "https://site.example/v/1" {
		t.Fatalf("www/same-site canonical rejected: %q", p.CanonicalURL)
	}
}

func TestOEmbedDiscovery(t *testing.T) {
	p := page(t, "https://v.example/w/1", `<link rel="alternate" type="application/json+oembed" href="/oembed?url=https%3A%2F%2Fv.example%2Fw%2F1&format=json">`, nil)
	if p.OEmbedURL != "https://v.example/oembed?url=https%3A%2F%2Fv.example%2Fw%2F1&format=json" {
		t.Fatalf("oembed = %q", p.OEmbedURL)
	}
}

func TestUnsafeURLsAreDropped(t *testing.T) {
	p := page(t, "https://x.example/", `<script type="application/ld+json">
{"@type":"VideoObject","name":"x","embedUrl":"javascript:alert(1)","thumbnailUrl":"data:image/png;base64,AA","contentUrl":"https://x.example/a.mp4"}</script>`, nil)
	if p.Video == nil || p.Video.EmbedURL != "" || p.Video.ThumbnailURL != "" {
		t.Fatalf("unsafe URLs kept: %+v", p.Video)
	}
}

func TestLongTextIsClipped(t *testing.T) {
	long := strings.Repeat("é", 400)
	p := page(t, "https://x.example/", `<script type="application/ld+json">{"@type":"VideoObject","name":"`+long+`","embedUrl":"https://x.example/e"}</script>`, nil)
	if n := len([]rune(p.Video.Title)); n != maxTitle {
		t.Fatalf("title runes = %d, want %d", n, maxTitle)
	}
}

func TestParseISODuration(t *testing.T) {
	for in, want := range map[string]int{
		"PT1H2M3S": 3723, "PT90M": 5400, "PT45S": 45, "P1DT1H": 90000, "PT1.5M": 90, "pt2m": 120,
		"": 0, "P": 0, "PT": 0, "1:30:00": 0, "PTXM": 0,
	} {
		if got := parseISODuration(in); got != want {
			t.Errorf("parseISODuration(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestIsMediaURL(t *testing.T) {
	for u, want := range map[string]bool{
		"https://c.example/a.MP4": true, "https://c.example/live/index.m3u8?t=1": true,
		"https://c.example/watch?v=1": false, "https://c.example/video.mp4.html": false,
	} {
		if got := IsMediaURL(u); got != want {
			t.Errorf("IsMediaURL(%s) = %v", u, got)
		}
	}
}
