package watchlist

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("watchlist_source_snapshot", "watchlist")
	store.Register("watchlist_source_snapshot", 1, `CREATE INDEX IF NOT EXISTS watchlist_items_source ON watchlist_items(source,user_id,item_key);`)
}

type sourceScope struct {
	source     string
	viewer     int64
	allViewers bool
}

type sourceMembership struct {
	viewer int64
	key    core.RatingKey
}

type sourceDiff struct {
	keys           map[core.RatingKey]bool
	newTitles      []core.Title
	added, removed int
	total          int
}

// reconcileSource applies observed titles within the scope and removes absent
// memberships only for complete snapshots. Existing rows retain their history.
func (s *Service) reconcileSource(ctx context.Context, tx *sql.Tx, scope sourceScope, snapshot core.WatchlistSnapshot, allowed func(*core.Title) bool, feedOrder bool) (sourceDiff, error) {
	query := `SELECT user_id,item_key FROM watchlist_items WHERE source=?`
	args := []any{scope.source}
	if !scope.allViewers {
		query += ` AND user_id=?`
		args = append(args, scope.viewer)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return sourceDiff{}, err
	}
	existing := make(map[sourceMembership]bool)
	for rows.Next() {
		var member sourceMembership
		if err := rows.Scan(&member.viewer, &member.key); err != nil {
			rows.Close()
			return sourceDiff{}, err
		}
		existing[member] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return sourceDiff{}, err
	}

	diff := sourceDiff{keys: make(map[core.RatingKey]bool, len(snapshot.Titles))}
	now := s.o.Now().Unix()
	for i, title := range snapshot.Titles {
		if !allowed(&title) || diff.keys[title.Key] {
			continue
		}
		member := sourceMembership{scope.viewer, title.Key}
		if !diff.keys[title.Key] && !existing[member] {
			diff.added++
		}
		delete(existing, member)
		addedAt := now
		ordinal := i + 1
		if feedOrder {
			ordinal = len(diff.keys) + 1
			if !strings.HasPrefix(scope.source, "plex-community:") {
				addedAt -= int64(len(diff.keys))
				ordinal = 0
			}
		}
		diff.keys[title.Key] = true
		raw, err := json.Marshal(title)
		if err != nil {
			return sourceDiff{}, err
		}
		added, err := storeAddAt(ctx, tx, scope.viewer, scope.source, title.Key, string(raw), addedAt)
		if err != nil {
			return sourceDiff{}, err
		}
		if ordinal != 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE watchlist_items SET source_ordinal=? WHERE user_id=? AND item_key=? AND source=? AND COALESCE(source_ordinal,0)<>?`, ordinal, scope.viewer, title.Key, scope.source, ordinal); err != nil {
				return sourceDiff{}, err
			}
		}
		if added {
			diff.newTitles = append(diff.newTitles, title)
		}
	}

	diff.total = len(diff.keys)
	if !snapshot.Complete {
		diff.total += len(existing)
		return diff, nil
	}
	for member := range existing {
		if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_items WHERE user_id=? AND source=? AND item_key=?`, member.viewer, scope.source, member.key); err != nil {
			return sourceDiff{}, err
		}
		if scope.source == sourcePlexOwnerRSS {
			if _, err := tx.ExecContext(ctx, `DELETE FROM watchlist_trakt_writes WHERE user_id=? AND item_key=? AND source=?`, member.viewer, member.key, scope.source); err != nil {
				return sourceDiff{}, err
			}
		}
		if err := forgetItemChecks(ctx, tx, member.viewer, member.key); err != nil {
			return sourceDiff{}, err
		}
		diff.removed++
	}
	return diff, nil
}
