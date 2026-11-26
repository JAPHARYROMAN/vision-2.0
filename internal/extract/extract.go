// Package extract finds the primary video on a web page from its structured
// data and markup (spec Section 6, Stage 3): schema.org JSON-LD, OpenGraph
// and Twitter player tags, <video> elements and known player <iframe>s. It
// also reads robots directives (meta robots and X-Robots-Tag) and oEmbed
// discovery links. It never fetches anything itself.
package extract

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Discovery methods, matching availability_routes.discovered_via.
const (
	ViaJSONLD    = "JSON_LD"
	ViaOpenGraph = "OPEN_GRAPH"
	ViaVideoTag  = "VIDEO_TAG"
	ViaIframe    = "IFRAME"
	ViaOEmbed    = "OEMBED"
)

// Caption is a public caption or subtitle track.
type Caption struct {
	URL  string
	Lang string
	Kind string // "captions" or "subtitles"
}

// Video is everything known about a page's primary video.
type Video struct {
	Title        string
	Description  string
	DurationSec  int
	UploadDate   string
	ThumbnailURL string
	EmbedURL     string
	ContentURL   string // recorded only; VISION never fetches media (Law 3)
	Language     string
	SchemaType   string            // VideoObject, Movie, TVEpisode, ...
	Trailer      bool              // the video is a trailer for the page's subject
	ExternalIDs  map[string]string // imdb, wikidata, tmdb_movie, tmdb_tv
	Captions     []Caption
	Via          string
}

// Page is the result of extracting one HTML document.
type Page struct {
	CanonicalURL string // rel=canonical or og:url when same-site, else the fetched URL
	Title        string // <title>
	NoIndex      bool
	NoFollow     bool
	OEmbedURL    string // JSON oEmbed discovery link
	Video        *Video // nil when the page has no video
}

// Limits on stored text.
const (
	maxTitle       = 300
	maxDescription = 2000
)

// HTML extracts a page. base is the URL the document was fetched from
// (after redirects); hdr is the response header, for X-Robots-Tag.
func HTML(base *url.URL, body []byte, hdr http.Header) Page {
	p := Page{CanonicalURL: base.String()}
	p.NoIndex, p.NoFollow = robotsHeader(hdr)

	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return p
	}

	var (
		jsonld  [][]byte
		meta    = map[string]string{}
		videos  []*html.Node
		iframes []*html.Node
	)
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.DataAtom {
			case atom.Title:
				if p.Title == "" && n.FirstChild != nil {
					p.Title = clip(strings.TrimSpace(n.FirstChild.Data), maxTitle)
				}
			case atom.Meta:
				name := strings.ToLower(attr(n, "name"))
				prop := strings.ToLower(attr(n, "property"))
				content := attr(n, "content")
				if name == "robots" || name == "visionbot" {
					ni, nf := robotsDirectives(content)
					p.NoIndex = p.NoIndex || ni
					p.NoFollow = p.NoFollow || nf
				}
				for _, k := range []string{prop, name} {
					if k != "" {
						if _, seen := meta[k]; !seen {
							meta[k] = content
						}
					}
				}
			case atom.Link:
				rel := strings.ToLower(attr(n, "rel"))
				href := attr(n, "href")
				switch {
				case hasToken(rel, "canonical"):
					if u := resolve(base, href); u != "" && sameSite(base, u) {
						p.CanonicalURL = u
					}
				case hasToken(rel, "alternate") && strings.EqualFold(attr(n, "type"), "application/json+oembed"):
					if u := resolve(base, href); u != "" && p.OEmbedURL == "" {
						p.OEmbedURL = u
					}
				}
			case atom.Script:
				if strings.EqualFold(strings.TrimSpace(attr(n, "type")), "application/ld+json") && n.FirstChild != nil {
					jsonld = append(jsonld, []byte(n.FirstChild.Data))
				}
			case atom.Video:
				videos = append(videos, n)
			case atom.Iframe:
				iframes = append(iframes, n)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	if u := meta["og:url"]; u != "" && p.CanonicalURL == base.String() {
		if r := resolve(base, u); r != "" && sameSite(base, r) {
			p.CanonicalURL = r
		}
	}

	// Priority: JSON-LD, then OpenGraph/Twitter, then <video>, then iframes.
	var v *Video
	for _, raw := range jsonld {
		if v = fromJSONLD(base, raw); v != nil {
			break
		}
	}
	og := fromMeta(base, meta)
	switch {
	case v == nil && og != nil:
		v = og
	case v != nil && og != nil:
		fillFrom(v, og)
	}
	if v == nil {
		for _, n := range videos {
			if v = fromVideoTag(base, n); v != nil {
				break
			}
		}
	}
	if v == nil {
		for _, n := range iframes {
			if v = fromIframe(base, n); v != nil {
				break
			}
		}
	}
	if v != nil {
		// Plain descriptive meta tags fill any gaps, whichever source won.
		v.Description = firstNonEmpty(v.Description, meta["og:description"], meta["twitter:description"], meta["description"])
		v.ThumbnailURL = firstNonEmpty(v.ThumbnailURL,
			resolve(base, firstNonEmpty(meta["og:image:secure_url"], meta["og:image"], meta["twitter:image"])))
		// Captions from <track> elements apply whichever source won.
		for _, n := range videos {
			v.Captions = append(v.Captions, tracks(base, n)...)
		}
		v.Captions = dedupeCaptions(v.Captions)
		if v.Title == "" {
			v.Title = firstNonEmpty(meta["og:title"], meta["twitter:title"], p.Title)
		}
		v.Title = clip(v.Title, maxTitle)
		v.Description = clip(v.Description, maxDescription)
		p.Video = v
	}
	return p
}

// ---------- JSON-LD ----------

var videoTypes = map[string]bool{
	"VideoObject": true, "Movie": true, "TVEpisode": true, "Episode": true,
	"Clip": true, "MusicVideoObject": true, "TVSeason": false,
}

func fromJSONLD(base *url.URL, raw []byte) *Video {
	var data any
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		return nil
	}
	var found *Video
	visitObjects(data, 0, func(o map[string]any) bool {
		t := schemaType(o)
		if !videoTypes[t] {
			return false
		}
		v := videoFromObject(base, o, t)
		if v == nil {
			return false
		}
		found = v
		return true
	})
	return found
}

// visitObjects walks objects (including @graph and arrays) depth-first until fn returns true.
func visitObjects(x any, depth int, fn func(map[string]any) bool) bool {
	if depth > 6 {
		return false
	}
	switch t := x.(type) {
	case []any:
		for _, e := range t {
			if visitObjects(e, depth+1, fn) {
				return true
			}
		}
	case map[string]any:
		if fn(t) {
			return true
		}
		if g, ok := t["@graph"]; ok {
			return visitObjects(g, depth+1, fn)
		}
	}
	return false
}

func schemaType(o map[string]any) string {
	switch t := o["@type"].(type) {
	case string:
		return strings.TrimPrefix(t, "schema:")
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok && videoTypes[s] {
				return s
			}
		}
	}
	return ""
}

func videoFromObject(base *url.URL, o map[string]any, t string) *Video {
	v := &Video{Via: ViaJSONLD, SchemaType: t, ExternalIDs: map[string]string{}}
	v.Title = str(o["name"])
	v.Description = str(o["description"])
	v.UploadDate = firstNonEmpty(str(o["uploadDate"]), str(o["datePublished"]))
	v.DurationSec = parseISODuration(str(o["duration"]))
	v.ThumbnailURL = resolve(base, imageURL(o["thumbnailUrl"]))
	if v.ThumbnailURL == "" {
		v.ThumbnailURL = resolve(base, imageURL(o["image"]))
	}
	v.EmbedURL = resolve(base, str(o["embedUrl"]))
	v.ContentURL = resolve(base, str(o["contentUrl"]))
	v.Language = language(o["inLanguage"])
	for _, s := range strs(o["sameAs"]) {
		addExternalID(v.ExternalIDs, s)
	}
	addExternalID(v.ExternalIDs, str(o["url"]))
	addExternalID(v.ExternalIDs, str(o["@id"]))
	for _, c := range objs(o["caption"]) {
		if u := resolve(base, str(c["contentUrl"])); isCaptionURL(u, str(c["encodingFormat"])) {
			v.Captions = append(v.Captions, Caption{URL: u, Lang: language(c["inLanguage"]), Kind: "captions"})
		}
	}

	// A Movie or episode page often carries its playable media as a nested
	// VideoObject in "video" (the work itself) or "trailer".
	if t != "VideoObject" && t != "Clip" && t != "MusicVideoObject" && v.EmbedURL == "" && v.ContentURL == "" {
		for _, key := range []string{"video", "trailer"} {
			for _, sub := range objs(o[key]) {
				nested := videoFromObject(base, sub, "VideoObject")
				if nested == nil {
					continue
				}
				nested.SchemaType = t
				nested.Trailer = key == "trailer"
				for k, id := range v.ExternalIDs {
					if _, ok := nested.ExternalIDs[k]; !ok {
						nested.ExternalIDs[k] = id
					}
				}
				if key == "video" && nested.Title == "" {
					nested.Title = v.Title
				}
				return nested
			}
		}
	}
	if v.EmbedURL == "" && v.ContentURL == "" && t != "VideoObject" {
		return nil // a Movie page without playable media is metadata, not a route
	}
	if strings.Contains(strings.ToLower(v.Title), "trailer") {
		v.Trailer = true
	}
	return v
}

var (
	imdbRE     = regexp.MustCompile(`(?i)imdb\.com/title/(tt\d{7,10})`)
	wikidataRE = regexp.MustCompile(`(?i)wikidata\.org/(?:wiki|entity)/(Q\d+)`)
	tmdbRE     = regexp.MustCompile(`(?i)themoviedb\.org/(movie|tv)/(\d+)`)
)

func addExternalID(ids map[string]string, s string) {
	if m := imdbRE.FindStringSubmatch(s); m != nil {
		ids["imdb"] = strings.ToLower(m[1])
	}
	if m := wikidataRE.FindStringSubmatch(s); m != nil {
		ids["wikidata"] = strings.ToUpper(m[1])
	}
	if m := tmdbRE.FindStringSubmatch(s); m != nil {
		ids["tmdb_"+strings.ToLower(m[1])] = m[2]
	}
}

// ---------- OpenGraph / Twitter ----------

func fromMeta(base *url.URL, m map[string]string) *Video {
	ogType := strings.ToLower(m["og:type"])
	embed, content := "", ""
	for _, k := range []string{"og:video:secure_url", "og:video:url", "og:video"} {
		u := resolve(base, m[k])
		if u == "" {
			continue
		}
		vt := strings.ToLower(m["og:video:type"])
		if strings.HasPrefix(vt, "video/") || strings.HasPrefix(vt, "application/x-mpegurl") || mediaExt(u) {
			content = firstNonEmpty(content, u)
		} else {
			embed = firstNonEmpty(embed, u)
		}
	}
	if tp := resolve(base, m["twitter:player"]); tp != "" {
		embed = firstNonEmpty(embed, tp)
	}
	if embed == "" && content == "" && !strings.HasPrefix(ogType, "video") {
		return nil
	}
	if embed == "" && content == "" {
		return nil // og:type video.* alone does not say where to play it
	}
	v := &Video{
		Via:          ViaOpenGraph,
		Title:        firstNonEmpty(m["og:title"], m["twitter:title"]),
		Description:  firstNonEmpty(m["og:description"], m["twitter:description"], m["description"]),
		ThumbnailURL: resolve(base, firstNonEmpty(m["og:image:secure_url"], m["og:image"], m["twitter:image"])),
		EmbedURL:     embed,
		ContentURL:   content,
		UploadDate:   m["video:release_date"],
		ExternalIDs:  map[string]string{},
	}
	if d, err := strconv.Atoi(strings.TrimSpace(m["video:duration"])); err == nil && d > 0 {
		v.DurationSec = d
	}
	switch ogType {
	case "video.movie":
		v.SchemaType = "Movie"
	case "video.episode":
		v.SchemaType = "TVEpisode"
	default:
		v.SchemaType = "VideoObject"
	}
	return v
}

// fillFrom copies fields that v lacks from other.
func fillFrom(v, other *Video) {
	v.Title = firstNonEmpty(v.Title, other.Title)
	v.Description = firstNonEmpty(v.Description, other.Description)
	v.ThumbnailURL = firstNonEmpty(v.ThumbnailURL, other.ThumbnailURL)
	v.EmbedURL = firstNonEmpty(v.EmbedURL, other.EmbedURL)
	v.ContentURL = firstNonEmpty(v.ContentURL, other.ContentURL)
	v.UploadDate = firstNonEmpty(v.UploadDate, other.UploadDate)
	if v.DurationSec == 0 {
		v.DurationSec = other.DurationSec
	}
}

// ---------- <video> and <iframe> ----------

func fromVideoTag(base *url.URL, n *html.Node) *Video {
	src := resolve(base, attr(n, "src"))
	for c := n.FirstChild; c != nil && src == ""; c = c.NextSibling {
		if c.Type == html.ElementNode && c.DataAtom == atom.Source {
			src = resolve(base, attr(c, "src"))
		}
	}
	if src == "" || strings.HasPrefix(src, "blob:") {
		return nil
	}
	return &Video{
		Via: ViaVideoTag, SchemaType: "VideoObject", ContentURL: src,
		ThumbnailURL: resolve(base, attr(n, "poster")), ExternalIDs: map[string]string{},
	}
}

func tracks(base *url.URL, n *html.Node) []Caption {
	var out []Caption
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || c.DataAtom != atom.Track {
			continue
		}
		kind := strings.ToLower(attr(c, "kind"))
		if kind == "" {
			kind = "subtitles" // HTML default
		}
		if kind != "captions" && kind != "subtitles" {
			continue
		}
		if u := resolve(base, attr(c, "src")); u != "" {
			out = append(out, Caption{URL: u, Lang: strings.ToLower(attr(c, "srclang")), Kind: kind})
		}
	}
	return out
}

// playerPatterns match embeddable players from well-known hosts. PeerTube
// instances live on arbitrary domains but share the /videos/embed/ path.
var playerPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^https://(www\.)?youtube(-nocookie)?\.com/embed/[\w-]{11}`),
	regexp.MustCompile(`^https://player\.vimeo\.com/video/\d+`),
	regexp.MustCompile(`^https://archive\.org/embed/[\w.-]+`),
	regexp.MustCompile(`^https://(www\.)?dailymotion\.com/embed/video/\w+`),
	regexp.MustCompile(`^https://[^/]+/videos/embed/[\w-]+`),
}

// IsPlayerURL reports whether u is a recognised embeddable player URL.
func IsPlayerURL(u string) bool {
	for _, re := range playerPatterns {
		if re.MatchString(u) {
			return true
		}
	}
	return false
}

func fromIframe(base *url.URL, n *html.Node) *Video {
	src := resolve(base, firstNonEmpty(attr(n, "src"), attr(n, "data-src")))
	if src == "" || !IsPlayerURL(src) {
		return nil
	}
	return &Video{
		Via: ViaIframe, SchemaType: "VideoObject", EmbedURL: src,
		Title: attr(n, "title"), ExternalIDs: map[string]string{},
	}
}

// ---------- robots directives ----------

func robotsHeader(h http.Header) (noindex, nofollow bool) {
	for _, v := range h.Values("X-Robots-Tag") {
		// Values may be scoped to a bot: "visionbot: noindex" or "googlebot: none".
		if bot, rest, ok := strings.Cut(v, ":"); ok && !strings.ContainsAny(bot, ",= ") {
			if !strings.EqualFold(strings.TrimSpace(bot), "visionbot") {
				continue
			}
			v = rest
		}
		ni, nf := robotsDirectives(v)
		noindex, nofollow = noindex || ni, nofollow || nf
	}
	return
}

func robotsDirectives(s string) (noindex, nofollow bool) {
	for _, d := range strings.Split(strings.ToLower(s), ",") {
		switch strings.TrimSpace(d) {
		case "noindex":
			noindex = true
		case "nofollow":
			nofollow = true
		case "none":
			noindex, nofollow = true, true
		}
	}
	return
}

// ---------- helpers ----------

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return strings.TrimSpace(a.Val)
		}
	}
	return ""
}

func hasToken(list, tok string) bool {
	for _, f := range strings.Fields(list) {
		if f == tok {
			return true
		}
	}
	return false
}

// resolve makes ref absolute against base and keeps only http(s) URLs.
func resolve(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || len(ref) > 2048 {
		return ""
	}
	if strings.HasPrefix(ref, "//") {
		ref = "https:" + ref
	}
	u, err := base.Parse(ref)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	u.Fragment = ""
	return u.String()
}

func sameSite(base *url.URL, other string) bool {
	u, err := url.Parse(other)
	if err != nil {
		return false
	}
	a, b := strings.TrimPrefix(base.Hostname(), "www."), strings.TrimPrefix(u.Hostname(), "www.")
	return strings.EqualFold(a, b)
}

func str(x any) string {
	switch t := x.(type) {
	case string:
		return strings.TrimSpace(html.UnescapeString(t))
	case []any:
		for _, e := range t {
			if s := str(e); s != "" {
				return s
			}
		}
	case map[string]any:
		return firstNonEmpty(str(t["@value"]), str(t["url"]), str(t["@id"]), str(t["name"]))
	case json.Number:
		return t.String()
	}
	return ""
}

func strs(x any) []string {
	switch t := x.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, e := range t {
			if s := str(e); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func objs(x any) []map[string]any {
	switch t := x.(type) {
	case map[string]any:
		return []map[string]any{t}
	case []any:
		var out []map[string]any
		for _, e := range t {
			if m, ok := e.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func imageURL(x any) string {
	switch t := x.(type) {
	case map[string]any:
		return firstNonEmpty(str(t["url"]), str(t["contentUrl"]))
	default:
		return str(x)
	}
}

func language(x any) string {
	switch t := x.(type) {
	case map[string]any:
		return strings.ToLower(firstNonEmpty(str(t["alternateName"]), str(t["name"])))
	default:
		return strings.ToLower(str(x))
	}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

// clip collapses whitespace and limits s to n characters (runes).
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

var mediaExts = []string{".mp4", ".m4v", ".webm", ".mov", ".mkv", ".m3u8", ".mpd", ".ts", ".ogv", ".mp3", ".ogg", ".m4a"}

// mediaExt reports whether u's path ends in a media file extension.
func mediaExt(u string) bool {
	p, err := url.Parse(u)
	if err != nil {
		return false
	}
	path := strings.ToLower(p.Path)
	for _, e := range mediaExts {
		if strings.HasSuffix(path, e) {
			return true
		}
	}
	return false
}

// IsMediaURL reports whether a URL points at a media file VISION must never fetch.
func IsMediaURL(u string) bool { return mediaExt(u) }

func isCaptionURL(u, format string) bool {
	if u == "" {
		return false
	}
	l := strings.ToLower(u)
	return strings.Contains(format, "vtt") || strings.Contains(format, "srt") ||
		strings.HasSuffix(l, ".vtt") || strings.HasSuffix(l, ".srt")
}

func dedupeCaptions(cs []Caption) []Caption {
	seen := map[string]bool{}
	var out []Caption
	for _, c := range cs {
		if !seen[c.URL] {
			seen[c.URL] = true
			out = append(out, c)
		}
	}
	return out
}

var isoDurRE = regexp.MustCompile(`^P(?:(\d+(?:\.\d+)?)D)?(?:T(?:(\d+(?:\.\d+)?)H)?(?:(\d+(?:\.\d+)?)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)

// parseISODuration converts an ISO 8601 duration such as "PT1H32M5S" to seconds.
func parseISODuration(s string) int {
	m := isoDurRE.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(s)))
	if m == nil || s == "P" || s == "PT" {
		return 0
	}
	mult := []float64{86400, 3600, 60, 1}
	total := 0.0
	for i, part := range m[1:] {
		if part != "" {
			f, _ := strconv.ParseFloat(part, 64)
			total += f * mult[i]
		}
	}
	return int(total + 0.5)
}
