package embed

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func fakeServer(t *testing.T, dims int) (*httptest.Server, *[][]string) {
	t.Helper()
	var calls [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		var req struct {
			Inputs []string `json:"inputs"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		calls = append(calls, req.Inputs)
		out := make([][]float32, len(req.Inputs))
		for i := range out {
			out[i] = make([]float32, dims)
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestPrefixesAndBatching(t *testing.T) {
	srv, calls := fakeServer(t, Dims)
	c := New(srv.URL)
	if _, err := c.Query(context.Background(), "plants"); err != nil {
		t.Fatal(err)
	}
	texts := make([]string, 70)
	for i := range texts {
		texts[i] = "t"
	}
	v, err := c.Passages(context.Background(), texts)
	if err != nil || len(v) != 70 {
		t.Fatalf("vectors=%d err=%v", len(v), err)
	}
	if (*calls)[0][0] != "query: plants" || !strings.HasPrefix((*calls)[1][0], "passage: ") {
		t.Fatalf("prefixes: %v", (*calls)[0:2])
	}
	if len(*calls) != 1+3 { // 32 + 32 + 6
		t.Fatalf("requests = %d", len(*calls))
	}
	if !c.Healthy(context.Background()) {
		t.Fatal("healthy")
	}
}

func TestWrongDimensionsAreRejected(t *testing.T) {
	srv, _ := fakeServer(t, 384) // the old e5-small size
	if _, err := New(srv.URL).Query(context.Background(), "x"); err != ErrDims {
		t.Fatalf("err = %v", err)
	}
}

// TestLiveModel runs against a real TEI server when VISION_TEST_EMBED_URL is set.
func TestLiveModel(t *testing.T) {
	u := os.Getenv("VISION_TEST_EMBED_URL")
	if u == "" {
		t.Skip("VISION_TEST_EMBED_URL not set")
	}
	c := New(u)
	q, err := c.Query(context.Background(), "how do plants make sugar from light")
	if err != nil {
		t.Fatal(err)
	}
	p, err := c.Passages(context.Background(), []string{
		"La photosynthèse transforme la lumière en sucre.", // French paraphrase
		"The stock market fell sharply today.",
	})
	if err != nil {
		t.Fatal(err)
	}
	cos := func(a, b []float32) float64 {
		var d, na, nb float64
		for i := range a {
			d += float64(a[i] * b[i])
			na += float64(a[i] * a[i])
			nb += float64(b[i] * b[i])
		}
		return d / math.Sqrt(na*nb)
	}
	if cos(q, p[0]) <= cos(q, p[1]) {
		t.Fatalf("cross-lingual match %.3f should beat unrelated %.3f", cos(q, p[0]), cos(q, p[1]))
	}
}
