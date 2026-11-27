package rerank

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestScoresInInputOrder(t *testing.T) {
	var got struct {
		Query     string   `json:"query"`
		Texts     []string `json:"texts"`
		RawScores bool     `json:"raw_scores"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rerank" {
			http.NotFound(w, r)
			return
		}
		json.NewDecoder(r.Body).Decode(&got)
		// TEI returns results sorted by score, not by input order.
		w.Write([]byte(`[{"index":2,"score":3.5},{"index":0,"score":1.25},{"index":1,"score":-2}]`))
	}))
	defer srv.Close()

	scores, err := New(srv.URL+"/").Scores(context.Background(), "q", []string{"a", "b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Query != "q" || len(got.Texts) != 3 || !got.RawScores {
		t.Fatalf("request = %+v", got)
	}
	if scores[0] != 1.25 || scores[1] != -2 || scores[2] != 3.5 {
		t.Fatalf("scores = %v", scores)
	}
}

func TestErrors(t *testing.T) {
	for name, body := range map[string]string{
		"short":     `[{"index":0,"score":1}]`,
		"bad index": `[{"index":0,"score":1},{"index":5,"score":1}]`,
		"repeated":  `[{"index":0,"score":1},{"index":0,"score":1}]`,
		"not json":  `oops`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
		if _, err := New(srv.URL).Scores(context.Background(), "q", []string{"a", "b"}); err == nil {
			t.Errorf("%s: want error", name)
		}
		srv.Close()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "busy", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	if _, err := New(srv.URL).Scores(context.Background(), "q", []string{"a"}); err == nil {
		t.Error("status 429: want error")
	}
	if _, err := New(srv.URL).Scores(context.Background(), "q", make([]string, MaxTexts+1)); err == nil {
		t.Error("too many texts: want error")
	}
	if s, err := New(srv.URL).Scores(context.Background(), "q", nil); s != nil || err != nil {
		t.Errorf("no texts: %v %v", s, err)
	}
}
