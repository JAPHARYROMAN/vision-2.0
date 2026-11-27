package rules

import (
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	r, err := Rules{
		BlockDomains:  []string{"https://www.Spam.example/", "spam.example", " "},
		BlockCreators: []string{"Troll@Video.Example"},
		Languages:     []string{"pt-BR", "EN", "en_GB"},
		Types:         []string{"web_video"},
	}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	want := Rules{BlockDomains: []string{"spam.example"}, BlockCreators: []string{"troll@video.example"},
		Languages: []string{"en", "pt"}, Types: []string{"WEB_VIDEO"}}
	if !reflect.DeepEqual(r, want) {
		t.Fatalf("got %+v", r)
	}
	for _, bad := range []Rules{
		{BlockDomains: []string{"not a domain"}},
		{Languages: []string{"english"}},
		{Types: []string{"PODCAST"}},
		{YearFrom: 2020, YearTo: 2010},
		{YearFrom: 99},
		{BlockDomains: make([]string, MaxEntries+1)},
	} {
		if _, err := bad.Normalize(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestMergeKeepsVetoes(t *testing.T) {
	saved := Rules{BlockDomains: []string{"a.example"}, Languages: []string{"sw"}}
	adhoc := Rules{BlockDomains: []string{"b.example"}, Languages: []string{"en"}}
	m := Merge(saved, adhoc)
	if !reflect.DeepEqual(m.BlockDomains, []string{"a.example", "b.example"}) || !reflect.DeepEqual(m.Languages, []string{"en"}) {
		t.Fatalf("merge = %+v", m)
	}
	// A search with no requirements keeps the saved ones; vetoes never drop.
	if m := Merge(saved, Rules{}); !reflect.DeepEqual(m, saved) {
		t.Fatalf("merge with empty = %+v", m)
	}
}

func TestRelaxNeverLiftsVetoes(t *testing.T) {
	r := Rules{BlockDomains: []string{"a.example"}, BlockCreators: []string{"x"}, Languages: []string{"sw"}, Types: []string{"MOVIE"}, YearFrom: 1990}
	if got := r.Requirements(); !reflect.DeepEqual(got, []Constraint{ConstraintLanguages, ConstraintTypes, ConstraintYears}) {
		t.Fatalf("requirements = %v", got)
	}
	for _, c := range r.Requirements() {
		x := r.Relax(c)
		if len(x.BlockDomains) != 1 || len(x.BlockCreators) != 1 {
			t.Fatalf("relaxing %s lifted a veto", c)
		}
		if len(x.Requirements()) != 2 {
			t.Fatalf("relaxing %s removed more than one requirement", c)
		}
		if r.Describe(c) == "" {
			t.Fatalf("no description for %s", c)
		}
	}
}

func TestFromQuery(t *testing.T) {
	v, _ := url.ParseQuery("block_domain=a.example,b.example&lang=sw&lang=en&type=MOVIE&year_from=1990")
	r, err := FromQuery(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.BlockDomains) != 2 || len(r.Languages) != 2 || r.YearFrom != 1990 || r.Types[0] != "MOVIE" {
		t.Fatalf("%+v", r)
	}
	if _, err := FromQuery(url.Values{"year_to": {"soon"}}); !errors.Is(err, ErrInvalid) {
		t.Fatal("bad year accepted")
	}
}

func TestDomainBlocked(t *testing.T) {
	r := Rules{BlockDomains: []string{"spam.example"}}
	for d, want := range map[string]bool{"spam.example": true, "www.spam.example": true, "video.spam.example": true, "notspam.example": false, "example": false} {
		if r.DomainBlocked(d) != want {
			t.Errorf("DomainBlocked(%s) != %v", d, want)
		}
	}
}

func TestWithFallback(t *testing.T) {
	// A fake search over items tagged with a language and a type.
	type item struct{ id, lang, typ string }
	all := []item{{"1", "sw", "MOVIE"}, {"2", "en", "MOVIE"}, {"3", "en", "MOVIE"}, {"4", "sw", "WEB_VIDEO"}, {"5", "fr", "WEB_VIDEO"}}
	run := func(r Rules) ([]item, error) {
		var out []item
		for _, it := range all {
			if len(r.Languages) > 0 && !strings.Contains(strings.Join(r.Languages, ","), it.lang) {
				continue
			}
			if len(r.Types) > 0 && r.Types[0] != it.typ {
				continue
			}
			out = append(out, it)
		}
		return out, nil
	}
	key := func(i item) string { return i.id }

	strict, bands, err := WithFallback(Rules{Languages: []string{"sw"}, Types: []string{"MOVIE"}}, run, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(strict) != 1 || strict[0].id != "1" {
		t.Fatalf("strict = %v", strict)
	}
	// Relaxing language adds 2 and 3; relaxing type adds 4. Largest first,
	// and no band repeats a strict result.
	if len(bands) != 2 || bands[0].Relaxed != ConstraintLanguages || len(bands[0].Results) != 2 || bands[1].Relaxed != ConstraintTypes {
		t.Fatalf("bands = %+v", bands)
	}
	for _, b := range bands {
		for _, x := range b.Results {
			if x.id == "1" {
				t.Fatal("band repeats a strict result")
			}
		}
	}

	// Plenty of strict results: no bands.
	_, bands, _ = WithFallback(Rules{}, run, key)
	if bands != nil {
		t.Fatal("bands without need")
	}
	// Errors propagate.
	_, _, err = WithFallback(Rules{Languages: []string{"sw"}}, func(Rules) ([]item, error) { return nil, fmt.Errorf("boom") }, key)
	if err == nil {
		t.Fatal("error swallowed")
	}
}

func TestSQLPlaceholdersContinue(t *testing.T) {
	a := NewArgs("q", 10)
	sql := WorkFilter(Rules{Types: []string{"MOVIE"}, Languages: []string{"sw"}, BlockDomains: []string{"x.example"}}, a, "w", "m.lang")
	for _, p := range []string{"$3", "$4", "$5"} {
		if !strings.Contains(sql, p) {
			t.Fatalf("missing %s in %s", p, sql)
		}
	}
	if len(a.Values) != 5 {
		t.Fatalf("args = %v", a.Values)
	}
	if WorkFilter(Rules{}, NewArgs(), "w", "") != "TRUE" || RouteFilter(Rules{}, NewArgs(), "r") != "TRUE" {
		t.Fatal("empty rules must not filter")
	}
}
