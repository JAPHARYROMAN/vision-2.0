package catalog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"vision/internal/tmdb"
)

// TMDBSource is the part of the TMDB client the importer uses.
type TMDBSource interface {
	Popular(ctx context.Context, k tmdb.Kind, page int) ([]tmdb.Summary, int, error)
	Details(ctx context.Context, k tmdb.Kind, id int) (tmdb.Details, error)
}

// Store is the part of Repo the importer writes to.
type Store interface {
	UpsertTMDB(ctx context.Context, d tmdb.Details, fetchedAt time.Time) (string, error)
}

// ImportStats summarises an import run.
type ImportStats struct {
	Listed   int
	Imported int
	Skipped  int // titles that disappeared between listing and detail fetch
}

// Importer copies popular TMDB titles into the catalog.
type Importer struct {
	Source TMDBSource
	Store  Store
	Now    func() time.Time
	// Progress, when set, is called after each title.
	Progress func(kind tmdb.Kind, title string)
}

// ImportPopular imports pages 1..pages of popular titles of kind k.
func (im *Importer) ImportPopular(ctx context.Context, k tmdb.Kind, pages int) (ImportStats, error) {
	var st ImportStats
	now := im.Now
	if now == nil {
		now = time.Now
	}
	for page := 1; page <= pages; page++ {
		items, total, err := im.Source.Popular(ctx, k, page)
		if err != nil {
			return st, fmt.Errorf("list %s page %d: %w", k, page, err)
		}
		st.Listed += len(items)
		for _, it := range items {
			d, err := im.Source.Details(ctx, k, it.ID)
			if errors.Is(err, tmdb.ErrNotFound) {
				st.Skipped++
				continue
			}
			if err != nil {
				return st, fmt.Errorf("details %s %d: %w", k, it.ID, err)
			}
			if _, err := im.Store.UpsertTMDB(ctx, d, now()); err != nil {
				return st, err
			}
			st.Imported++
			if im.Progress != nil {
				im.Progress(k, d.Title)
			}
		}
		if page >= total {
			break
		}
	}
	return st, nil
}
