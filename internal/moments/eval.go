package moments

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// EvalSet is a hand-built moment-search test set (docs/eval/moments.json).
type EvalSet struct {
	ToleranceMs int         `json:"toleranceMs"`
	Region      string      `json:"region"`
	Queries     []EvalQuery `json:"queries"`
}

// EvalQuery is one query and the moment it should find.
type EvalQuery struct {
	Category string `json:"category"`
	Query    string `json:"query"`
	Page     string `json:"page"`
	StartMs  int    `json:"startMs"`
}

// LoadEvalSet reads a test set file.
func LoadEvalSet(path string) (EvalSet, error) {
	var s EvalSet
	b, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, err
	}
	if s.ToleranceMs <= 0 {
		s.ToleranceMs = 30000
	}
	return s, nil
}

// EvalResult summarises one category (or "all").
type EvalResult struct {
	Category string
	N        int
	At1      int
	At5      int
	At10     int
	MRR      float64
	Misses   []string
}

// Evaluate runs every query and scores where the target moment ranks.
func (s *Store) Evaluate(ctx context.Context, set EvalSet, emb QueryEmbedder) ([]EvalResult, error) {
	by := map[string]*EvalResult{"all": {Category: "all"}}
	for _, q := range set.Queries {
		hits, _, err := s.Search(ctx, q.Query, emb, SearchOptions{Region: set.Region, Limit: 10})
		if err != nil {
			return nil, fmt.Errorf("eval %q: %w", q.Query, err)
		}
		rank := 0
		for i, h := range hits {
			if h.PageURL == q.Page && abs(h.StartMs-q.StartMs) <= set.ToleranceMs {
				rank = i + 1
				break
			}
		}
		for _, k := range []string{"all", q.Category} {
			r, ok := by[k]
			if !ok {
				r = &EvalResult{Category: k}
				by[k] = r
			}
			r.N++
			if rank == 1 {
				r.At1++
			}
			if rank >= 1 && rank <= 5 {
				r.At5++
			}
			if rank >= 1 && rank <= 10 {
				r.At10++
			}
			if rank > 0 {
				r.MRR += 1 / float64(rank)
			} else if k != "all" {
				r.Misses = append(r.Misses, q.Query)
			}
		}
	}
	out := make([]EvalResult, 0, len(by))
	for _, r := range by {
		if r.N > 0 {
			r.MRR /= float64(r.N)
		}
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Category == "all" || out[j].Category == "all" {
			return out[j].Category == "all"
		}
		return out[i].Category < out[j].Category
	})
	return out, nil
}

// FormatEval renders results as a small table.
func FormatEval(label string, rs []EvalResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n%-13s %3s %6s %6s %6s %6s\n", label, "category", "n", "@1", "@5", "@10", "MRR")
	for _, r := range rs {
		pct := func(n int) string { return fmt.Sprintf("%5.0f%%", 100*float64(n)/float64(max(r.N, 1))) }
		fmt.Fprintf(&b, "%-13s %3d %6s %6s %6s %6.2f\n", r.Category, r.N, pct(r.At1), pct(r.At5), pct(r.At10), r.MRR)
	}
	for _, r := range rs {
		for _, m := range r.Misses {
			fmt.Fprintf(&b, "  missed (%s): %s\n", r.Category, m)
		}
	}
	return b.String()
}
