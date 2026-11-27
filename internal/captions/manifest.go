package captions

import (
	"bytes"
	"encoding/xml"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Track is a subtitle track referenced by a manifest.
type Track struct {
	URL  string
	Lang string
	Name string
	// Segmented is true for HLS media playlists (a list of WebVTT segments)
	// and false for a single caption file.
	Segmented bool
}

// ---------- HLS ----------

var attrRE = regexp.MustCompile(`([A-Z0-9-]+)=("[^"]*"|[^,]*)`)

func hlsAttrs(line string) map[string]string {
	out := map[string]string{}
	for _, m := range attrRE.FindAllStringSubmatch(line, -1) {
		out[m[1]] = strings.Trim(m[2], `"`)
	}
	return out
}

// HLSSubtitles lists the SUBTITLES renditions of an HLS master playlist.
func HLSSubtitles(master []byte, base *url.URL) []Track {
	var out []Track
	for _, line := range strings.Split(string(master), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			continue
		}
		a := hlsAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
		if a["TYPE"] != "SUBTITLES" || a["URI"] == "" {
			continue
		}
		if u := resolveRef(base, a["URI"]); u != "" {
			out = append(out, Track{URL: u, Lang: strings.ToLower(a["LANGUAGE"]), Name: a["NAME"], Segmented: true})
		}
	}
	return out
}

// textSegmentExts are the only segment types read from a subtitle playlist.
// fMP4 subtitle segments (.m4s, .mp4) and transport streams are never fetched.
var textSegmentExts = []string{".vtt", ".webvtt", ".srt"}

// HLSSegments lists the WebVTT segments of a subtitle media playlist. It
// returns nothing if the playlist uses any non-text segment, so a mislabelled
// audio or video playlist can never lead to media being fetched.
func HLSSegments(media []byte, base *url.URL) []string {
	var segs []string
	for _, line := range strings.Split(string(media), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		u := resolveRef(base, line)
		if u == "" {
			return nil
		}
		p, _ := url.Parse(u)
		path := strings.ToLower(p.Path)
		ok := false
		for _, ext := range textSegmentExts {
			if strings.HasSuffix(path, ext) {
				ok = true
			}
		}
		if !ok {
			return nil
		}
		segs = append(segs, u)
		if len(segs) > 5000 {
			return nil
		}
	}
	return segs
}

var tsMapRE = regexp.MustCompile(`X-TIMESTAMP-MAP=([^\r\n]*)`)

// SegmentOffsetMs reads a WebVTT segment's X-TIMESTAMP-MAP header and returns
// the presentation offset in milliseconds (MPEGTS/90 minus LOCAL), or 0.
func SegmentOffsetMs(body []byte) int {
	m := tsMapRE.FindSubmatch(body[:min(len(body), 512)])
	if m == nil {
		return 0
	}
	var mpegts, local int
	for _, part := range strings.Split(string(m[1]), ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), ":")
		switch strings.ToUpper(k) {
		case "MPEGTS":
			n, _ := strconv.Atoi(v)
			mpegts = n / 90 // 90 kHz clock to ms
		case "LOCAL":
			local, _ = parseClock(v)
		}
	}
	return mpegts - local
}

// JoinSegments parses WebVTT segments and places their cues on one timeline.
// Offsets are normalised so the earliest segment starts at its own times:
// without the video's first timestamp, that is the best available anchor.
func JoinSegments(bodies [][]byte) []Cue {
	offsets := make([]int, len(bodies))
	minOff := 0
	for i, b := range bodies {
		offsets[i] = SegmentOffsetMs(b)
		if i == 0 || offsets[i] < minOff {
			minOff = offsets[i]
		}
	}
	var all []Cue
	for i, b := range bodies {
		cues, err := parseTimed(b)
		if err != nil {
			continue
		}
		shift := offsets[i] - minOff
		for _, c := range cues {
			c.StartMs += shift
			c.EndMs += shift
			all = append(all, c)
		}
	}
	return Clean(all)
}

// ---------- DASH ----------

// DASHSubtitles lists single-file text tracks (WebVTT or TTML) in an MPD.
// Segmented text tracks (SegmentTemplate) are not supported yet.
func DASHSubtitles(mpd []byte, base *url.URL) []Track {
	dec := xml.NewDecoder(bytes.NewReader(mpd))
	dec.Strict = false
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }

	type level struct {
		name string
		base *url.URL
		text bool
		lang string
	}
	stack := []level{{name: "", base: base}}
	var out []Track
	var inBaseURL bool
	var baseText strings.Builder

	cur := func() *level { return &stack[len(stack)-1] }
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			parent := *cur()
			lv := level{name: name, base: parent.base, text: parent.text, lang: parent.lang}
			attr := map[string]string{}
			for _, a := range t.Attr {
				attr[a.Name.Local] = a.Value
			}
			if name == "AdaptationSet" || name == "Representation" {
				mt := strings.ToLower(attr["mimeType"])
				if attr["contentType"] == "text" || mt == "text/vtt" || mt == "application/ttml+xml" {
					lv.text = true
				}
				if mt == "application/mp4" || strings.HasPrefix(mt, "video/") || strings.HasPrefix(mt, "audio/") {
					lv.text = false // fMP4 or media: never fetched
				}
				if attr["lang"] != "" {
					lv.lang = strings.ToLower(attr["lang"])
				}
			}
			if name == "BaseURL" {
				inBaseURL = true
				baseText.Reset()
			}
			stack = append(stack, lv)
		case xml.CharData:
			if inBaseURL {
				baseText.Write(t)
			}
		case xml.EndElement:
			stack = stack[:len(stack)-1]
			if t.Name.Local == "BaseURL" {
				inBaseURL = false
				ref := strings.TrimSpace(baseText.String())
				parent := cur()
				if u := resolveRef(parent.base, ref); u != "" {
					pu, _ := url.Parse(u)
					if parent.name == "Representation" && parent.text {
						if Detect(nil, pu.Path) != "" {
							out = append(out, Track{URL: u, Lang: parent.lang})
						}
					} else {
						parent.base = pu // BaseURL at MPD, Period or AdaptationSet level
					}
				}
			}
		}
	}
	return out
}

func resolveRef(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	var u *url.URL
	var err error
	if base != nil {
		u, err = base.Parse(ref)
	} else {
		u, err = url.Parse(ref)
	}
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	u.Fragment = ""
	return u.String()
}
