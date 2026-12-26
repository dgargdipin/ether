package libraries

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

// convertPredicates upgrades each old predicate exactly once, atomically. The
// old column is cleared and never consulted by any serving path.
func (s *Service) convertPredicates(ctx context.Context) error {
	// The upgrade is recorded once; a finished one opens no transaction.
	var finished string
	if err := s.db.QueryRowContext(ctx, `SELECT v FROM libraries_state WHERE k='visible-rules-upgrade'`).Scan(&finished); err == nil && finished == "1" {
		return nil
	} else if err != nil && err != sql.ErrNoRows {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var done string
	if err := tx.QueryRowContext(ctx, `SELECT v FROM libraries_state WHERE k='visible-rules-upgrade'`).Scan(&done); err == nil && done == "1" {
		return tx.Commit()
	} else if err != nil && err != sql.ErrNoRows {
		return err
	}
	// Concurrent cluster starts serialize on this claim before touching schema.
	if _, err := tx.ExecContext(ctx, `INSERT INTO libraries_state(k,v) VALUES('visible-rules-upgrade','pending') ON CONFLICT(k) DO NOTHING`); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT v FROM libraries_state WHERE k='visible-rules-upgrade'`).Scan(&done); err != nil {
		return err
	}
	if done == "1" {
		return tx.Commit()
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, filter, rules, visibility_default, sources FROM libraries WHERE source='filter'`)
	if err != nil {
		return err
	}
	type upgrade struct {
		id                                  int64
		predicate, rules, fallback, sources string
	}
	var pending []upgrade
	for rows.Next() {
		var u upgrade
		if err := rows.Scan(&u.id, &u.predicate, &u.rules, &u.fallback, &u.sources); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, u)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, u := range pending {
		var f core.Filter
		var damaged []core.LibraryExclusion
		broken := func(raw string) core.LibraryExclusion {
			value, _ := json.Marshal(raw)
			return core.LibraryExclusion{MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "invalid", Op: "is", Value: value}}}
		}
		if err := json.Unmarshal([]byte(u.predicate), &f); err != nil {
			s.log.Warn("broken saved library predicate", "library_id", u.id, "err", err)
			f = core.Filter{}
			damaged = append(damaged, broken(u.predicate))
		}
		f.Type = core.MediaType(core.NormalizeRuleMediaType(string(f.Type)))
		if f.Type == "" {
			f.Type = core.TypeMovie
		}
		var rules []core.LibraryExclusion
		if err := json.Unmarshal([]byte(u.rules), &rules); err != nil {
			s.log.Warn("broken saved library rules", "library_id", u.id, "err", err)
			rules = []core.LibraryExclusion{broken(u.rules)}
		}
		rules = append(rules, damaged...)
		conditions := core.LibraryPredicateConditions(f)
		fallback := u.fallback
		if fallback != "hide" {
			fallback = "show"
		}
		if len(conditions) > 0 {
			if len(rules) > 0 {
				// A leading outside-predicate hide preserves the intersection with every
				// pre-existing rule, including ordered Show rules and either fallback.
				raw, _ := json.Marshal(conditions)
				rules = append([]core.LibraryExclusion{{Action: "hide", MediaType: string(f.Type), Match: "all", Rules: []core.CollectionRule{{Field: "group", Op: "isNot", Value: raw}}}}, rules...)
			}
			if u.fallback != "hide" {
				rules = append(rules, core.LibraryExclusion{Action: "show", MediaType: string(f.Type), Match: "all", Rules: conditions})
			}
			fallback = "hide"
		}
		rules = core.NormalizeLibraryRules(rules)
		if _, err := libraryfilter.CompilePolicy(rules, fallback); err != nil {
			s.log.Warn("broken saved library rules; retaining for owner repair", "library_id", u.id, "err", err)
		}
		data, err := json.Marshal(rules)
		if err != nil {
			return err
		}
		source := "tmdb-movies"
		if f.Type == core.TypeShow {
			source = "tmdb-tv"
		}
		var existingSources []string
		if err := json.Unmarshal([]byte(u.sources), &existingSources); err != nil {
			return fmt.Errorf("library %d sources: %w", u.id, err)
		}
		sources := u.sources
		if len(existingSources) == 0 {
			data, _ := json.Marshal([]string{source})
			sources = string(data)
		}
		if _, err = tx.ExecContext(ctx, `UPDATE libraries SET source='catalogue', media_type=?, sources=?, rules=?, visibility_default=?, filter='' WHERE id=?`, string(f.Type), sources, string(data), fallback, u.id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE libraries SET sources='["collection:' || CAST(collection_id AS TEXT) || '"]' WHERE source='collection'`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE libraries DROP COLUMN filter`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE libraries_state SET v='1' WHERE k='visible-rules-upgrade'`); err != nil {
		return err
	}
	return tx.Commit()
}
