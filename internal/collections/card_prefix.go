package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/text/cases"
)

const cardNameColumn = `ALTER TABLE collections_specs ADD COLUMN card_name_folded TEXT NOT NULL DEFAULT '';
DROP INDEX collections_card_name;`

func init() {
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		ddl := cardNameColumn +
			`CREATE INDEX collections_card_name ON collections_specs (` + cardNameOrder(dialect) + `,id)
			WHERE browse_mode<>0 AND owner_user_id=0;`
		store.RegisterDialect("collections", 33, dialect, ddl)
		apply := func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return err
			}
			return backfillFoldedCardNames(ctx, tx)
		}
		if dialect == store.Postgres {
			store.RegisterPostgresApply("collections", 33, apply)
		} else {
			store.RegisterSQLiteApply("collections", 33, apply)
		}
	}
}

var foldCardName = cases.Fold()

func foldedCardName(raw string) string {
	var doc struct {
		Name string `json:"name"`
	}
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return ""
	}
	return foldCardName.String(doc.Name)
}

func backfillFoldedCardNames(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,spec_json FROM collections_specs`)
	if err != nil {
		return err
	}
	type entry struct {
		id   int64
		name string
	}
	var names []entry
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		if folded := foldedCardName(raw); folded != "" {
			names = append(names, entry{id, folded})
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		if _, err := tx.ExecContext(ctx, `UPDATE collections_specs SET card_name_folded=? WHERE id=?`, name.name, name.id); err != nil {
			return err
		}
	}
	return nil
}

func cardNameOrder(dialect store.Dialect) string {
	if dialect == store.Postgres {
		return `card_name_folded COLLATE "C"`
	}
	return `card_name_folded COLLATE BINARY`
}

type cardNameCursor struct {
	name string
	id   int64
}

func (s *Service) collectionCardPrefixBatch(ctx context.Context, prefix string, limit int, after *cardNameCursor) ([]core.RatingKey, *cardNameCursor, error) {
	name := cardNameOrder(store.DialectOf(s.db))
	seek := name + ">=?"
	args := []any{prefix}
	if upper := nextCollectionPrefix(prefix); upper != "" {
		seek += " AND " + name + "<?"
		args = append(args, upper)
	}
	if after != nil {
		seek += " AND (" + name + ",id)>(?,?)"
		args = append(args, after.name, after.id)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT card_name_folded,id FROM collections_specs
		WHERE browse_mode<>0 AND owner_user_id=0 AND `+seek+` ORDER BY `+name+`,id LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	var cursor cardNameCursor
	for rows.Next() {
		if err := rows.Scan(&cursor.name, &cursor.id); err != nil {
			return nil, nil, err
		}
		keys = append(keys, core.SmartKey(cursor.id))
	}
	return keys, &cursor, rows.Err()
}

// FindCollectionCardKeys returns the first batch of matching collection IDs.
func (s *Service) FindCollectionCardKeys(ctx context.Context, prefix string, limit int) ([]core.RatingKey, error) {
	if prefix == "" || limit <= 0 {
		return nil, nil
	}
	keys, _, err := s.collectionCardPrefixBatch(ctx, foldCardName.String(prefix), min(limit, core.MaxCollectionCards), nil)
	return keys, err
}

// FindCollectionCards returns ordered, viewer-visible Home cards. The cap
// applies to usable cards, so empty or invisible matches cannot take slots.
func (s *Service) FindCollectionCards(ctx context.Context, viewer *core.User, prefix string, limit int) ([]core.Collection, error) {
	if prefix == "" || limit <= 0 || viewer == nil || s.cardFilter == nil {
		return nil, nil
	}
	if _, ok := s.cat.(cardSampleSource); !ok {
		return nil, nil
	}
	prefix = foldCardName.String(prefix)
	limit = min(limit, core.MaxCollectionCards)
	var cards []core.Collection
	var after *cardNameCursor
	for len(cards) < limit {
		keys, next, err := s.collectionCardPrefixBatch(ctx, prefix, core.MaxCollectionCards, after)
		if err != nil {
			return nil, err
		}
		headers, err := s.CollectionCardHeaders(ctx, viewer, keys)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			if card := headers[key]; card != nil {
				cards = append(cards, *card)
				if len(cards) == limit {
					return cards, nil
				}
			}
		}
		if len(keys) < core.MaxCollectionCards {
			break
		}
		after = next
	}
	return cards, nil
}

// nextCollectionPrefix gives the exclusive upper bound of a prefix in byte order.
func nextCollectionPrefix(prefix string) string {
	for prefix != "" {
		last, size := utf8.DecodeLastRuneInString(prefix)
		prefix = prefix[:len(prefix)-size]
		if last < utf8.MaxRune {
			last++
			if last == 0xD800 {
				last = 0xE000
			}
			return prefix + string(last)
		}
	}
	return ""
}
