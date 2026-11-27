package workspace

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"vision/internal/catalog"
	"vision/internal/rules"
)

// Note is a private, timestamped note on a video.
type Note struct {
	ID        string    `json:"id"`
	WorkID    string    `json:"workId,omitempty"`
	Title     string    `json:"title"`
	PageURL   string    `json:"pageUrl"`
	Domain    string    `json:"domain"`
	StartMs   *int      `json:"startMs,omitempty"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	Live      Live      `json:"live"`
}

// NoteInput creates a note.
type NoteInput struct {
	Target
	Body string `json:"body"`
}

func cleanBody(b string) (string, error) {
	b = strings.TrimSpace(b)
	if b == "" || len([]rune(b)) > 10000 {
		return "", fmt.Errorf("%w: a note needs 1 to 10,000 characters", ErrInvalid)
	}
	return b, nil
}

// Notes lists notes, newest first; workID optionally limits them to one work.
func (s *Store) Notes(ctx context.Context, userID, workID string) ([]Note, error) {
	var out []Note
	err := s.tx(ctx, userID, func(tx pgx.Tx) error {
		var err error
		out, err = loadNotes(ctx, tx, workID)
		return err
	})
	return out, err
}

func loadNotes(ctx context.Context, tx pgx.Tx, workID string) ([]Note, error) {
	blocked, err := blockedDomains(ctx, tx)
	if err != nil {
		return nil, err
	}
	a := rules.NewArgs()
	where := "TRUE"
	if workID != "" {
		if !catalog.ValidID(workID) {
			return []Note{}, nil
		}
		where = "n.work_id = " + a.Add(workID)
	}
	rows, err := tx.Query(ctx, `
		SELECT n.id::text, n.work_id::text, n.route_id::text, n.title, n.page_url, n.domain, n.start_ms, n.body, n.created_at, n.updated_at,
		       lr.id, lr.page_url, lr.source_domain, lr.embed_url, lr.playback_mode, lr.seek_capability, `+savedAlive("n")+`
		FROM notes n
		`+liveJoin("n", blocked, a)+`
		WHERE `+where+`
		ORDER BY n.created_at DESC`, a.Values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Note{}
	for rows.Next() {
		var n Note
		var work, route, lid, lpage, ldomain, lembed, lmode, lseek *string
		var alive bool
		if err := rows.Scan(&n.ID, &work, &route, &n.Title, &n.PageURL, &n.Domain, &n.StartMs, &n.Body, &n.CreatedAt, &n.UpdatedAt,
			&lid, &lpage, &ldomain, &lembed, &lmode, &lseek, &alive); err != nil {
			return nil, err
		}
		n.WorkID = deref(work)
		n.Live = scanLive(route, alive, lid, lpage, ldomain, lembed, lmode, lseek)
		if n.Live.Dead && route == nil && work == nil {
			n.Live = Live{PageURL: n.PageURL, Domain: n.Domain, PlaybackMode: "EXTERNAL_HANDOFF"}
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// CreateNote saves a note.
func (s *Store) CreateNote(ctx context.Context, userID string, in NoteInput) (Note, error) {
	body, err := cleanBody(in.Body)
	if err != nil {
		return Note{}, err
	}
	var id string
	err = s.tx(ctx, userID, func(tx pgx.Tx) error {
		sn, err := s.resolveTarget(ctx, tx, in.Target)
		if err != nil {
			return err
		}
		if err := checkCount(ctx, tx, `SELECT count(*) FROM notes`, MaxNotes); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO notes (user_id, work_id, route_id, title, page_url, domain, start_ms, body)
			VALUES (vision_current_user(), $1, $2, $3, $4, $5, $6, $7) RETURNING id::text`,
			sn.workID, sn.routeID, sn.title, sn.pageURL, sn.domain, sn.startMs, body).Scan(&id)
	})
	if err != nil {
		return Note{}, err
	}
	return s.note(ctx, userID, id)
}

func (s *Store) note(ctx context.Context, userID, id string) (Note, error) {
	ns, err := s.Notes(ctx, userID, "")
	if err != nil {
		return Note{}, err
	}
	for _, n := range ns {
		if n.ID == id {
			return n, nil
		}
	}
	return Note{}, ErrNotFound
}

// UpdateNote changes a note's text and, when startMs is given, its time.
func (s *Store) UpdateNote(ctx context.Context, userID, id, body string, startMs *int) (Note, error) {
	body, err := cleanBody(body)
	if err != nil {
		return Note{}, err
	}
	if !catalog.ValidID(id) {
		return Note{}, ErrNotFound
	}
	if startMs != nil && (*startMs < 0 || *startMs > 100*3600*1000) {
		return Note{}, fmt.Errorf("%w: startMs", ErrInvalid)
	}
	err = s.tx(ctx, userID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE notes SET body = $2, start_ms = COALESCE($3, start_ms), updated_at = NOW() WHERE id = $1`,
			id, body, startMs)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return err
	})
	if err != nil {
		return Note{}, err
	}
	return s.note(ctx, userID, id)
}

// DeleteNote deletes a note.
func (s *Store) DeleteNote(ctx context.Context, userID, id string) error {
	return s.deleteOne(ctx, userID, `DELETE FROM notes WHERE id = $1`, id)
}

// ---------- account ----------

// DeleteAccount deletes the user and, through foreign keys, every session,
// rule, topic, collection, item and note they own. Nothing is kept.
func (s *Store) DeleteAccount(ctx context.Context, userID string) error {
	return s.tx(ctx, userID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM users WHERE id = vision_current_user()`)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return err
	})
}

// IsNotFound reports whether err means a missing or foreign row.
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }
