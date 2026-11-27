// Package rules is the intent engine's rule model (spec Pillar 3; BUILD-PLAN
// Phase 5).
//
// Rules come in two kinds:
//
//   - Vetoes (blocked domains, blocked creators) are binding. They are applied
//     in SQL before ranking and are never relaxed, so no ranking signal can
//     override them.
//   - Requirements (spoken languages, content types, a year range) narrow the
//     results. They are applied before ranking too, but when strict results
//     are sparse, a fallback band shows what relaxing exactly one requirement
//     would add, and names that requirement.
package rules

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Rules is one set of rules: a user's saved defaults, a saved topic's, or an
// ad-hoc search's.
type Rules struct {
	BlockDomains  []string `json:"blockDomains,omitempty"`
	BlockCreators []string `json:"blockCreators,omitempty"`
	Languages     []string `json:"languages,omitempty"` // ISO 639-1 codes
	Types         []string `json:"types,omitempty"`     // MOVIE, SERIES, EPISODE, WEB_VIDEO
	YearFrom      int      `json:"yearFrom,omitempty"`
	YearTo        int      `json:"yearTo,omitempty"`
}

// Constraint names one relaxable requirement.
type Constraint string

const (
	ConstraintLanguages Constraint = "languages"
	ConstraintTypes     Constraint = "types"
	ConstraintYears     Constraint = "years"
)

// Limits keep stored rules and SQL parameters small.
const (
	MaxEntries = 200
	maxValue   = 253
)

var (
	ErrInvalid = errors.New("rules: invalid")

	langRe    = regexp.MustCompile(`^[a-z]{2,3}$`)
	domainRe  = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,62}$`)
	validType = map[string]bool{"MOVIE": true, "SERIES": true, "EPISODE": true, "WEB_VIDEO": true}
)

// Normalize cleans and validates rules: lowercases domains, creators and
// languages, reduces language tags to their primary subtag ("pt-BR" -> "pt"),
// drops duplicates and sorts every list.
func (r Rules) Normalize() (Rules, error) {
	var err error
	out := Rules{YearFrom: r.YearFrom, YearTo: r.YearTo}
	if out.BlockDomains, err = clean(r.BlockDomains, func(s string) (string, bool) {
		s = strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(s), "https://"), "http://")
		s = strings.TrimPrefix(strings.TrimSuffix(s, "/"), "www.")
		return s, domainRe.MatchString(s)
	}, "domain"); err != nil {
		return out, err
	}
	if out.BlockCreators, err = clean(r.BlockCreators, func(s string) (string, bool) {
		s = strings.ToLower(s)
		return s, s != "" && len(s) <= maxValue
	}, "creator"); err != nil {
		return out, err
	}
	if out.Languages, err = clean(r.Languages, func(s string) (string, bool) {
		s, _, _ = strings.Cut(strings.ToLower(strings.ReplaceAll(s, "_", "-")), "-")
		return s, langRe.MatchString(s)
	}, "language"); err != nil {
		return out, err
	}
	if out.Types, err = clean(r.Types, func(s string) (string, bool) {
		s = strings.ToUpper(s)
		return s, validType[s]
	}, "type"); err != nil {
		return out, err
	}
	for _, y := range []int{r.YearFrom, r.YearTo} {
		if y != 0 && (y < 1850 || y > 2200) {
			return out, fmt.Errorf("%w: year %d", ErrInvalid, y)
		}
	}
	if r.YearFrom != 0 && r.YearTo != 0 && r.YearFrom > r.YearTo {
		return out, fmt.Errorf("%w: yearFrom is after yearTo", ErrInvalid)
	}
	return out, nil
}

func clean(in []string, f func(string) (string, bool), what string) ([]string, error) {
	if len(in) > MaxEntries {
		return nil, fmt.Errorf("%w: more than %d %ss", ErrInvalid, MaxEntries, what)
	}
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		v, ok := f(s)
		if !ok {
			return nil, fmt.Errorf("%w: %s %q", ErrInvalid, what, s)
		}
		out = append(out, v)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// IsZero reports whether no rule is set.
func (r Rules) IsZero() bool {
	return len(r.BlockDomains) == 0 && len(r.BlockCreators) == 0 && len(r.Languages) == 0 &&
		len(r.Types) == 0 && r.YearFrom == 0 && r.YearTo == 0
}

// Merge combines a user's saved defaults with an ad-hoc or topic rule set.
// Vetoes are unioned, so a saved block can never be lifted by a search.
// Requirements set in over replace those in base.
func Merge(base, over Rules) Rules {
	out := base
	out.BlockDomains = union(base.BlockDomains, over.BlockDomains)
	out.BlockCreators = union(base.BlockCreators, over.BlockCreators)
	if len(over.Languages) > 0 {
		out.Languages = over.Languages
	}
	if len(over.Types) > 0 {
		out.Types = over.Types
	}
	if over.YearFrom != 0 || over.YearTo != 0 {
		out.YearFrom, out.YearTo = over.YearFrom, over.YearTo
	}
	return out
}

func union(a, b []string) []string {
	out := append(slices.Clone(a), b...)
	slices.Sort(out)
	return slices.Compact(out)
}

// Requirements lists the relaxable constraints that are set, in a fixed order.
func (r Rules) Requirements() []Constraint {
	var out []Constraint
	if len(r.Languages) > 0 {
		out = append(out, ConstraintLanguages)
	}
	if len(r.Types) > 0 {
		out = append(out, ConstraintTypes)
	}
	if r.YearFrom != 0 || r.YearTo != 0 {
		out = append(out, ConstraintYears)
	}
	return out
}

// Relax returns the rules with one requirement removed. Vetoes stay.
func (r Rules) Relax(c Constraint) Rules {
	switch c {
	case ConstraintLanguages:
		r.Languages = nil
	case ConstraintTypes:
		r.Types = nil
	case ConstraintYears:
		r.YearFrom, r.YearTo = 0, 0
	}
	return r
}

// Describe says, in plain words, what relaxing c allows.
func (r Rules) Describe(c Constraint) string {
	switch c {
	case ConstraintLanguages:
		return "Any spoken language, not only " + strings.Join(r.Languages, ", ")
	case ConstraintTypes:
		return "Any kind of video, not only " + strings.ToLower(strings.ReplaceAll(strings.Join(r.Types, ", "), "_", " "))
	case ConstraintYears:
		switch {
		case r.YearFrom != 0 && r.YearTo != 0:
			return fmt.Sprintf("Any year, not only %d to %d", r.YearFrom, r.YearTo)
		case r.YearFrom != 0:
			return fmt.Sprintf("Any year, not only %d or later", r.YearFrom)
		default:
			return fmt.Sprintf("Any year, not only %d or earlier", r.YearTo)
		}
	}
	return string(c)
}

// FromQuery reads ad-hoc rules from URL parameters: block_domain, block_creator,
// lang and type (each repeatable or comma-separated), year_from and year_to.
func FromQuery(v url.Values) (Rules, error) {
	list := func(key string) []string {
		var out []string
		for _, s := range v[key] {
			out = append(out, strings.Split(s, ",")...)
		}
		return out
	}
	r := Rules{
		BlockDomains:  list("block_domain"),
		BlockCreators: list("block_creator"),
		Languages:     list("lang"),
		Types:         list("type"),
	}
	for key, dst := range map[string]*int{"year_from": &r.YearFrom, "year_to": &r.YearTo} {
		if s := strings.TrimSpace(v.Get(key)); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil {
				return r, fmt.Errorf("%w: %s", ErrInvalid, key)
			}
			*dst = n
		}
	}
	return r.Normalize()
}
