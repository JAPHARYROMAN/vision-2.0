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

// Collection kinds. Each user has exactly one queue.
const (
	KindQueue      = "QUEUE"
	KindCollection = "COLLECTION"
)

// Collection is a queue or a named collection.
type Collection struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	ItemCount int       `json:"itemCount"`
	Items     []Item    `json:"items,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Item is one entry in a collection.
type Item struct {
	ID       string    `json:"id"`
	Position int       `json:"position"`
	WorkID   string    `json:"workId,omitempty"`
	Title    string    `json:"title"`
	PageURL  string    `json:"pageUrl"` // as saved
	Domain   string    `json:"domain"`
	StartMs  *int      `json:"startMs,omitempty"`
	AddedAt  time.Time `json:"addedAt"`
	Live     Live      `json:"live"`
}

func blockedDomains(ctx context.Context, tx pgx.Tx) ([]string, error) {
	var p Profile
	if err := loadProfile(ctx, tx, &p); err != nil {
		return nil, err
	}
	return p.Rules.BlockDomains, nil
}

// Collections lists the user's collections, the queue first. The queue is
// created on first use.
func (s *Store) Collections(ctx context.Context, userID string) ([]Collection, error) {
	var out []Collection
	err := s.tx(ctx, userID, func(tx pgx.Tx) error {
		if _, err := ensureQueue(ctx, tx); err != nil {
			return err
		}
		var err error
		out, err = loadCollections(ctx, tx)
		return err
	})
	return out, err
}

func loadCollections(ctx context.Context, tx pgx.Tx) ([]Collection, error) {
	rows, err := tx.Query(ctx, `
		SELECT c.id::text, c.kind, c.name, c.created_at, c.updated_at,
		       (SELECT count(*) FROM collection_items i WHERE i.collection_id = c.id)
		FROM collections c ORDER BY c.kind = 'QUEUE' DESC, c.created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Collection{}
	for rows.Next() {
		var c Collection
		if err := rows.Scan(&c.ID, &c.Kind, &c.Name, &c.CreatedAt, &c.UpdatedAt, &c.ItemCount); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func ensureQueue(ctx context.Context, tx pgx.Tx) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM collections WHERE kind = 'QUEUE'`).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	err = tx.QueryRow(ctx, `INSERT INTO collections (user_id, kind, name) VALUES (vision_current_user(), 'QUEUE', 'Queue')
		ON CONFLICT (user_id) WHERE kind = 'QUEUE' DO UPDATE SET name = collections.name RETURNING id::text`).Scan(&id)
	return id, err
}

// QueueID returns the user's queue, creating it if needed.
func (s *Store) QueueID(ctx context.Context, userID string) (string, error) {
	var id string
	err := s.tx(ctx, userID, func(tx pgx.Tx) error {
		var err error
		id, err = ensureQueue(ctx, tx)
		return err
	})
	return id, err
}

func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 200 {
		return "", fmt.Errorf("%w: a name of 1 to 200 characters is required", ErrInvalid)
	}
	return name, nil
}

// CreateCollection creates a named collection.
func (s *Store) CreateCollection(ctx context.Context, userID, name string) (Collection, error) {
	c := Collection{Kind: KindCollection}
	name, err := cleanName(name)
	if err != nil {
		return c, err
	}
	c.Name = name
	err = s.tx(ctx, userID, func(tx pgx.Tx) error {
		if err := checkCount(ctx, tx, `SELECT count(*) FROM collections`, MaxCollections); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO collections (user_id, kind, name) VALUES (vision_current_user(), 'COLLECTION', $1)
			RETURNING id::text, created_at, updated_at`, name).Scan(&c.ID, &c.CreatedAt, &c.UpdatedAt)
	})
	return c, err
}

// RenameCollection renames a collection (not the queue).
func (s *Store) RenameCollection(ctx context.Context, userID, id, name string) error {
	name, err := cleanName(name)
	if err != nil {
		return err
	}
	if !catalog.ValidID(id) {
		return ErrNotFound
	}
	return s.tx(ctx, userID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE collections SET name = $2, updated_at = NOW() WHERE id = $1 AND kind = 'COLLECTION'`, id, name)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return err
	})
}

// DeleteCollection deletes a collection and its items (not the queue).
func (s *Store) DeleteCollection(ctx context.Context, userID, id string) error {
	return s.deleteOne(ctx, userID, `DELETE FROM collections WHERE id = $1 AND kind = 'COLLECTION'`, id)
}

// Collection returns one collection with its items, each re-resolved to a
// live route.
func (s *Store) Collection(ctx context.Context, userID, id string) (Collection, error) {
	var c Collection
	if !catalog.ValidID(id) {
		return c, ErrNotFound
	}
	err := s.tx(ctx, userID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT id::text, kind, name, created_at, updated_at FROM collections WHERE id = $1`, id).
			Scan(&c.ID, &c.Kind, &c.Name, &c.CreatedAt, &c.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		c.Items, err = loadItems(ctx, tx, id)
		c.ItemCount = len(c.Items)
		return err
	})
	return c, err
}

func loadItems(ctx context.Context, tx pgx.Tx, collectionID string) ([]Item, error) {
	blocked, err := blockedDomains(ctx, tx)
	if err != nil {
		return nil, err
	}
	a := rules.NewArgs(collectionID)
	rows, err := tx.Query(ctx, `
		SELECT i.id::text, i.position, i.work_id::text, i.route_id::text, i.title, i.page_url, i.domain, i.start_ms, i.added_at,
		       lr.id, lr.page_url, lr.source_domain, lr.embed_url, lr.playback_mode, lr.seek_capability, `+savedAlive("i")+`
		FROM collection_items i
		`+liveJoin("i", blocked, a)+`
		WHERE i.collection_id = $1
		ORDER BY i.position, i.added_at`, a.Values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Item{}
	for rows.Next() {
		var it Item
		var work, route, lid, lpage, ldomain, lembed, lmode, lseek *string
		var alive bool
		if err := rows.Scan(&it.ID, &it.Position, &work, &route, &it.Title, &it.PageURL, &it.Domain, &it.StartMs, &it.AddedAt,
			&lid, &lpage, &ldomain, &lembed, &lmode, &lseek, &alive); err != nil {
			return nil, err
		}
		it.WorkID = deref(work)
		it.Live = scanLive(route, alive, lid, lpage, ldomain, lembed, lmode, lseek)
		if it.Live.Dead && route == nil && work == nil {
			// A page outside the index (a provider's page): nothing to
			// re-resolve, and nothing known to be dead.
			it.Live = Live{PageURL: it.PageURL, Domain: it.Domain, PlaybackMode: "EXTERNAL_HANDOFF"}
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// AddItem appends an item to a collection. Adding a route that is already in
// the collection returns the existing item.
func (s *Store) AddItem(ctx context.Context, userID, collectionID string, t Target) (Item, error) {
	var it Item
	if !catalog.ValidID(collectionID) {
		return it, ErrNotFound
	}
	err := s.tx(ctx, userID, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM collections WHERE id = $1)`, collectionID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		sn, err := s.resolveTarget(ctx, tx, t)
		if err != nil {
			return err
		}
		var dup string
		err = tx.QueryRow(ctx, `SELECT id::text FROM collection_items WHERE collection_id = $1 AND page_url = $2
			AND start_ms IS NOT DISTINCT FROM $3`, collectionID, sn.pageURL, sn.startMs).Scan(&dup)
		if err == nil {
			it.ID = dup
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := checkCount(ctx, tx, `SELECT count(*) FROM collection_items WHERE collection_id = $1`, MaxItems, collectionID); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `
			INSERT INTO collection_items (collection_id, user_id, position, work_id, route_id, title, page_url, domain, start_ms)
			VALUES ($1, vision_current_user(),
			        COALESCE((SELECT max(position) + 1 FROM collection_items WHERE collection_id = $1), 0),
			        $2, $3, $4, $5, $6, $7)
			RETURNING id::text`, collectionID, sn.workID, sn.routeID, sn.title, sn.pageURL, sn.domain, sn.startMs).Scan(&it.ID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE collections SET updated_at = NOW() WHERE id = $1`, collectionID)
		return err
	})
	if err != nil {
		return it, err
	}
	c, err := s.Collection(ctx, userID, collectionID)
	if err != nil {
		return it, err
	}
	for _, x := range c.Items {
		if x.ID == it.ID {
			return x, nil
		}
	}
	return it, ErrNotFound
}

// RemoveItem removes an item.
func (s *Store) RemoveItem(ctx context.Context, userID, collectionID, itemID string) error {
	if !catalog.ValidID(collectionID) || !catalog.ValidID(itemID) {
		return ErrNotFound
	}
	return s.tx(ctx, userID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM collection_items WHERE id = $1 AND collection_id = $2`, itemID, collectionID)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return err
	})
}

// Reorder sets the item order. ids must list exactly the collection's items.
func (s *Store) Reorder(ctx context.Context, userID, collectionID string, ids []string) error {
	if !catalog.ValidID(collectionID) {
		return ErrNotFound
	}
	return s.tx(ctx, userID, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM collection_items WHERE collection_id = $1`, collectionID).Scan(&n); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if !catalog.ValidID(id) || seen[id] {
				return fmt.Errorf("%w: order must list each item once", ErrInvalid)
			}
			seen[id] = true
		}
		if n != len(ids) {
			return fmt.Errorf("%w: order must list each item once", ErrInvalid)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE collection_items i SET position = o.pos - 1
			FROM unnest($2::uuid[]) WITH ORDINALITY AS o(id, pos)
			WHERE i.id = o.id AND i.collection_id = $1`, collectionID, ids)
		if err != nil {
			return err
		}
		if int(tag.RowsAffected()) != n {
			return fmt.Errorf("%w: order must list each item once", ErrInvalid)
		}
		return nil
	})
}
