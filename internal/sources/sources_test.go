package sources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vision/internal/ingest"
)

func TestPeerTubeInstances(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/instances" || r.URL.Query().Get("healthy") != "true" || r.URL.Query().Get("count") != "3" {
			t.Errorf("request = %s", r.URL)
		}
		fmt.Fprint(w, `{"total":3,"data":[{"host":"Tube.Example"},{"host":"bad/host"},{"host":"two.example"}]}`)
	}))
	defer srv.Close()
	hosts, err := PeerTubeInstances(context.Background(), srv.Client(), srv.URL, 3)
	if err != nil || strings.Join(hosts, ",") != "tube.example,two.example" {
		t.Fatalf("hosts = %v err = %v", hosts, err)
	}
}

func TestPeerTubeVideosFiltersAndPaginates(t *testing.T) {
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("isLocal") != "true" || q.Get("sort") != "-publishedAt" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		fmt.Fprintf(w, `{"total": 150, "data": [
		  {"uuid":"u1","name":"Public talk","duration":600,"url":"%[1]s/videos/watch/u1","embedPath":"/videos/embed/s1",
		   "previewPath":"/p1.jpg","isLocal":true,"privacy":{"id":1},"licence":{"id":7},"language":{"id":"EN"},"nsfw":false,
		   "channel":{"name":"science_talks","host":"tube.example","displayName":"Science Talks"}},
		  {"uuid":"u2","name":"Live now","isLive":true,"isLocal":true,"privacy":{"id":1}},
		  {"uuid":"u3","name":"Unlisted","isLocal":true,"privacy":{"id":2}},
		  {"uuid":"u4","name":"Remote","isLocal":false,"privacy":{"id":1}},
		  {"uuid":"u5","name":"Foreign url","url":"https://elsewhere.example/w/u5","isLocal":true,"privacy":{"id":1},"nsfw":true}
		]}`, base)
	}))
	defer srv.Close()
	base = srv.URL

	cands, next, err := PeerTubeVideos(context.Background(), srv.Client(), srv.URL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 2 || next != 5 {
		t.Fatalf("cands = %d next = %d", len(cands), next)
	}
	c := cands[0]
	if c.PageURL != base+"/videos/watch/u1" || c.EmbedURL != base+"/videos/embed/s1" || c.AccessType != ingest.AccessPublicDomain ||
		c.Language != "en" || c.ThumbnailURL != base+"/p1.jpg" || c.Via != ingest.ViaPeerTube ||
		c.Creator != "science_talks@tube.example" || c.CreatorName != "Science Talks" {
		t.Fatalf("candidate = %+v", c)
	}
	if cands[1].PageURL != base+"/videos/watch/u5" || cands[1].AccessType != ingest.AccessCreatorDirect || *cands[1].FamilyFriendly {
		t.Fatalf("foreign-url video must be re-homed to the instance: %+v", cands[1])
	}

	// Last page.
	if _, next, _ := PeerTubeVideos(context.Background(), srv.Client(), srv.URL, 148); next != -1 {
		t.Fatalf("next after the end = %d", next)
	}
}

func TestPeerTubeBackfillCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"total": 99999, "data": [{"uuid":"u","name":"n","isLocal":true,"privacy":{"id":1}}]}`)
	}))
	defer srv.Close()
	if _, next, _ := PeerTubeVideos(context.Background(), srv.Client(), srv.URL, PeerTubeMaxBackfill-1); next != -1 {
		t.Fatalf("next = %d, want -1 at the backfill cap", next)
	}
}

func TestArchiveItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/services/search/v1/scrape" || q.Get("q") != "collection:feature_films AND mediatype:movies" {
			t.Errorf("request = %s", r.URL)
		}
		if q.Get("cursor") == "" {
			fmt.Fprint(w, `{"items":[
			  {"identifier":"night_of_the_living_dead","title":"Night of the Living Dead","runtime":"1:36:00",
			   "licenseurl":"http://creativecommons.org/publicdomain/mark/1.0/","language":"eng",
			   "description":"<p>A <b>classic</b>.</p>","publicdate":"2004-01-01T00:00:00Z"},
			  {"identifier":"some-film-trailer","title":["Some Film Trailer"],"runtime":"2:30","licenseurl":"https://creativecommons.org/licenses/by/4.0/"},
			  {"identifier":"bad id with spaces","title":"x"},
			  {"identifier":"no_title"}
			],"cursor":"NEXT"}`)
			return
		}
		fmt.Fprint(w, `{"items":[]}`)
	}))
	defer srv.Close()

	cands, cursor, err := ArchiveItems(context.Background(), srv.Client(), srv.URL, ArchiveCollectionQuery("feature_films"), "")
	if err != nil || cursor != "NEXT" || len(cands) != 2 {
		t.Fatalf("cands=%d cursor=%q err=%v", len(cands), cursor, err)
	}
	c := cands[0]
	if c.PageURL != srv.URL+"/details/night_of_the_living_dead" || c.EmbedURL != srv.URL+"/embed/night_of_the_living_dead" ||
		c.DurationSec != 5760 || c.AccessType != ingest.AccessPublicDomain || c.Language != "en" || c.Description != "A classic." {
		t.Fatalf("candidate = %+v", c)
	}
	if cands[1].AccessType != ingest.AccessFree || !cands[1].Trailer || cands[1].DurationSec != 150 {
		t.Fatalf("CC-BY claims must stay FREE_OPEN; trailer flagged: %+v", cands[1])
	}
	_, cursor, _ = ArchiveItems(context.Background(), srv.Client(), srv.URL, ArchiveCollectionQuery("feature_films"), "NEXT")
	if cursor != "" {
		t.Fatalf("final cursor = %q", cursor)
	}
}

func TestParseRuntime(t *testing.T) {
	for in, want := range map[string]int{
		"1:09:10": 4150, "58:30": 3510, "2:58": 178, "96 minutes": 5760, "96 min": 5760, "90m": 5400,
		"1:09:10.5": 4150, "": 0, "unknown": 0, "1:2": 0,
	} {
		if got := ParseRuntime(in); got != want {
			t.Errorf("ParseRuntime(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestNon200IsStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer srv.Close()
	_, _, err := PeerTubeVideos(context.Background(), srv.Client(), srv.URL, 0)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 503 {
		t.Fatalf("err = %v", err)
	}
}

func TestArchiveKeyIgnoresFields(t *testing.T) {
	k := ArchiveKey("https://archive.org/", ArchiveCollectionQuery("feature_films"))
	if k != "https://archive.org/services/search/v1/scrape?q=collection%3Afeature_films+AND+mediatype%3Amovies" {
		t.Fatalf("key = %s", k)
	}
	if strings.Contains(k, "fields") || strings.Contains(k, "count") {
		t.Fatal("the key must depend on the query only")
	}
}

func TestPeerTubeCaptions(t *testing.T) {
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/videos/s3WH3wgB9qJu7tK94uqNWd/captions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		fmt.Fprintf(w, `{"total":3,"data":[
		  {"language":{"id":"fr"},"automaticallyGenerated":true,"captionPath":"/lazy-static/video-captions/a-fr.vtt","fileUrl":"https://cdn.example/a-fr.vtt"},
		  {"language":{"id":"EN"},"captionPath":"/lazy-static/video-captions/a-en.vtt"},
		  {"language":{"id":"de"},"captionPath":"relative/bad.vtt"}]}`)
	}))
	defer srv.Close()
	base = srv.URL

	inst, id, ok := PeerTubeVideoID("https://tube.example/w/s3WH3wgB9qJu7tK94uqNWd")
	if !ok || inst != "https://tube.example" || id != "s3WH3wgB9qJu7tK94uqNWd" {
		t.Fatalf("id = %s %s %v", inst, id, ok)
	}
	if _, _, ok := PeerTubeVideoID("https://tube.example/about"); ok {
		t.Fatal("non-video URL accepted")
	}
	// The test server is plain HTTP, so captionPath entries resolve to
	// non-HTTPS URLs and are dropped; only the absolute https fileUrl survives.
	refs, err := PeerTubeCaptions(context.Background(), srv.Client(), base, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].URL != "https://cdn.example/a-fr.vtt" || refs[0].Lang != "fr" || !refs[0].Auto {
		t.Fatalf("refs = %+v", refs)
	}
}

func TestArchiveCaptions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metadata/AfricaScreams" {
			t.Errorf("path = %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"metadata":{"language":"eng"},"files":[
		  {"name":"Africa_Screams.asr.srt"},{"name":"Africa Screams.mp4"},{"name":"subs/en sub.VTT"}]}`)
	}))
	defer srv.Close()
	if id, ok := ArchiveIdentifier("https://archive.org/details/AfricaScreams"); !ok || id != "AfricaScreams" {
		t.Fatalf("id = %s", id)
	}
	refs, err := ArchiveCaptions(context.Background(), srv.Client(), srv.URL, "AfricaScreams")
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 || refs[0].URL != srv.URL+"/download/AfricaScreams/Africa_Screams.asr.srt" || !refs[0].Auto || refs[0].Lang != "en" {
		t.Fatalf("refs = %+v", refs)
	}
	if refs[1].URL != srv.URL+"/download/AfricaScreams/subs/en%20sub.VTT" || refs[1].Auto {
		t.Fatalf("escaped path = %+v", refs[1])
	}
}
