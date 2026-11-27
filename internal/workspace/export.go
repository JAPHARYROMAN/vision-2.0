package workspace

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"vision/internal/moments"
	"vision/internal/rules"
)

// Export is everything VISION holds for a user, in a documented, versioned
// format. It contains no internal user ID, issuer or session data.
type Export struct {
	Format      string       `json:"format"` // "vision-workspace"
	Version     int          `json:"version"`
	ExportedAt  time.Time    `json:"exportedAt"`
	Profile     Profile      `json:"profile"`
	Topics      []Topic      `json:"topics"`
	Collections []Collection `json:"collections"`
	Notes       []Note       `json:"notes"`
}

// Export gathers the user's whole workspace in one consistent snapshot.
func (s *Store) Export(ctx context.Context, userID string) (Export, error) {
	e := Export{Format: "vision-workspace", Version: 1, ExportedAt: time.Now().UTC()}
	err := s.txWith(ctx, userID, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := loadProfile(ctx, tx, &e.Profile); err != nil {
			return err
		}
		var err error
		if e.Topics, err = loadTopics(ctx, tx); err != nil {
			return err
		}
		if e.Collections, err = loadCollections(ctx, tx); err != nil {
			return err
		}
		for i := range e.Collections {
			if e.Collections[i].Items, err = loadItems(ctx, tx, e.Collections[i].ID); err != nil {
				return err
			}
		}
		e.Notes, err = loadNotes(ctx, tx, "")
		return err
	})
	return e, err
}

// Markdown renders an export for reading.
func Markdown(e Export) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# VISION workspace\n\nExported %s.\n\n", e.ExportedAt.Format("2 January 2006, 15:04 UTC"))
	if e.Profile.DisplayName != "" {
		fmt.Fprintf(&b, "Account: %s, created %s.\n\n", mdText(e.Profile.DisplayName), e.Profile.CreatedAt.UTC().Format("2 January 2006"))
	}

	b.WriteString("## Rules\n\n")
	if e.Profile.Rules.IsZero() {
		b.WriteString("No saved rules.\n\n")
	} else {
		writeRules(&b, e.Profile.Rules)
		b.WriteString("\n")
	}

	b.WriteString("## Saved topics\n\n")
	if len(e.Topics) == 0 {
		b.WriteString("None.\n\n")
	}
	for _, t := range e.Topics {
		fmt.Fprintf(&b, "- **%s**: \"%s\" (%s)\n", mdText(t.Name), mdText(t.Query), t.Search)
		if !t.Rules.IsZero() {
			var rb strings.Builder
			writeRules(&rb, t.Rules)
			for _, line := range strings.Split(strings.TrimSpace(rb.String()), "\n") {
				b.WriteString("  " + line + "\n")
			}
		}
	}
	if len(e.Topics) > 0 {
		b.WriteString("\n")
	}

	for _, c := range e.Collections {
		fmt.Fprintf(&b, "## %s\n\n", mdText(c.Name))
		if len(c.Items) == 0 {
			b.WriteString("Empty.\n\n")
			continue
		}
		for i, it := range c.Items {
			fmt.Fprintf(&b, "%d. [%s](%s) on %s%s%s\n", i+1, mdText(it.Title), mdURL(link(it.PageURL, it.StartMs)), it.Domain,
				atTime(it.StartMs), liveNote(it.Live, it.PageURL))
		}
		b.WriteString("\n")
	}

	b.WriteString("## Notes\n\n")
	if len(e.Notes) == 0 {
		b.WriteString("None.\n")
	}
	for _, n := range e.Notes {
		fmt.Fprintf(&b, "### %s%s\n\n", mdText(n.Title), atTime(n.StartMs))
		fmt.Fprintf(&b, "[%s](%s)%s. Written %s.\n\n", n.Domain, mdURL(link(n.PageURL, n.StartMs)), liveNote(n.Live, n.PageURL),
			n.CreatedAt.UTC().Format("2 January 2006"))
		for _, line := range strings.Split(n.Body, "\n") {
			b.WriteString("> " + line + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func writeRules(b *strings.Builder, r rules.Rules) {
	if len(r.BlockDomains) > 0 {
		fmt.Fprintf(b, "- Blocked sites: %s\n", strings.Join(r.BlockDomains, ", "))
	}
	if len(r.BlockCreators) > 0 {
		fmt.Fprintf(b, "- Blocked creators: %s\n", mdText(strings.Join(r.BlockCreators, ", ")))
	}
	if len(r.Languages) > 0 {
		fmt.Fprintf(b, "- Spoken languages: %s\n", strings.Join(r.Languages, ", "))
	}
	if len(r.Types) > 0 {
		fmt.Fprintf(b, "- Kinds: %s\n", strings.ToLower(strings.ReplaceAll(strings.Join(r.Types, ", "), "_", " ")))
	}
	if r.YearFrom != 0 || r.YearTo != 0 {
		fmt.Fprintf(b, "- Years: %s to %s\n", yearOr(r.YearFrom, "any"), yearOr(r.YearTo, "any"))
	}
}

func yearOr(y int, def string) string {
	if y == 0 {
		return def
	}
	return fmt.Sprint(y)
}

func link(page string, startMs *int) string {
	if startMs == nil {
		return page
	}
	return moments.DeepLink(page, *startMs/1000)
}

func atTime(ms *int) string {
	if ms == nil {
		return ""
	}
	return " at " + Clock(*ms)
}

// Clock formats milliseconds as h:mm:ss or m:ss.
func Clock(ms int) string {
	s := ms / 1000
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func liveNote(l Live, saved string) string {
	switch {
	case l.Blocked:
		return " (on a site you blocked)"
	case l.Dead:
		return " (no longer available anywhere VISION knows)"
	case l.Replaced && l.PageURL != "" && l.PageURL != saved:
		return fmt.Sprintf(" (now also at [%s](%s))", l.Domain, mdURL(l.PageURL))
	}
	return ""
}

// mdText keeps third-party titles from breaking Markdown structure.
func mdText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, "*", `\*`, "_", `\_`, "`", "\\`", "<", "&lt;", ">", "&gt;", "#", `\#`).Replace(s)
}

func mdURL(u string) string {
	return strings.NewReplacer("(", "%28", ")", "%29", " ", "%20").Replace(u)
}
