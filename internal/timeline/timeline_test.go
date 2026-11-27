package timeline

import (
	"testing"
	"time"
)

func day(d int) time.Time { return time.Date(2026, 11, d, 12, 0, 0, 0, time.UTC) }

func vec(x, y float32) []float32 { return []float32{x, y} }

func TestClassify(t *testing.T) {
	cases := map[string]string{
		"Apple announces the M9 chip":             RolePrimary,
		"M9 chip REVIEW: is it worth it?":         RoleCommentary,
		"My thoughts on the M9 launch":            RoleCommentary,
		"Correction: the M9 has 12 cores":         RoleCorrection,
		"Fact-check: claims about the M9 chip":    RoleCorrection,
		"Réaction à l'annonce du M9":              RoleCommentary,
		"M9 keynote full presentation (official)": RolePrimary,
	}
	for title, want := range cases {
		it := &Item{Title: title, text: title}
		classify(it)
		if it.Role != want {
			t.Errorf("%q: %s (%s), want %s", title, it.Role, it.RoleReason, want)
		}
	}
}

func TestClusterByMeaningAndTime(t *testing.T) {
	items := []*Item{
		{WorkID: "1", Title: "Launch keynote", Published: day(1), vec: vec(1, 0), Role: RolePrimary},
		{WorkID: "2", Title: "Keynote reaction", Published: day(2), vec: vec(0.99, 0.05), Role: RoleCommentary},
		{WorkID: "3", Title: "Correction on specs", Published: day(3), vec: vec(0.98, 0.1), Role: RoleCorrection, New: true},
		{WorkID: "4", Title: "Unrelated court ruling", Published: day(2), vec: vec(0, 1), Role: RolePrimary},
		// Same subject, but weeks later: a new event.
		{WorkID: "5", Title: "Launch keynote, part two", Published: day(25), vec: vec(1, 0), Role: RolePrimary},
	}
	ev := cluster(items, true, JoinSimilarity)
	if len(ev) != 3 {
		t.Fatalf("events = %d: %+v", len(ev), ev)
	}
	if ev[0].Label != "Launch keynote, part two" {
		t.Fatalf("newest event first: %+v", ev[0])
	}
	var launch *Event
	for i := range ev {
		if ev[i].Label == "Launch keynote" {
			launch = &ev[i]
		}
	}
	if launch == nil || len(launch.Primary) != 1 || len(launch.Commentary) != 1 || len(launch.Corrections) != 1 || launch.New != 1 {
		t.Fatalf("launch event = %+v", launch)
	}
}

func TestClusterByWordsWithoutEmbedder(t *testing.T) {
	items := []*Item{
		{Title: "Flood warning issued for Dar es Salaam", Published: day(1), Role: RolePrimary},
		{Title: "Dar es Salaam flood warning: what we know", Published: day(1), Role: RolePrimary},
		{Title: "Football results", Published: day(1), Role: RolePrimary},
	}
	if ev := cluster(items, false, JoinSimilarity); len(ev) != 2 {
		t.Fatalf("events = %d", len(ev))
	}
}

// One channel's stream of similar-sounding videos is not one event.
func TestSameSiteNeedsCloserMatch(t *testing.T) {
	items := []*Item{
		{Title: "Scandal one", Domain: "chan.example", Published: day(1), vec: vec(1, 0), Role: RolePrimary},
		{Title: "Scandal two", Domain: "chan.example", Published: day(2), vec: vec(0.9, 0.436), Role: RolePrimary}, // cos ~0.90
		{Title: "Same story elsewhere", Domain: "news.example", Published: day(2), vec: vec(0.9, 0.436), Role: RolePrimary},
	}
	ev := cluster(items, true, 0.88)
	if len(ev) != 2 {
		t.Fatalf("events = %d: %+v", len(ev), ev)
	}
}

func TestCommentaryInOtherLanguages(t *testing.T) {
	for title, want := range map[string]string{
		"« Le M9 est un échec » (J. Dupont)":       RoleCommentary,
		"Le M9 : notre entretien avec l'ingénieur": RoleCommentary,
		"Kommentar: Der M9 enttäuscht":             RoleCommentary,
	} {
		it := &Item{Title: title, text: title}
		classify(it)
		if it.Role != want {
			t.Errorf("%q: %s", title, it.Role)
		}
	}
}
