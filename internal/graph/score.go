// Package graph grows the Canonical Media Graph beyond verified identifiers
// (spec Pillar 6; BUILD-PLAN A9 and Phase 6; ADR 0009).
//
// Works that might be the same are found by a normalised title key, then
// scored from explicit evidence: duration, description, caption text, sites
// and how generic the title is. A candidate is never merged automatically:
// a wrong merge sends people to the wrong video, so merges wait for review.
// Confirmed merges move routes with a relation type and can be undone.
package graph

import (
	"fmt"
	"hash/fnv"
	"math"
	"regexp"
	"strings"
	"unicode"
)

// Work is what the scorer knows about one work.
type Work struct {
	ID          string
	Type        string // MOVIE, SERIES, EPISODE, WEB_VIDEO
	Title       string
	RuntimeSec  int
	Year        int
	Language    string
	Description string
	Creator     string
	Domains     []string
	// Shingles of caption text (see Shingles); nil when there are none.
	Shingles map[uint64]struct{}
}

// Evidence is one reason for or against a candidate, shown to reviewers.
type Evidence struct {
	Signal string  `json:"signal"`
	Weight float64 `json:"weight"`
	Detail string  `json:"detail"`
}

// Relation types a merge can give the absorbed work's routes.
const (
	RelMirror     = "MIRROR_HOST"
	RelEdition    = "EDITION_VARIANT"
	RelTrailer    = "TRAILER_CLIP"
	RelCommentary = "COMMENTARY_REVIEW"
)

var (
	trailerRe    = regexp.MustCompile(`(?i)\b(trailer|teaser|bande[- ]annonce|tráiler|anhänger)\b`)
	commentaryRe = regexp.MustCompile(`(?i)\b(review|reaction|reacts?|explained|analysis|breakdown|commentary|critique|recap|rezension|kritik)\b`)
)

// Bias sets the score of a pair with no evidence either way. A candidate
// needs evidence beyond a shared title to reach the review threshold.
const bias = -2.5

// Thresholds.
const (
	StoreAbove = 0.5 // candidates below this are not kept
	ShowAbove  = 0.8 // pending candidates above this are shown as "possibly the same work"
)

// Score rates how likely a and b are the same work (or one a trailer,
// edition or commentary of the other), with the evidence. groupSize is how
// many works share the title key.
func Score(a, b Work, groupSize int) (float64, string, []Evidence) {
	var ev []Evidence
	add := func(signal string, w float64, format string, args ...any) {
		ev = append(ev, Evidence{Signal: signal, Weight: w, Detail: fmt.Sprintf(format, args...)})
	}
	add("title", 1.0, "same title after normalising: %q and %q", a.Title, b.Title)

	trailerA, trailerB := trailerRe.MatchString(a.Title), trailerRe.MatchString(b.Title)
	commA, commB := commentaryRe.MatchString(a.Title), commentaryRe.MatchString(b.Title)
	relation := RelMirror
	switch {
	case trailerA != trailerB:
		relation = RelTrailer
	case commA != commB:
		relation = RelCommentary
	}

	if groupSize > 2 {
		add("generic-title", -0.6*math.Log2(float64(groupSize)), "%d works share this title", groupSize)
	}

	// Duration: the strongest cheap signal, unless one side is a trailer or
	// commentary, which differ in length by nature.
	if a.RuntimeSec > 0 && b.RuntimeSec > 0 && relation == RelMirror {
		diff := math.Abs(float64(a.RuntimeSec - b.RuntimeSec))
		rel := diff / math.Max(float64(a.RuntimeSec), float64(b.RuntimeSec))
		switch {
		case diff <= 2 || rel <= 0.005:
			add("duration", 2.0, "durations match (%s and %s)", clock(a.RuntimeSec), clock(b.RuntimeSec))
		case rel <= 0.03:
			add("duration", 0.4, "durations within 3%% (%s and %s)", clock(a.RuntimeSec), clock(b.RuntimeSec))
		default:
			add("duration", -3.0, "durations differ by %.0f%% (%s and %s)", rel*100, clock(a.RuntimeSec), clock(b.RuntimeSec))
		}
	}
	if relation == RelTrailer {
		short, long := a, b
		if trailerB {
			short, long = b, a
		}
		if short.RuntimeSec > 0 && long.RuntimeSec > 0 && short.RuntimeSec*4 < long.RuntimeSec {
			add("trailer", 1.0, "%q is a short trailer for a %s work", short.Title, clock(long.RuntimeSec))
		}
	}

	// Descriptions: identical long text is near-certain; clearly different
	// long text is evidence against.
	da, db := normText(a.Description), normText(b.Description)
	if len(da) >= 80 && len(db) >= 80 {
		if da == db {
			add("description", 2.5, "identical descriptions (%d characters)", len(da))
		} else if j := jaccard(wordSet(da), wordSet(db)); j < 0.2 {
			add("description", -1.0, "descriptions differ (%.0f%% shared words)", j*100)
		} else if j >= 0.6 {
			add("description", 1.0, "descriptions mostly shared (%.0f%% of words)", j*100)
		}
	}

	// Caption text: the same speech is the strongest evidence there is.
	if len(a.Shingles) >= 30 && len(b.Shingles) >= 30 {
		j := jaccardU(a.Shingles, b.Shingles)
		switch {
		case j >= 0.4:
			add("captions", 3.0, "%.0f%% of caption phrases shared", j*100)
		case j >= 0.15:
			add("captions", 1.0, "%.0f%% of caption phrases shared", j*100)
		case j < 0.03 && relation == RelMirror:
			add("captions", -3.0, "captions share almost nothing (%.1f%%)", j*100)
		}
	}

	if a.Language != "" && b.Language != "" && a.Language != b.Language && relation == RelMirror {
		relation = RelEdition
		add("language", 0, "languages differ (%s, %s): proposed as an edition or dub", a.Language, b.Language)
	}
	if a.Creator != "" && b.Creator != "" {
		if a.Creator == b.Creator {
			add("creator", 0.5, "same creator (%s)", a.Creator)
		} else {
			add("creator", -0.5, "different creators (%s, %s)", a.Creator, b.Creator)
		}
	}
	if len(a.Domains) > 0 && len(b.Domains) > 0 {
		if overlap(a.Domains, b.Domains) {
			add("sites", -0.5, "on the same site, which rarely hosts two copies (episodes or parts are likelier)")
		} else {
			add("sites", 0.5, "on different sites (%s; %s)", strings.Join(a.Domains, ", "), strings.Join(b.Domains, ", "))
		}
	}
	if (a.Type == "WEB_VIDEO") != (b.Type == "WEB_VIDEO") {
		film, web := a, b
		if a.Type == "WEB_VIDEO" {
			film, web = b, a
		}
		if film.RuntimeSec > 0 && web.RuntimeSec > 0 && relation == RelMirror {
			if r := math.Abs(float64(film.RuntimeSec-web.RuntimeSec)) / float64(film.RuntimeSec); r <= 0.05 {
				add("catalogue", 1.0, "runtime matches the catalogue entry %q within %.0f%%", film.Title, r*100)
			}
		}
	}

	total := bias
	for _, e := range ev {
		total += e.Weight
	}
	return 1 / (1 + math.Exp(-total)), relation, ev
}

func clock(sec int) string {
	if sec >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", sec/3600, sec/60%60, sec%60)
	}
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}

func normText(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}

func wordSet(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, w := range strings.Fields(s) {
		out[w] = struct{}{}
	}
	return out
}

func jaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	n := 0
	for k := range a {
		if _, ok := b[k]; ok {
			n++
		}
	}
	return float64(n) / float64(len(a)+len(b)-n)
}

func jaccardU(a, b map[uint64]struct{}) float64 {
	if len(a) > len(b) {
		a, b = b, a
	}
	n := 0
	for k := range a {
		if _, ok := b[k]; ok {
			n++
		}
	}
	return float64(n) / float64(len(a)+len(b)-n)
}

func overlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

// Shingles hashes every run of three consecutive words of caption text, so
// two transcripts of the same speech share most shingles even when cue
// boundaries, punctuation or case differ.
func Shingles(text string) map[uint64]struct{} {
	words := strings.Fields(normText(text))
	out := map[uint64]struct{}{}
	for i := 0; i+3 <= len(words); i++ {
		h := fnv.New64a()
		h.Write([]byte(words[i] + " " + words[i+1] + " " + words[i+2]))
		out[h.Sum64()] = struct{}{}
	}
	return out
}
