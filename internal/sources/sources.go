// Package sources reads videos from open platforms with public APIs, so the
// crawler can index them without scraping each page (BUILD-PLAN A7):
//
//   - PeerTube: the joinpeertube.org instance index, then each instance's
//     local public videos.
//   - Internet Archive: the scrape API over a collection query.
//
// Every request goes through the caller's HTTP client (a netgate client) and
// the caller checks robots.txt before calling.
package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"vision/internal/ingest"
	"vision/internal/netgate"
)

const maxJSON = 8 << 20

func getJSON(ctx context.Context, client *http.Client, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &StatusError{Status: resp.StatusCode, URL: rawURL}
	}
	body, err := netgate.ReadLimited(resp.Body, maxJSON)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("sources: decode %s: %w", rawURL, err)
	}
	return nil
}

// StatusError is a non-200 API response.
type StatusError struct {
	Status int
	URL    string
}

func (e *StatusError) Error() string { return fmt.Sprintf("sources: %s returned %d", e.URL, e.Status) }

// ---------- PeerTube ----------

// PeerTubeIndexURL is the public instance directory.
const PeerTubeIndexURL = "https://instances.joinpeertube.org"

// PeerTubeInstances lists healthy instances, largest local libraries first.
func PeerTubeInstances(ctx context.Context, client *http.Client, indexURL string, limit int) ([]string, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var resp struct {
		Data []struct {
			Host string `json:"host"`
		} `json:"data"`
	}
	u := strings.TrimSuffix(indexURL, "/") + "/api/v1/instances?start=0&healthy=true&sort=-totalLocalVideos&count=" + strconv.Itoa(limit)
	if err := getJSON(ctx, client, u, &resp); err != nil {
		return nil, err
	}
	var hosts []string
	for _, d := range resp.Data {
		h := strings.ToLower(strings.TrimSpace(d.Host))
		if h != "" && !strings.ContainsAny(h, "/:@ ") {
			hosts = append(hosts, h)
		}
	}
	return hosts, nil
}

// PeerTubePageSize is how many videos one frontier visit reads.
const PeerTubePageSize = 100

// PeerTubeMaxBackfill caps how far back one instance is read, so one large
// instance cannot dominate the crawl.
const PeerTubeMaxBackfill = 5000

// PeerTubeVideosURL is the API path the crawler checks against robots.txt.
func PeerTubeVideosURL(instance string, start int) string {
	return fmt.Sprintf("%s/api/v1/videos?start=%d&count=%d&sort=-publishedAt&isLocal=true&nsfw=both",
		strings.TrimSuffix(instance, "/"), start, PeerTubePageSize)
}

type peerTubeVideo struct {
	UUID          string `json:"uuid"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	Duration      int    `json:"duration"`
	PublishedAt   string `json:"publishedAt"`
	URL           string `json:"url"`
	EmbedPath     string `json:"embedPath"`
	ThumbnailPath string `json:"thumbnailPath"`
	PreviewPath   string `json:"previewPath"`
	NSFW          bool   `json:"nsfw"`
	IsLive        bool   `json:"isLive"`
	IsLocal       bool   `json:"isLocal"`
	Language      struct {
		ID *string `json:"id"`
	} `json:"language"`
	Licence struct {
		ID *int `json:"id"`
	} `json:"licence"`
	Privacy struct {
		ID int `json:"id"`
	} `json:"privacy"`
	Channel struct {
		Name        string `json:"name"`
		Host        string `json:"host"`
		DisplayName string `json:"displayName"`
	} `json:"channel"`
}

// PeerTube licence 7 is "Public Domain Dedication".
const peerTubePublicDomain = 7

// PeerTubeVideos reads one page of an instance's local public videos. next is
// the start offset of the following page, or -1 when finished.
func PeerTubeVideos(ctx context.Context, client *http.Client, instance string, start int) (cands []ingest.Candidate, next int, err error) {
	var resp struct {
		Total int             `json:"total"`
		Data  []peerTubeVideo `json:"data"`
	}
	if err := getJSON(ctx, client, PeerTubeVideosURL(instance, start), &resp); err != nil {
		return nil, -1, err
	}
	base := strings.TrimSuffix(instance, "/")
	for _, v := range resp.Data {
		// Live streams are ephemeral, and only privacy 1 is public.
		if !v.IsLocal || v.IsLive || v.Privacy.ID != 1 || v.Name == "" || v.UUID == "" {
			continue
		}
		page := v.URL
		if !sameHost(page, base) {
			page = base + "/videos/watch/" + v.UUID
		}
		c := ingest.Candidate{
			PageURL:     page,
			Title:       v.Name,
			Description: v.Description,
			DurationSec: v.Duration,
			UploadDate:  v.PublishedAt,
			Via:         ingest.ViaPeerTube,
			AccessType:  ingest.AccessCreatorDirect,
		}
		if v.EmbedPath != "" {
			c.EmbedURL = base + v.EmbedPath
		}
		if p := firstNonEmpty(v.PreviewPath, v.ThumbnailPath); p != "" {
			c.ThumbnailURL = base + p
		}
		if v.Language.ID != nil {
			c.Language = strings.ToLower(*v.Language.ID)
		}
		if v.Channel.Name != "" && v.Channel.Host != "" {
			c.Creator, c.CreatorName = v.Channel.Name+"@"+v.Channel.Host, v.Channel.DisplayName
		}
		if v.Licence.ID != nil && *v.Licence.ID == peerTubePublicDomain {
			c.AccessType = ingest.AccessPublicDomain
		}
		ff := !v.NSFW
		c.FamilyFriendly = &ff
		cands = append(cands, c)
	}
	next = start + len(resp.Data)
	if len(resp.Data) == 0 || next >= resp.Total || next >= PeerTubeMaxBackfill {
		next = -1
	}
	return cands, next, nil
}

// ---------- Internet Archive ----------

// ArchiveBase is the Internet Archive origin.
const ArchiveBase = "https://archive.org"

// ArchiveScrapeURL builds a scrape-API URL for query, resuming at cursor.
func ArchiveScrapeURL(base, query, cursor string) string {
	q := url.Values{}
	q.Set("q", query)
	q.Set("fields", "identifier,title,description,runtime,licenseurl,language,creator")
	q.Set("count", "500")
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	return strings.TrimSuffix(base, "/") + "/services/search/v1/scrape?" + q.Encode()
}

// ArchiveKey is the stable frontier key for a query: only the query, so
// changing requested fields or page size never duplicates a queue entry.
func ArchiveKey(base, query string) string {
	return strings.TrimSuffix(base, "/") + "/services/search/v1/scrape?q=" + url.QueryEscape(query)
}

// ArchiveCollectionQuery is the default query for a collection of moving images.
func ArchiveCollectionQuery(collection string) string {
	return "collection:" + collection + " AND mediatype:movies"
}

type archiveItem struct {
	Identifier  string `json:"identifier"`
	Title       any    `json:"title"`
	Description any    `json:"description"`
	Runtime     any    `json:"runtime"`
	LicenseURL  any    `json:"licenseurl"`
	Language    any    `json:"language"`
	Creator     any    `json:"creator"`
}

var archiveIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// ArchiveItems reads one page of a scrape query. nextCursor is "" when finished.
func ArchiveItems(ctx context.Context, client *http.Client, base, query, cursor string) (cands []ingest.Candidate, nextCursor string, err error) {
	var resp struct {
		Items  []archiveItem `json:"items"`
		Cursor string        `json:"cursor"`
	}
	if err := getJSON(ctx, client, ArchiveScrapeURL(base, query, cursor), &resp); err != nil {
		return nil, "", err
	}
	base = strings.TrimSuffix(base, "/")
	for _, it := range resp.Items {
		title := strings.TrimSpace(text(it.Title))
		if title == "" || !archiveIDRE.MatchString(it.Identifier) {
			continue
		}
		id := it.Identifier
		c := ingest.Candidate{
			PageURL:      base + "/details/" + id,
			EmbedURL:     base + "/embed/" + id,
			ThumbnailURL: base + "/services/img/" + id,
			Title:        title,
			Description:  stripTags(text(it.Description)),
			DurationSec:  ParseRuntime(text(it.Runtime)),
			Language:     archiveLanguage(text(it.Language)),
			Creator:      strings.TrimSpace(text(it.Creator)),
			CreatorName:  strings.TrimSpace(text(it.Creator)),
			Via:          ingest.ViaArchive,
			AccessType:   ingest.AccessFree,
			Trailer:      strings.Contains(strings.ToLower(title), "trailer"),
		}
		// No UploadDate: IA's publicdate is when the item was uploaded, not when
		// the film was made, and would show a 1968 film as 2026.
		// Uploaders' licence claims are not verified; only an explicit public
		// domain mark is promoted, and only to an access label, never a link.
		if strings.Contains(strings.ToLower(text(it.LicenseURL)), "publicdomain") {
			c.AccessType = ingest.AccessPublicDomain
		}
		cands = append(cands, c)
	}
	return cands, resp.Cursor, nil
}

var (
	clockRE   = regexp.MustCompile(`^(?:(\d+):)?(\d{1,2}):(\d{2})(?:\.\d+)?$`)
	minutesRE = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*(?:min|mins|minutes|m)\b`)
)

// ParseRuntime reads "1:09:10", "58:30", "96 minutes" or "96 min" as seconds.
func ParseRuntime(s string) int {
	s = strings.TrimSpace(s)
	if m := clockRE.FindStringSubmatch(s); m != nil {
		h, _ := strconv.Atoi(m[1])
		mi, _ := strconv.Atoi(m[2])
		se, _ := strconv.Atoi(m[3])
		return h*3600 + mi*60 + se
	}
	if m := minutesRE.FindStringSubmatch(s); m != nil {
		f, _ := strconv.ParseFloat(m[1], 64)
		return int(f*60 + 0.5)
	}
	return 0
}

var isoLang = map[string]string{
	"eng": "en", "english": "en", "spa": "es", "spanish": "es", "fre": "fr", "fra": "fr", "french": "fr",
	"ger": "de", "deu": "de", "german": "de", "ita": "it", "italian": "it", "por": "pt", "portuguese": "pt",
	"rus": "ru", "russian": "ru", "jpn": "ja", "japanese": "ja", "chi": "zh", "zho": "zh", "chinese": "zh",
	"swa": "sw", "swahili": "sw", "ara": "ar", "arabic": "ar", "hin": "hi", "hindi": "hi",
}

func archiveLanguage(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) == 2 {
		return s
	}
	return isoLang[s]
}

// text flattens IA fields, which may be a string or a list of strings.
func text(x any) string {
	switch t := x.(type) {
	case string:
		return t
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return ""
}

var (
	tagRE        = regexp.MustCompile(`<[^>]*>`)
	spacePunctRE = regexp.MustCompile(`\s+([.,;:!?])`)
)

// stripTags removes HTML tags and tidies the whitespace they leave behind.
func stripTags(s string) string {
	s = strings.Join(strings.Fields(tagRE.ReplaceAllString(s, " ")), " ")
	return spacePunctRE.ReplaceAllString(s, "$1")
}

func sameHost(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && ua.Scheme == "https" && strings.EqualFold(ua.Host, ub.Host)
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// ---------- captions ----------

// CaptionRef is a caption file offered by a source's API.
type CaptionRef struct {
	URL  string
	Lang string
	Auto bool // machine transcription
}

var peertubeVideoRE = regexp.MustCompile(`^(https://[^/]+)/(?:videos/watch|w)/([\w-]{8,36})(?:[/?#]|$)`)

// PeerTubeVideoID splits a PeerTube watch URL into instance origin and video id.
func PeerTubeVideoID(pageURL string) (instance, id string, ok bool) {
	m := peertubeVideoRE.FindStringSubmatch(pageURL)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// PeerTubeCaptionsURL is the API path checked against robots.txt.
func PeerTubeCaptionsURL(instance, id string) string {
	return strings.TrimSuffix(instance, "/") + "/api/v1/videos/" + url.PathEscape(id) + "/captions"
}

// PeerTubeCaptions lists a video's caption files.
func PeerTubeCaptions(ctx context.Context, client *http.Client, instance, id string) ([]CaptionRef, error) {
	var resp struct {
		Data []struct {
			Language struct {
				ID string `json:"id"`
			} `json:"language"`
			Auto        bool   `json:"automaticallyGenerated"`
			CaptionPath string `json:"captionPath"`
			FileURL     string `json:"fileUrl"`
		} `json:"data"`
	}
	if err := getJSON(ctx, client, PeerTubeCaptionsURL(instance, id), &resp); err != nil {
		return nil, err
	}
	base := strings.TrimSuffix(instance, "/")
	var out []CaptionRef
	for _, d := range resp.Data {
		u := d.FileURL
		if u == "" && strings.HasPrefix(d.CaptionPath, "/") {
			u = base + d.CaptionPath
		}
		if !strings.HasPrefix(u, "https://") {
			continue
		}
		out = append(out, CaptionRef{URL: u, Lang: strings.ToLower(d.Language.ID), Auto: d.Auto})
	}
	return out, nil
}

var archiveDetailsRE = regexp.MustCompile(`^https://archive\.org/details/([A-Za-z0-9._-]{1,100})`)

// ArchiveIdentifier extracts the item identifier from a details URL.
func ArchiveIdentifier(pageURL string) (string, bool) {
	m := archiveDetailsRE.FindStringSubmatch(pageURL)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// ArchiveMetadataURL is the API path checked against robots.txt.
func ArchiveMetadataURL(base, id string) string {
	return strings.TrimSuffix(base, "/") + "/metadata/" + url.PathEscape(id)
}

// ArchiveCaptions lists an item's subtitle files (.srt, .vtt). Files named
// "*.asr.*" are the Archive's automatic transcriptions.
func ArchiveCaptions(ctx context.Context, client *http.Client, base, id string) ([]CaptionRef, error) {
	var resp struct {
		Files []struct {
			Name string `json:"name"`
		} `json:"files"`
		Metadata struct {
			Language any `json:"language"`
		} `json:"metadata"`
	}
	if err := getJSON(ctx, client, ArchiveMetadataURL(base, id), &resp); err != nil {
		return nil, err
	}
	lang := archiveLanguage(text(resp.Metadata.Language))
	var out []CaptionRef
	for _, f := range resp.Files {
		n := strings.ToLower(f.Name)
		if !strings.HasSuffix(n, ".srt") && !strings.HasSuffix(n, ".vtt") {
			continue
		}
		escaped := make([]string, 0, 4)
		for _, seg := range strings.Split(f.Name, "/") {
			escaped = append(escaped, url.PathEscape(seg))
		}
		out = append(out, CaptionRef{
			URL:  strings.TrimSuffix(base, "/") + "/download/" + url.PathEscape(id) + "/" + strings.Join(escaped, "/"),
			Lang: lang,
			Auto: strings.Contains(n, ".asr."),
		})
	}
	return out, nil
}
