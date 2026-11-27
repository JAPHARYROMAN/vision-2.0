package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/ingest"
	"vision/internal/rules"
	"vision/internal/testdb"
)

const dom = "workspace-test.example"
const otherDom = "workspace-mirror-test.example"

// appURL turns the test database URL into the same database reached as the
// vision_app role, the one the workspace runs as in production.
func appURL(t *testing.T) string {
	u, err := url.Parse(testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("vision_app", "vision-app-dev-only")
	return u.String()
}

type fixture struct {
	ws    *Store
	owner *pgxpool.Pool
	app   *pgxpool.Pool
	ing   *ingest.Store
}

func setup(t *testing.T) fixture {
	t.Helper()
	ctx := context.Background()
	owner, err := pgxpool.New(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	app, err := pgxpool.New(ctx, appURL(t))
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		owner.Exec(ctx, `DELETE FROM users WHERE issuer = 'https://idp.workspace-test.example'`)
		owner.Exec(ctx, `DELETE FROM availability_routes WHERE source_domain IN ($1, $2)`, dom, otherDom)
		owner.Exec(ctx, `DELETE FROM canonical_works WHERE metadata->>'source_domain' = $1`, dom)
		owner.Exec(ctx, `DELETE FROM domain_policies WHERE domain IN ($1, $2)`, dom, otherDom)
	}
	clean()
	t.Cleanup(func() { clean(); app.Close(); owner.Close() })
	return fixture{ws: New(app), owner: owner, app: app, ing: ingest.NewStore(owner)}
}

func (f fixture) user(t *testing.T, sub string) string {
	t.Helper()
	var id string
	if err := f.owner.QueryRow(context.Background(), `INSERT INTO users (issuer, subject, display_name)
		VALUES ('https://idp.workspace-test.example', $1, $1) RETURNING id::text`, sub).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f fixture) route(t *testing.T, slug string) ingest.Result {
	t.Helper()
	r, err := f.ing.Upsert(context.Background(), ingest.Candidate{
		PageURL: "https://" + dom + "/videos/watch/" + slug, Title: "Video " + slug, Via: ingest.ViaPeerTube})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRoleCannotBypassRLS(t *testing.T) {
	f := setup(t)
	if err := f.ws.CheckRole(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := New(f.owner).CheckRole(context.Background()); err == nil {
		t.Fatal("the owner role should be refused")
	}
}

func TestRowLevelSecurityIsolatesUsers(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	alice, bob := f.user(t, "alice"), f.user(t, "bob")
	r := f.route(t, "a")

	if _, err := f.ws.CreateNote(ctx, alice, NoteInput{Target: Target{RouteID: r.RouteID}, Body: "alice's secret"}); err != nil {
		t.Fatal(err)
	}
	topic, err := f.ws.SaveTopic(ctx, alice, Topic{Query: "volcanoes"})
	if err != nil {
		t.Fatal(err)
	}
	aliceQueue, _ := f.ws.QueueID(ctx, alice)

	// Bob's store calls see nothing of Alice's.
	if ns, _ := f.ws.Notes(ctx, bob, ""); len(ns) != 0 {
		t.Fatalf("bob sees notes: %+v", ns)
	}
	if err := f.ws.DeleteTopic(ctx, bob, topic.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob deleted alice's topic: %v", err)
	}
	if _, err := f.ws.AddItem(ctx, bob, aliceQueue, Target{RouteID: r.RouteID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob added to alice's queue: %v", err)
	}

	// Raw SQL as vision_app, with no user filter at all: the policies alone
	// must hide Alice's rows from Bob and from a request with no user.
	for _, who := range []string{bob, ""} {
		tx, err := f.app.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tx.Exec(ctx, `SELECT set_config('vision.user_id', $1, true)`, who)
		var n int
		tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM notes) + (SELECT count(*) FROM saved_topics) +
			(SELECT count(*) FROM collections) + (SELECT count(*) FROM users WHERE id <> NULLIF($1, '')::uuid OR $1 = '')`, who).Scan(&n)
		if n != 0 {
			t.Fatalf("user %q sees %d foreign rows", who, n)
		}
		// Writing a row for someone else is refused by WITH CHECK.
		if _, err := tx.Exec(ctx, `INSERT INTO notes (user_id, title, page_url, domain, body) VALUES ($1, 't', 'https://x.example/', 'x.example', 'forged')`, alice); err == nil {
			t.Fatalf("user %q forged a note for alice", who)
		}
		tx.Rollback(ctx)
	}
	// And vision_app cannot touch sessions or sign-in state directly.
	if _, err := f.app.Exec(ctx, `SELECT * FROM auth_requests`); err == nil {
		t.Fatal("vision_app can read auth_requests")
	}
}

func TestNotesSurviveDeadRoutes(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	u := f.user(t, "carol")
	a := f.route(t, "orig")
	// A second, inline-playable route of the same work on another site.
	f.owner.Exec(ctx, `INSERT INTO domain_policies (domain) VALUES ($1) ON CONFLICT DO NOTHING`, otherDom)
	var mirror string
	if err := f.owner.QueryRow(ctx, `INSERT INTO availability_routes (work_id, source_domain, page_url, embed_url, relation_type, access_type, playback_mode)
		VALUES ($1, $2, 'https://`+otherDom+`/v/1', 'https://`+otherDom+`/embed/1', 'MIRROR_HOST', 'FREE_OPEN', 'INLINE_SANDBOX') RETURNING id::text`,
		a.WorkID, otherDom).Scan(&mirror); err != nil {
		t.Fatal(err)
	}
	start := 754000
	n, err := f.ws.CreateNote(ctx, u, NoteInput{Target: Target{RouteID: a.RouteID, StartMs: &start}, Body: "the key argument"})
	if err != nil {
		t.Fatal(err)
	}
	if n.Live.RouteID != a.RouteID || n.Live.Replaced || n.Title != "Video orig" || n.Domain != dom {
		t.Fatalf("fresh note: %+v", n)
	}
	q, _ := f.ws.QueueID(ctx, u)
	if _, err := f.ws.AddItem(ctx, u, q, Target{RouteID: a.RouteID}); err != nil {
		t.Fatal(err)
	}

	// The original route dies: the note now plays from the mirror.
	f.owner.Exec(ctx, `UPDATE availability_routes SET is_alive = false WHERE id = $1`, a.RouteID)
	ns, _ := f.ws.Notes(ctx, u, "")
	if len(ns) != 1 || ns[0].Live.RouteID != mirror || !ns[0].Live.Replaced || ns[0].Live.EmbedURL == "" {
		t.Fatalf("after death: %+v", ns)
	}

	// Blocking the mirror's site hides it as a replacement.
	if _, err := f.ws.SetRules(ctx, u, rules.Rules{BlockDomains: []string{otherDom}}); err != nil {
		t.Fatal(err)
	}
	ns, _ = f.ws.Notes(ctx, u, "")
	if !ns[0].Live.Dead || ns[0].Live.Blocked {
		t.Fatalf("blocked replacement still offered: %+v", ns[0].Live)
	}
	// Blocking the original's own (live) site says so, rather than "dead".
	f.owner.Exec(ctx, `UPDATE availability_routes SET is_alive = true WHERE id = $1`, a.RouteID)
	f.ws.SetRules(ctx, u, rules.Rules{BlockDomains: []string{dom}})
	ns, _ = f.ws.Notes(ctx, u, "")
	if ns[0].Live.RouteID != mirror {
		t.Fatalf("with the original's site blocked, the mirror should play: %+v", ns[0].Live)
	}
	f.ws.SetRules(ctx, u, rules.Rules{BlockDomains: []string{dom, otherDom}})
	ns, _ = f.ws.Notes(ctx, u, "")
	if !ns[0].Live.Blocked || ns[0].Live.Dead {
		t.Fatalf("expected blocked, got %+v", ns[0].Live)
	}
	f.owner.Exec(ctx, `UPDATE availability_routes SET is_alive = false WHERE id = $1`, a.RouteID)
	f.ws.SetRules(ctx, u, rules.Rules{})

	// The original page is removed from the index entirely (an opt-out, say).
	if _, err := f.ing.DeletePage(ctx, "https://"+dom+"/videos/watch/orig"); err != nil {
		t.Fatal(err)
	}
	ns, _ = f.ws.Notes(ctx, u, "")
	if len(ns) != 1 || ns[0].Body != "the key argument" || *ns[0].StartMs != start || ns[0].PageURL != "https://"+dom+"/videos/watch/orig" {
		t.Fatalf("note lost after route removal: %+v", ns)
	}
	if ns[0].Live.RouteID != mirror {
		t.Fatalf("note not re-resolved through its work: %+v", ns[0].Live)
	}
	c, _ := f.ws.Collection(ctx, u, q)
	if len(c.Items) != 1 || c.Items[0].Live.RouteID != mirror {
		t.Fatalf("queue item not re-resolved: %+v", c.Items)
	}

	// Every route gone: the snapshot remains, marked dead.
	f.owner.Exec(ctx, `UPDATE availability_routes SET is_alive = false WHERE id = $1`, mirror)
	ns, _ = f.ws.Notes(ctx, u, "")
	if !ns[0].Live.Dead || ns[0].Title != "Video orig" {
		t.Fatalf("dead note: %+v", ns[0])
	}
}

func TestQueueCollectionsAndOrder(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	u := f.user(t, "dan")
	r1, r2 := f.route(t, "one"), f.route(t, "two")
	cs, err := f.ws.Collections(ctx, u)
	if err != nil || len(cs) != 1 || cs[0].Kind != KindQueue {
		t.Fatalf("collections = %+v, %v", cs, err)
	}
	q := cs[0].ID
	i1, _ := f.ws.AddItem(ctx, u, q, Target{RouteID: r1.RouteID})
	i2, _ := f.ws.AddItem(ctx, u, q, Target{RouteID: r2.RouteID})
	ext, err := f.ws.AddItem(ctx, u, q, Target{PageURL: "https://www.provider.example/title/9", Title: "On a provider"})
	if err != nil || ext.Domain != "provider.example" || ext.Live.PlaybackMode != "EXTERNAL_HANDOFF" {
		t.Fatalf("external item: %+v %v", ext, err)
	}
	again, _ := f.ws.AddItem(ctx, u, q, Target{RouteID: r1.RouteID})
	if again.ID != i1.ID {
		t.Fatal("adding the same route twice made a duplicate")
	}
	if err := f.ws.Reorder(ctx, u, q, []string{ext.ID, i2.ID, i1.ID}); err != nil {
		t.Fatal(err)
	}
	c, _ := f.ws.Collection(ctx, u, q)
	if len(c.Items) != 3 || c.Items[0].ID != ext.ID || c.Items[2].ID != i1.ID {
		t.Fatalf("order = %+v", c.Items)
	}
	if err := f.ws.Reorder(ctx, u, q, []string{i1.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("partial reorder: %v", err)
	}
	if _, err := f.ws.AddItem(ctx, u, q, Target{PageURL: "javascript:alert(1)"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("javascript URL accepted: %v", err)
	}
	if err := f.ws.DeleteCollection(ctx, u, q); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the queue was deletable: %v", err)
	}
	col, _ := f.ws.CreateCollection(ctx, u, "Volcano lectures")
	f.ws.AddItem(ctx, u, col.ID, Target{RouteID: r2.RouteID})
	if err := f.ws.DeleteCollection(ctx, u, col.ID); err != nil {
		t.Fatal(err)
	}
}

func TestExportAndDeleteAccountLeaveNothing(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	u := f.user(t, "erin")
	r := f.route(t, "x")
	start := 65000
	f.ws.SetRules(ctx, u, rules.Rules{BlockDomains: []string{"spam.example"}, Languages: []string{"sw"}})
	f.ws.SaveTopic(ctx, u, Topic{Name: "Sea level", Query: "sea level rise", Search: "moments"})
	q, _ := f.ws.QueueID(ctx, u)
	f.ws.AddItem(ctx, u, q, Target{RouteID: r.RouteID, StartMs: &start})
	f.ws.CreateNote(ctx, u, NoteInput{Target: Target{RouteID: r.RouteID, StartMs: &start}, Body: "line one\nline [two]"})
	f.owner.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ('\x01', $1, NOW() + interval '1 day')`, u)

	e, err := f.ws.Export(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(e)
	for _, want := range []string{`"format":"vision-workspace"`, `"sea level rise"`, `line one\nline [two]`, `"spam.example"`, `"startMs":65000`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("JSON export lacks %s", want)
		}
	}
	if strings.Contains(string(raw), u) || strings.Contains(string(raw), "idp.workspace-test") {
		t.Error("export leaks the internal user id or issuer")
	}
	md := Markdown(e)
	for _, want := range []string{"## Queue", "Video x", "at 1:05", "> line one", `> line [two]`, "Blocked sites: spam.example", "?start=65"} {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown export lacks %q:\n%s", want, md)
		}
	}

	if err := f.ws.DeleteAccount(ctx, u); err != nil {
		t.Fatal(err)
	}
	// Checked as the owner, which RLS does not filter: nothing remains.
	var left int
	f.owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM users WHERE id = $1) + (SELECT count(*) FROM sessions WHERE user_id = $1) +
		(SELECT count(*) FROM saved_topics WHERE user_id = $1) + (SELECT count(*) FROM collections WHERE user_id = $1) +
		(SELECT count(*) FROM collection_items WHERE user_id = $1) + (SELECT count(*) FROM notes WHERE user_id = $1)`, u).Scan(&left)
	if left != 0 {
		t.Fatalf("%d rows remain after account deletion", left)
	}
	if err := f.ws.DeleteAccount(ctx, u); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestClock(t *testing.T) {
	for ms, want := range map[int]string{0: "0:00", 65000: "1:05", 3723000: "1:02:03"} {
		if got := Clock(ms); got != want {
			t.Errorf("Clock(%d) = %s, want %s", ms, got, want)
		}
	}
}

func TestKnownPageURLBecomesRoute(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	u := f.user(t, "frank")
	r := f.route(t, "byurl")
	q, _ := f.ws.QueueID(ctx, u)
	it, err := f.ws.AddItem(ctx, u, q, Target{PageURL: "https://" + dom + "/videos/watch/byurl", Title: "client title"})
	if err != nil {
		t.Fatal(err)
	}
	if it.Live.RouteID != r.RouteID || it.WorkID != r.WorkID || it.Title != "Video byurl" {
		t.Fatalf("item = %+v", it)
	}
}
