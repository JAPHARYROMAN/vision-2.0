package graph

import (
	"strings"
	"testing"
)

const speech = "today we look at how the old harbour was rebuilt after the storm and why the town chose stone over concrete for the new walls while keeping the fishing boats working through the winter months"

func TestMirrorWithMatchingDurationAndCaptionsScoresHigh(t *testing.T) {
	a := Work{ID: "a", Type: "WEB_VIDEO", Title: "Harbour rebuild", RuntimeSec: 1800, Domains: []string{"tube.a"}, Shingles: Shingles(strings.Repeat(speech+" ", 3))}
	b := Work{ID: "b", Type: "WEB_VIDEO", Title: "Harbour Rebuild [HD]", RuntimeSec: 1801, Domains: []string{"tube.b"}, Shingles: Shingles(strings.Repeat(speech+" ", 3))}
	s, rel, ev := Score(a, b, 2)
	if s < ShowAbove || rel != RelMirror {
		t.Fatalf("score %.2f rel %s evidence %+v", s, rel, ev)
	}
}

// The A9 failure case: series episodes with the same title and similar
// lengths, on one site, with different speech.
func TestEpisodesWithSameTitleStayApart(t *testing.T) {
	a := Work{Title: "The Adventures of Ozzie & Harriet", RuntimeSec: 1745, Domains: []string{"archive.org"},
		Description: "Ricky wants to buy a car and Ozzie tries to talk him out of it, with predictable results for the whole family that week",
		Shingles:    Shingles(strings.Repeat("ricky wants a car and ozzie says no to the car ", 10))}
	b := Work{Title: "The Adventures of Ozzie and Harriet", RuntimeSec: 1752, Domains: []string{"archive.org"},
		Description: "David joins the school play and Harriet helps him learn lines while the neighbours plan a surprise birthday party nearby",
		Shingles:    Shingles(strings.Repeat("david joins the school play harriet helps with his lines ", 10))}
	s, _, ev := Score(a, b, 105)
	if s >= StoreAbove {
		t.Fatalf("episodes scored %.3f: %+v", s, ev)
	}
}

func TestTitleAloneIsNotEnough(t *testing.T) {
	a := Work{Title: "Oops", Domains: []string{"x.example"}}
	b := Work{Title: "oops!", Domains: []string{"y.example"}}
	if s, _, _ := Score(a, b, 2); s >= StoreAbove {
		t.Fatalf("title-only pair scored %.2f", s)
	}
}

func TestDifferentDurationsRejected(t *testing.T) {
	a := Work{Title: "Erinnerung", RuntimeSec: 12}
	b := Work{Title: "Erinnerung", RuntimeSec: 64}
	if s, _, _ := Score(a, b, 2); s >= 0.1 {
		t.Fatalf("score %.2f", s)
	}
}

func TestTrailerAndFilm(t *testing.T) {
	film := Work{Type: "MOVIE", Title: "Night of the Living Dead", RuntimeSec: 5760}
	tr := Work{Type: "WEB_VIDEO", Title: "Night of the Living Dead - Official Trailer", RuntimeSec: 130, Domains: []string{"archive.org"}}
	_, rel, ev := Score(film, tr, 2)
	if rel != RelTrailer {
		t.Fatalf("relation %s %+v", rel, ev)
	}
}

func TestDubIsAnEdition(t *testing.T) {
	a := Work{Title: "Charade", RuntimeSec: 6800, Language: "en", Domains: []string{"a.example"}}
	b := Work{Title: "Charade", RuntimeSec: 6801, Language: "fr", Domains: []string{"b.example"}}
	_, rel, _ := Score(a, b, 2)
	if rel != RelEdition {
		t.Fatalf("relation %s", rel)
	}
}

func TestReviewIsCommentary(t *testing.T) {
	a := Work{Title: "Metropolis", RuntimeSec: 9000}
	b := Work{Title: "Metropolis review", RuntimeSec: 700}
	_, rel, ev := Score(a, b, 2)
	if rel != RelCommentary {
		t.Fatalf("relation %s", rel)
	}
	for _, e := range ev {
		if e.Signal == "duration" {
			t.Fatal("commentary length should not count against it")
		}
	}
}

func TestShinglesIgnoreCaseAndPunctuation(t *testing.T) {
	a := Shingles("Hello, World! This is it.")
	b := Shingles("hello world this is it")
	if jaccardU(a, b) != 1 {
		t.Fatal("shingles differ")
	}
}
