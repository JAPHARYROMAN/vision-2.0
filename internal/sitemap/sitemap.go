// Package sitemap parses XML sitemaps and sitemap indexes, including Google's
// video sitemap extension (https://www.google.com/schemas/sitemap-video/1.1),
// which describes videos without VISION having to fetch each page.
package sitemap

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"errors"
	"io"
	"strconv"
	"strings"
)

// MaxURLs is the protocol limit of URLs per sitemap file.
const MaxURLs = 50000

// MaxBytes is the protocol limit of a sitemap's uncompressed size.
const MaxBytes = 50 << 20

// Video is one <video:video> entry.
type Video struct {
	Title           string
	Description     string
	ThumbnailLoc    string
	ContentLoc      string // recorded only, never fetched
	PlayerLoc       string // embeddable player URL
	DurationSec     int
	PublicationDate string
	FamilyFriendly  *bool
	Live            bool
	Restriction     *Restriction // country allow/deny list, if any
}

// Restriction is <video:restriction relationship="allow|deny">US CA</video:restriction>.
type Restriction struct {
	Allow     bool
	Countries []string
}

// URL is one <url> entry.
type URL struct {
	Loc     string
	LastMod string
	Videos  []Video
}

// Result is a parsed sitemap or sitemap index.
type Result struct {
	IsIndex  bool
	Sitemaps []string // child sitemaps of an index
	URLs     []URL
}

// ErrNotSitemap is returned when the document is not a sitemap.
var ErrNotSitemap = errors.New("sitemap: not a sitemap document")

// Decompress returns body, gunzipped if it is gzip data, capped at MaxBytes.
func Decompress(body []byte) ([]byte, error) {
	if len(body) < 2 || body[0] != 0x1f || body[1] != 0x8b {
		return body, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	out, err := io.ReadAll(io.LimitReader(zr, MaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(out) > MaxBytes {
		return nil, errors.New("sitemap: uncompressed size exceeds 50 MiB")
	}
	return out, nil
}

// Parse reads a sitemap or sitemap index. Namespaces are matched by local
// element name, because real-world sitemaps vary their prefixes.
func Parse(body []byte) (Result, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = false
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }

	var (
		res      Result
		root     string
		stack    []string
		cur      *URL
		vid      *Video
		restrict *Restriction
		text     strings.Builder
	)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if root == "" {
				return Result{}, ErrNotSitemap
			}
			break // keep what parsed before the error
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			if root == "" {
				root = name
				if root != "urlset" && root != "sitemapindex" {
					return Result{}, ErrNotSitemap
				}
				res.IsIndex = root == "sitemapindex"
			}
			stack = append(stack, name)
			text.Reset()
			switch {
			case name == "url" && root == "urlset":
				if len(res.URLs) >= MaxURLs {
					return res, nil
				}
				cur = &URL{}
			case name == "video" && cur != nil:
				vid = &Video{}
			case name == "restriction" && vid != nil:
				restrict = &Restriction{}
				for _, a := range t.Attr {
					if strings.EqualFold(a.Name.Local, "relationship") {
						restrict.Allow = strings.EqualFold(a.Value, "allow")
					}
				}
			}
		case xml.CharData:
			text.Write(t)
		case xml.EndElement:
			name := strings.ToLower(t.Name.Local)
			val := strings.TrimSpace(text.String())
			text.Reset()
			parent := ""
			if len(stack) >= 2 {
				parent = stack[len(stack)-2]
			}
			switch {
			case vid != nil && name != "video":
				setVideoField(vid, restrict, name, val)
				if name == "restriction" && restrict != nil {
					vid.Restriction, restrict = restrict, nil
				}
			case name == "video" && vid != nil && cur != nil:
				cur.Videos = append(cur.Videos, *vid)
				vid = nil
			case name == "loc" && parent == "url" && cur != nil:
				cur.Loc = val
			case name == "lastmod" && parent == "url" && cur != nil:
				cur.LastMod = val
			case name == "url" && cur != nil:
				if cur.Loc != "" {
					res.URLs = append(res.URLs, *cur)
				}
				cur = nil
			case name == "loc" && parent == "sitemap" && res.IsIndex:
				if val != "" && len(res.Sitemaps) < MaxURLs {
					res.Sitemaps = append(res.Sitemaps, val)
				}
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if root == "" {
		return Result{}, ErrNotSitemap
	}
	return res, nil
}

func setVideoField(v *Video, r *Restriction, name, val string) {
	switch name {
	case "title":
		v.Title = val
	case "description":
		v.Description = val
	case "thumbnail_loc":
		v.ThumbnailLoc = val
	case "content_loc":
		v.ContentLoc = val
	case "player_loc":
		v.PlayerLoc = val
	case "duration":
		if d, err := strconv.Atoi(val); err == nil && d > 0 {
			v.DurationSec = d
		}
	case "publication_date":
		v.PublicationDate = val
	case "family_friendly":
		b := !strings.EqualFold(val, "no")
		v.FamilyFriendly = &b
	case "live":
		v.Live = strings.EqualFold(val, "yes")
	case "restriction":
		if r != nil {
			for _, c := range strings.Fields(strings.ToUpper(val)) {
				if len(c) == 2 {
					r.Countries = append(r.Countries, c)
				}
			}
		}
	}
}
