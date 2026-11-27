package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"vision/internal/graph"
	"vision/internal/ingest"
	"vision/internal/timeline"
	"vision/internal/workspace"
)

func TestReviewQueueIsForReviewersAndMergesInvalidateCache(t *testing.T) {
	f := wsSetup(t)
	ctx := context.Background()
	var invalidated []string
	f.srv = New(f.works, domainResolver{}, Config{DefaultRegion: "TZ", Static: fstest.MapFS{}, Auth: fakeAuth{},
		Workspace: f.srv.cfg.Workspace, Graph: graph.New(f.owner), Timeline: timeline.New(f.owner, nil),
		Invalidate: func(_ context.Context, ids []string) { invalidated = append(invalidated, ids...) }},
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	desc := strings.Repeat("Full recording of the annual lecture on coastal erosion, with questions from the audience. ", 2)
	for i, page := range []string{"https://" + wsDom + "/v/1", "https://" + wsDom + "/v/2"} {
		if _, err := f.ing.Upsert(ctx, ingest.Candidate{PageURL: page, Title: "Coastal erosion lecture", Description: desc,
			DurationSec: 3000 + i, Via: ingest.ViaPeerTube}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := graph.New(f.owner).Generate(ctx); err != nil {
		t.Fatal(err)
	}

	user, reviewer := f.user(t, "plain"), f.user(t, "reviewer")
	adminUsers[reviewer] = true
	t.Cleanup(func() { delete(adminUsers, reviewer) })

	if rec := f.do(t, user, "GET", "/api/v1/review", nil); rec.Code != 403 {
		t.Fatalf("non-reviewer: %d", rec.Code)
	}
	if rec := f.do(t, "", "GET", "/api/v1/review", nil); rec.Code != 401 {
		t.Fatalf("signed out: %d", rec.Code)
	}
	var q struct {
		Total      int               `json:"total"`
		Candidates []graph.Candidate `json:"candidates"`
	}
	rec := f.do(t, reviewer, "GET", "/api/v1/review", nil)
	json.Unmarshal(rec.Body.Bytes(), &q)
	var cand graph.Candidate
	for _, c := range q.Candidates {
		if c.A.Title == "Coastal erosion lecture" {
			cand = c
		}
	}
	if cand.ID == "" {
		t.Fatalf("queue: %s", rec.Body)
	}
	// The pair is shown publicly as "possibly the same work".
	rec = f.do(t, "", "GET", "/api/v1/works/"+cand.A.ID+"/related", nil)
	if !strings.Contains(rec.Body.String(), cand.B.ID) {
		t.Fatalf("related: %s", rec.Body)
	}
	if rec := f.do(t, reviewer, "POST", "/api/v1/review/"+cand.ID+"/confirm", map[string]string{"relation": "BOGUS"}); rec.Code != 400 {
		t.Fatalf("bad relation: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(t, reviewer, "POST", "/api/v1/review/"+cand.ID+"/confirm", map[string]string{}, "Sec-Fetch-Site", "cross-site"); rec.Code != 403 {
		t.Fatalf("cross-site confirm: %d", rec.Code)
	}
	rec = f.do(t, reviewer, "POST", "/api/v1/review/"+cand.ID+"/confirm", map[string]string{})
	var m graph.Merge
	json.Unmarshal(rec.Body.Bytes(), &m)
	if rec.Code != 200 || m.Survivor == "" || len(invalidated) != 2 {
		t.Fatalf("confirm: %d %s invalidated=%v", rec.Code, rec.Body, invalidated)
	}
	if rec := f.do(t, reviewer, "POST", "/api/v1/review/merges/"+m.Absorbed+"/undo", map[string]string{}); rec.Code != 200 {
		t.Fatalf("undo: %d %s", rec.Code, rec.Body)
	}
}

func TestTopicTimelineMovesCheckpoint(t *testing.T) {
	f := wsSetup(t)
	ctx := context.Background()
	f.srv = New(f.works, domainResolver{}, Config{DefaultRegion: "TZ", Static: fstest.MapFS{}, Auth: fakeAuth{},
		Workspace: f.srv.cfg.Workspace, Timeline: timeline.New(f.owner, nil)}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	today := time.Now().UTC().Format("2006-01-02")
	for i, title := range []string{"Volcano erupts near the coast", "Volcano eruption: reaction and analysis"} {
		f.ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + wsDom + "/t/" + string(rune('a'+i)), Title: title, UploadDate: today, Via: ingest.ViaPeerTube})
	}
	u := f.user(t, "topics")
	ws := workspace.New(f.srv.cfg.Workspace.DB())
	topic, err := ws.SaveTopic(ctx, u, workspace.Topic{Query: "volcano"})
	if err != nil {
		t.Fatal(err)
	}
	rec := f.do(t, u, "GET", "/api/v1/topics/"+topic.ID+"/timeline", nil)
	var out struct {
		Topic    workspace.Topic   `json:"topic"`
		Timeline timeline.Timeline `json:"timeline"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || out.Timeline.Items != 2 || out.Timeline.Since != nil {
		t.Fatalf("first visit: %d %s", rec.Code, rec.Body)
	}
	roles := map[string]int{}
	for _, e := range out.Timeline.Events {
		roles["p"] += len(e.Primary)
		roles["c"] += len(e.Commentary)
	}
	if roles["p"] != 1 || roles["c"] != 1 {
		t.Fatalf("roles: %+v", out.Timeline.Events)
	}
	// Second visit: the checkpoint is set, and nothing is new.
	json.Unmarshal(f.do(t, u, "GET", "/api/v1/topics/"+topic.ID+"/timeline", nil).Body.Bytes(), &out)
	if out.Timeline.Since == nil || out.Timeline.New != 0 {
		t.Fatalf("second visit: since=%v new=%d", out.Timeline.Since, out.Timeline.New)
	}
	// Public timelines work signed out.
	if rec := f.do(t, "", "GET", "/api/v1/timeline?q=volcano", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Volcano erupts") {
		t.Fatalf("public: %d %s", rec.Code, rec.Body)
	}
}
