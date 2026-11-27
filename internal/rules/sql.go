package rules

import (
	"slices"
	"strconv"
	"strings"
)

// Args collects positional SQL parameters, continuing after a query's own.
type Args struct{ Values []any }

// NewArgs starts a parameter list with a query's fixed parameters.
func NewArgs(fixed ...any) *Args { return &Args{Values: fixed} }

// Add appends a parameter and returns its placeholder.
func (a *Args) Add(v any) string {
	a.Values = append(a.Values, v)
	return "$" + strconv.Itoa(len(a.Values))
}

// domainBlocked matches a domain column against blocked domains, including
// their subdomains (blocking example.com also blocks video.example.com).
func domainBlocked(col, param string) string {
	return "(" + col + " = ANY(" + param + "::text[]) OR EXISTS (SELECT 1 FROM unnest(" + param +
		"::text[]) bd WHERE right(" + col + ", length(bd) + 1) = '.' || bd))"
}

// WorkFilter returns a SQL predicate (always valid, "TRUE" when empty) that
// keeps canonical_works rows, aliased w, passing the rules. extraLang is an
// optional SQL expression that also satisfies a language requirement, such as
// a caption track's language in moment search.
func WorkFilter(r Rules, a *Args, w, extraLang string) string {
	var p []string
	if len(r.Types) > 0 {
		p = append(p, w+".work_type = ANY("+a.Add(r.Types)+"::text[])")
	}
	if r.YearFrom != 0 || r.YearTo != 0 {
		year := "COALESCE(" + w + ".release_year, CASE WHEN " + w + ".metadata->>'upload_date' ~ '^[0-9]{4}' THEN left(" +
			w + ".metadata->>'upload_date', 4)::int END)"
		if r.YearFrom != 0 {
			p = append(p, year+" >= "+a.Add(r.YearFrom))
		}
		if r.YearTo != 0 {
			p = append(p, year+" <= "+a.Add(r.YearTo))
		}
	}
	if len(r.Languages) > 0 {
		langs := a.Add(r.Languages)
		cond := "lower(split_part(COALESCE(" + w + ".metadata->>'language', " + w + ".metadata->>'original_language', ''), '-', 1)) = ANY(" + langs + "::text[])"
		if extraLang != "" {
			cond = "(" + cond + " OR lower(split_part(" + extraLang + ", '-', 1)) = ANY(" + langs + "::text[]))"
		}
		p = append(p, cond)
	}
	if len(r.BlockCreators) > 0 {
		p = append(p, "COALESCE(lower("+w+".metadata->>'creator'), '') <> ALL("+a.Add(r.BlockCreators)+"::text[])")
	}
	if len(r.BlockDomains) > 0 {
		d := a.Add(r.BlockDomains)
		// A work is vetoed when it has a route on a blocked domain and no
		// live route anywhere else; works with other routes stay, and their
		// blocked routes are filtered out by RouteFilter.
		p = append(p, "NOT (EXISTS (SELECT 1 FROM availability_routes vr WHERE vr.work_id = "+w+".id AND "+
			domainBlocked("vr.source_domain", d)+") AND NOT EXISTS (SELECT 1 FROM availability_routes ar WHERE ar.work_id = "+
			w+".id AND ar.is_alive AND NOT "+domainBlocked("ar.source_domain", d)+"))")
	}
	if len(p) == 0 {
		return "TRUE"
	}
	return strings.Join(p, " AND ")
}

// RouteFilter returns a predicate keeping availability_routes rows, aliased
// r, that are not on a blocked domain.
func RouteFilter(rs Rules, a *Args, r string) string {
	if len(rs.BlockDomains) == 0 {
		return "TRUE"
	}
	return "NOT " + domainBlocked(r+".source_domain", a.Add(rs.BlockDomains))
}

// DomainBlocked reports whether a domain is vetoed (for filtering in Go, such
// as commercial routes that are not in availability_routes).
func (r Rules) DomainBlocked(domain string) bool {
	domain = strings.TrimPrefix(strings.ToLower(domain), "www.")
	for _, b := range r.BlockDomains {
		if domain == b || strings.HasSuffix(domain, "."+b) {
			return true
		}
	}
	return false
}

// Band is one fallback section: results that relaxing exactly one
// requirement would add.
type Band[T any] struct {
	Relaxed Constraint `json:"relaxed"`
	Label   string     `json:"label"`
	Results []T        `json:"results"`
}

// Fallback thresholds.
const (
	SparseBelow = 5 // fewer strict results than this triggers fallback bands
	MaxBands    = 2
)

// WithFallback runs a search strictly and, when results are sparse, once per
// relaxable requirement with only that requirement removed. Strict results
// always come first; each band holds only results not already shown, and
// bands are ordered by how much they add. Vetoes are never relaxed.
func WithFallback[T any](r Rules, run func(Rules) ([]T, error), key func(T) string) ([]T, []Band[T], error) {
	strict, err := run(r)
	if err != nil {
		return nil, nil, err
	}
	if len(strict) >= SparseBelow {
		return strict, nil, nil
	}
	seen := map[string]bool{}
	for _, x := range strict {
		seen[key(x)] = true
	}
	var bands []Band[T]
	for _, c := range r.Requirements() {
		more, err := run(r.Relax(c))
		if err != nil {
			return nil, nil, err
		}
		b := Band[T]{Relaxed: c, Label: r.Describe(c)}
		for _, x := range more {
			if !seen[key(x)] {
				b.Results = append(b.Results, x)
			}
		}
		if len(b.Results) > 0 {
			bands = append(bands, b)
		}
	}
	slices.SortStableFunc(bands, func(a, b Band[T]) int { return len(b.Results) - len(a.Results) })
	if len(bands) > MaxBands {
		bands = bands[:MaxBands]
	}
	return strict, bands, nil
}
