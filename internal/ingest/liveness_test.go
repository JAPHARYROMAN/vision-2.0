package ingest

import (
	"context"
	"testing"
	"time"
)

func TestLivenessThresholdsAndSpacing(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()

	def, _ := s.Upsert(ctx, Candidate{PageURL: "https://" + testDomain + "/live/def", Title: "D"})
	heur, _ := s.Upsert(ctx, Candidate{PageURL: "https://" + testDomain + "/live/heur", Title: "H"})
	backdate := func(id string) {
		pool.Exec(ctx, `UPDATE availability_routes SET last_failure_at = last_failure_at - interval '7 hours' WHERE id = $1`, id)
	}

	// Definitive: dead on the 2nd spaced failure.
	if dead, _ := s.RecordFailure(ctx, def.RouteID, true); dead {
		t.Fatal("one failure must not kill a route")
	}
	if dead, _ := s.RecordFailure(ctx, def.RouteID, true); dead {
		t.Fatal("a second failure within 6 h must not count")
	}
	backdate(def.RouteID)
	if dead, _ := s.RecordFailure(ctx, def.RouteID, true); !dead {
		t.Fatal("two spaced definitive failures should kill the route")
	}

	// Heuristic: needs three spaced failures; an alive answer resets.
	s.RecordFailure(ctx, heur.RouteID, false)
	backdate(heur.RouteID)
	s.RecordFailure(ctx, heur.RouteID, false)
	s.RecordAlive(ctx, heur.RouteID)
	backdate(heur.RouteID)
	if dead, _ := s.RecordFailure(ctx, heur.RouteID, false); dead {
		t.Fatal("RecordAlive must reset the count")
	}

	// Due selection skips dead routes and fresh ones.
	pool.Exec(ctx, `UPDATE availability_routes SET last_verified_at = NOW() - interval '10 days' WHERE source_domain = $1`, testDomain)
	due, err := s.RoutesDue(ctx, 3*24*time.Hour, 100)
	if err != nil {
		t.Fatal(err)
	}
	var mine []string
	for _, r := range due {
		if r.ID == def.RouteID || r.ID == heur.RouteID {
			mine = append(mine, r.ID)
		}
	}
	if len(mine) != 1 || mine[0] != heur.RouteID {
		t.Fatalf("due = %v; the dead route must be excluded", mine)
	}

	// Unknown pushes the next check to retryIn from now.
	s.RecordUnknown(ctx, heur.RouteID, 3*24*time.Hour, 6*time.Hour)
	var dueAgainIn float64
	pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM (last_verified_at + interval '3 days' - NOW())) FROM availability_routes WHERE id = $1`, heur.RouteID).Scan(&dueAgainIn)
	if dueAgainIn < 5.9*3600 || dueAgainIn > 6.1*3600 {
		t.Fatalf("next check in %.0f s, want ~6 h", dueAgainIn)
	}
}
