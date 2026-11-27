// Package captions parses public caption and subtitle files into timed cues
// (BUILD-PLAN A4): WebVTT, SubRip (SRT) and TTML, plus the subtitle tracks
// referenced by HLS and DASH manifests. Manifests are text; VISION reads them
// only to find subtitle tracks and never follows audio or video segments (Law 3).
package captions

import (
	"bytes"
	"encoding/xml"
	"errors"
	"html"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Cue is one timed caption.
type Cue struct {
	StartMs int
	EndMs   int
	Text    string
}

// Format identifies a caption file type.
type Format string

const (
	VTT  Format = "VTT"
	SRT  Format = "SRT"
	TTML Format = "TTML"
)

// ErrUnknownFormat is returned when a body is not a recognised caption format.
var ErrUnknownFormat = errors.New("captions: unknown format")

// MaxCues bounds one track (a 10-hour stream at one cue per second).
const MaxCues = 36000

// Detect guesses the format from the body, falling back to the file name.
func Detect(body []byte, name string) Format {
	b := bytes.TrimLeft(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")), " \t\r\n")
	switch {
	case bytes.HasPrefix(b, []byte("WEBVTT")):
		return VTT
	case bytes.HasPrefix(b, []byte("<?xml")) || bytes.HasPrefix(b, []byte("<tt")):
		if bytes.Contains(b[:min(len(b), 2048)], []byte("<tt")) {
			return TTML
		}
	}
	n := strings.ToLower(name)
	switch {
	case strings.HasSuffix(n, ".vtt"):
		return VTT
	case strings.HasSuffix(n, ".srt"):
		return SRT
	case strings.HasSuffix(n, ".ttml"), strings.HasSuffix(n, ".dfxp"), strings.HasSuffix(n, ".xml"):
		return TTML
	}
	if srtTimeRE.Match(b[:min(len(b), 512)]) {
		return SRT
	}
	return ""
}

// Parse decodes a caption file in the given (or detected) format and returns
// clean, ordered cues.
func Parse(body []byte, format Format) ([]Cue, error) {
	if format == "" {
		format = Detect(body, "")
	}
	if !utf8.Valid(body) {
		body = []byte(strings.ToValidUTF8(string(body), " "))
	}
	var cues []Cue
	var err error
	switch format {
	case VTT, SRT:
		cues, err = parseTimed(body)
	case TTML:
		cues, err = parseTTML(body)
	default:
		return nil, ErrUnknownFormat
	}
	if err != nil {
		return nil, err
	}
	return Clean(cues), nil
}

// VTT and SRT share a shape: a timing line, then text lines, then a blank line.
// VTT uses "." before milliseconds and SRT uses ","; hours are optional in VTT.
var (
	timingRE  = regexp.MustCompile(`^\s*((?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3})\s+-->\s+((?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3})`)
	srtTimeRE = regexp.MustCompile(`\d{2}:\d{2}:\d{2},\d{3}\s+-->`)
)

func parseTimed(body []byte) ([]Cue, error) {
	text := strings.ReplaceAll(strings.ReplaceAll(string(body), "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(text, "\n")
	var cues []Cue
	for i := 0; i < len(lines); i++ {
		m := timingRE.FindStringSubmatch(lines[i])
		if m == nil {
			// Skip NOTE, STYLE and REGION blocks entirely.
			if strings.HasPrefix(lines[i], "NOTE") || strings.HasPrefix(lines[i], "STYLE") || strings.HasPrefix(lines[i], "REGION") {
				for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
					i++
				}
			}
			continue
		}
		start, ok1 := parseClock(m[1])
		end, ok2 := parseClock(m[2])
		if !ok1 || !ok2 {
			continue
		}
		var buf []string
		for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
			i++
			if timingRE.MatchString(lines[i]) { // malformed file without blank separators
				i--
				break
			}
			buf = append(buf, lines[i])
		}
		cues = append(cues, Cue{StartMs: start, EndMs: end, Text: strings.Join(buf, " ")})
		if len(cues) >= MaxCues {
			break
		}
	}
	if len(cues) == 0 {
		return nil, ErrUnknownFormat
	}
	return cues, nil
}

// parseClock reads "01:02:03.456", "02:03.456" or "01:02:03,4".
func parseClock(s string) (int, bool) {
	s = strings.Replace(s, ",", ".", 1)
	main, frac, _ := strings.Cut(s, ".")
	parts := strings.Split(main, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	total := 0
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return 0, false
		}
		total = total*60 + n
	}
	ms := 0
	if frac != "" {
		f := (frac + "00")[:3]
		ms, _ = strconv.Atoi(f)
	}
	return total*1000 + ms, true
}

// ---------- TTML ----------

func parseTTML(body []byte) ([]Cue, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = false
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	var (
		cues      []Cue
		inP       bool
		cur       Cue
		text      strings.Builder
		tickRate  = 10000000 // TTML default for "t" ticks when ttp:tickRate is absent
		frameRate = 30
	)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if len(cues) > 0 {
				break
			}
			return nil, ErrUnknownFormat
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch strings.ToLower(t.Name.Local) {
			case "tt":
				for _, a := range t.Attr {
					switch strings.ToLower(a.Name.Local) {
					case "tickrate":
						if n, err := strconv.Atoi(a.Value); err == nil && n > 0 {
							tickRate = n
						}
					case "framerate":
						if n, err := strconv.Atoi(a.Value); err == nil && n > 0 {
							frameRate = n
						}
					}
				}
			case "p":
				inP, cur = true, Cue{StartMs: -1, EndMs: -1}
				text.Reset()
				var dur = -1
				for _, a := range t.Attr {
					switch strings.ToLower(a.Name.Local) {
					case "begin":
						cur.StartMs = ttmlTime(a.Value, tickRate, frameRate)
					case "end":
						cur.EndMs = ttmlTime(a.Value, tickRate, frameRate)
					case "dur":
						dur = ttmlTime(a.Value, tickRate, frameRate)
					}
				}
				if cur.EndMs < 0 && cur.StartMs >= 0 && dur >= 0 {
					cur.EndMs = cur.StartMs + dur
				}
			case "br":
				if inP {
					text.WriteByte(' ')
				}
			}
		case xml.CharData:
			if inP {
				text.Write(t)
			}
		case xml.EndElement:
			if strings.ToLower(t.Name.Local) == "p" && inP {
				inP = false
				if cur.StartMs >= 0 {
					cur.Text = text.String()
					cues = append(cues, cur)
					if len(cues) >= MaxCues {
						return cues, nil
					}
				}
			}
		}
	}
	if len(cues) == 0 {
		return nil, ErrUnknownFormat
	}
	return cues, nil
}

var ttmlOffsetRE = regexp.MustCompile(`^(\d+(?:\.\d+)?)(h|m|s|ms|f|t)$`)

// ttmlTime reads clock times ("00:01:02.500", "00:01:02:12" with frames) and
// offset times ("62.5s", "1500ms", "15000000t").
func ttmlTime(v string, tickRate, frameRate int) int {
	v = strings.TrimSpace(v)
	if m := ttmlOffsetRE.FindStringSubmatch(v); m != nil {
		f, _ := strconv.ParseFloat(m[1], 64)
		switch m[2] {
		case "h":
			return int(f * 3600000)
		case "m":
			return int(f * 60000)
		case "s":
			return int(f * 1000)
		case "ms":
			return int(f)
		case "f":
			return int(f * 1000 / float64(frameRate))
		case "t":
			return int(f * 1000 / float64(tickRate))
		}
	}
	parts := strings.Split(v, ":")
	if len(parts) == 4 { // hh:mm:ss:frames
		ms, ok := parseClock(strings.Join(parts[:3], ":"))
		fr, err := strconv.Atoi(parts[3])
		if !ok || err != nil {
			return -1
		}
		return ms + fr*1000/frameRate
	}
	if ms, ok := parseClock(v); ok {
		return ms
	}
	if ms, ok := parseClock(v + ".000"); ok {
		return ms
	}
	return -1
}

// ---------- cleaning ----------

var (
	tagRE        = regexp.MustCompile(`<[^>]*>`)
	cueSettingRE = regexp.MustCompile(`\{\\[^}]*\}`) // SSA-style overrides found in some SRT files
	spaceRE      = regexp.MustCompile(`\s+`)
)

// Clean strips markup, decodes entities, drops empty and broken cues, sorts
// by time, and merges the rolling repeats produced by live and automatic
// captioning ("hello" / "hello world" / "hello world again").
func Clean(in []Cue) []Cue {
	out := make([]Cue, 0, len(in))
	for _, c := range in {
		t := tagRE.ReplaceAllString(c.Text, " ")
		t = cueSettingRE.ReplaceAllString(t, " ")
		t = html.UnescapeString(t)
		t = strings.TrimSpace(spaceRE.ReplaceAllString(t, " "))
		if !hasWordChar(t) || c.StartMs < 0 {
			continue // empty, or only punctuation such as "." from silence in automatic captions
		}
		if c.EndMs < c.StartMs {
			c.EndMs = c.StartMs
		}
		if r := []rune(t); len(r) > 1000 {
			t = string(r[:1000]) // by character, never splitting UTF-8
		}
		c.Text = t
		out = append(out, c)
	}
	// Stable insertion sort: input is nearly sorted already.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].StartMs < out[j-1].StartMs; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	merged := out[:0]
	for _, c := range out {
		if n := len(merged); n > 0 {
			prev := &merged[n-1]
			switch {
			case c.Text == prev.Text && c.StartMs <= prev.EndMs+1000:
				prev.EndMs = max(prev.EndMs, c.EndMs) // exact repeat: extend
				continue
			case strings.HasPrefix(c.Text, prev.Text) && c.StartMs <= prev.EndMs+1000 && c.StartMs-prev.StartMs < 10000:
				prev.Text, prev.EndMs = c.Text, max(prev.EndMs, c.EndMs) // rolling caption grew
				continue
			}
		}
		merged = append(merged, c)
	}
	return merged
}

// hasWordChar reports whether s contains any letter or digit, in any script.
func hasWordChar(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}
