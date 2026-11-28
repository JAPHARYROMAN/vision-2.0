// Package lookup finds the indexed video behind a page the user is watching,
// for the browser companion (BUILD-PLAN Phase 7; ADR 0010).
//
// The address in the browser rarely equals the indexed page URL exactly:
// PeerTube shows /w/<short id> for /videos/watch/<uuid>, YouTube adds t= and
// si=, archive.org adds file paths. Candidates lists the forms the index may
// hold, and Store.Route looks them all up in one query.
package lookup

import (
	"context"
	"errors"
	"math/big"
	"net/url"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Route is the indexed video behind a page.
type Route struct {
	RouteID     string `json:"routeId"`
	WorkID      string `json:"workId"`
	Title       string `json:"title"`
	Domain      string `json:"domain"`
	PageURL     string `json:"pageUrl"`
	Creator     string `json:"creator,omitempty"`
	CreatorName string `json:"creatorName,omitempty"`
	Alive       bool   `json:"alive"`
	CaptionCues int    `json:"captionCues"` // > 0 when "search this video" can find anything
}

// ErrNotIndexed means no indexed video matches the page.
var ErrNotIndexed = errors.New("lookup: page not indexed")

// Store looks pages up in the index.
type Store struct{ db *pgxpool.Pool }

// New returns a Store.
func New(db *pgxpool.Pool) *Store { return &Store{db: db} }

// Route returns the indexed video for a page address.
func (s *Store) Route(ctx context.Context, pageURL string) (Route, error) {
	var r Route
	cands := Candidates(pageURL)
	if len(cands) == 0 {
		return r, ErrNotIndexed
	}
	// The earliest candidate is the most specific form, so it wins ties.
	err := s.db.QueryRow(ctx, `
		SELECT r.id::text, w.id::text, w.title, r.source_domain, r.page_url,
		       COALESCE(w.metadata->>'creator', ''), COALESCE(w.metadata->>'creator_name', ''),
		       r.is_alive, r.caption_cues
		FROM unnest($1::text[]) WITH ORDINALITY AS c(url, ord)
		JOIN availability_routes r ON r.page_url = c.url
		JOIN canonical_works w ON w.id = r.work_id
		ORDER BY c.ord LIMIT 1`, cands).
		Scan(&r.RouteID, &r.WorkID, &r.Title, &r.Domain, &r.PageURL, &r.Creator, &r.CreatorName, &r.Alive, &r.CaptionCues)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotIndexed
	}
	return r, err
}

var (
	ytID        = regexp.MustCompile(`^[\w-]{11}$`)
	uuidRE      = regexp.MustCompile(`^[0-9a-fA-F]{8}-?[0-9a-fA-F]{4}-?[0-9a-fA-F]{4}-?[0-9a-fA-F]{4}-?[0-9a-fA-F]{12}$`)
	shortUUIDRE = regexp.MustCompile(`^[1-9a-km-zA-HJ-NP-Z]{20,23}$`)
)

// Candidates returns the page URLs the index may hold for an address, most
// specific first. It returns nil for anything but a plain http(s) URL.
func Candidates(raw string) []string {
	if len(raw) > 2048 {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return nil
	}
	u.Fragment, u.RawFragment = "", ""
	u.Host = strings.ToLower(u.Host)
	host := strings.TrimPrefix(u.Hostname(), "www.")

	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	origin := u.Scheme + "://" + u.Host

	switch {
	case host == "youtube.com" || host == "m.youtube.com" || host == "youtu.be" || host == "youtube-nocookie.com":
		id := ""
		switch {
		case host == "youtu.be":
			id = strings.Trim(u.Path, "/")
		case u.Path == "/watch":
			id = u.Query().Get("v")
		case strings.HasPrefix(u.Path, "/shorts/"), strings.HasPrefix(u.Path, "/embed/"), strings.HasPrefix(u.Path, "/live/"):
			id = strings.SplitN(strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(u.Path, "/shorts/"), "/embed/"), "/live/"), "/", 2)[0]
		}
		if ytID.MatchString(id) {
			add("https://www.youtube.com/watch?v=" + id)
			add("https://youtube.com/watch?v=" + id)
			add("https://youtu.be/" + id)
		}
		return out
	case host == "archive.org":
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 2 && (parts[0] == "details" || parts[0] == "embed") && parts[1] != "" {
			add("https://archive.org/details/" + parts[1])
		}
		return out
	}

	// PeerTube: /w/<id>, /videos/watch/<id> and /videos/embed/<id>, where id
	// is the UUID or its short base58 form.
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	var vid string
	switch {
	case len(parts) == 2 && parts[0] == "w":
		vid = parts[1]
	case len(parts) == 3 && parts[0] == "videos" && (parts[1] == "watch" || parts[1] == "embed"):
		vid = parts[2]
	}
	if vid != "" {
		if id := peerTubeUUID(vid); id != "" {
			add(origin + "/videos/watch/" + id)
			add(origin + "/w/" + id)
		}
	}

	// Anything else: the address as is, then without its query, then
	// without a trailing slash.
	exact := *u
	add(exact.String())
	exact.RawQuery, exact.ForceQuery = "", false
	add(exact.String())
	add(strings.TrimSuffix(exact.String(), "/"))
	return out
}

const flickrBase58 = "123456789abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ"

// peerTubeUUID returns the canonical UUID for a PeerTube video id, which is
// either a UUID or PeerTube's short form (the UUID's 128 bits in base58).
func peerTubeUUID(id string) string {
	if uuidRE.MatchString(id) {
		h := strings.ToLower(strings.ReplaceAll(id, "-", ""))
		return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
	}
	if !shortUUIDRE.MatchString(id) {
		return ""
	}
	n := new(big.Int)
	base := big.NewInt(58)
	for _, c := range id {
		n.Mul(n, base)
		n.Add(n, big.NewInt(int64(strings.IndexRune(flickrBase58, c))))
	}
	if n.BitLen() > 128 {
		return ""
	}
	h := n.Text(16)
	h = strings.Repeat("0", 32-len(h)) + h
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
