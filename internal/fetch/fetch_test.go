package fetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vision/internal/netgate"
)

func TestConditionalRequestAndNotModified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html>hi</html>")
	}))
	defer srv.Close()

	r, err := Do(context.Background(), srv.Client(), Request{URL: srv.URL})
	if err != nil || r.Status != 200 || string(r.Body) != "<html>hi</html>" || r.ETag != `"v1"` || r.ContentType != "text/html" {
		t.Fatalf("first fetch: %+v %v", r, err)
	}
	r, err = Do(context.Background(), srv.Client(), Request{URL: srv.URL, ETag: `"v1"`})
	if err != nil || !r.NotModified || r.Body != nil {
		t.Fatalf("conditional fetch: %+v %v", r, err)
	}
}

func TestRefusesMediaByURLAndContentType(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/stream":
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(make([]byte, 1024))
		case "/playlist":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		case "/redirect":
			http.Redirect(w, r, "/file.mp4", http.StatusFound)
		case "/file.mp4":
			w.Header().Set("Content-Type", "application/octet-stream")
		}
	}))
	defer srv.Close()

	if _, err := Do(context.Background(), srv.Client(), Request{URL: srv.URL + "/movie.MP4"}); !errors.Is(err, ErrMedia) {
		t.Fatalf("media URL: %v", err)
	}
	if hits != 0 {
		t.Fatal("a media URL must be refused before any request")
	}
	for _, p := range []string{"/stream", "/playlist", "/redirect"} {
		r, err := Do(context.Background(), srv.Client(), Request{URL: srv.URL + p})
		if !errors.Is(err, ErrMedia) || r.Body != nil {
			t.Errorf("%s: err=%v body=%d bytes", p, err, len(r.Body))
		}
	}
}

func TestSizeCapAndErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gone" {
			w.WriteHeader(http.StatusGone)
			fmt.Fprint(w, "gone page body")
			return
		}
		fmt.Fprint(w, strings.Repeat("x", 2000))
	}))
	defer srv.Close()

	if _, err := Do(context.Background(), srv.Client(), Request{URL: srv.URL + "/big", MaxBytes: 1000}); !errors.Is(err, netgate.ErrBlocked) {
		t.Fatalf("oversized body: %v", err)
	}
	r, err := Do(context.Background(), srv.Client(), Request{URL: srv.URL + "/gone"})
	if err != nil || r.Status != 410 || r.Body != nil {
		t.Fatalf("410: %+v %v", r, err)
	}
}
