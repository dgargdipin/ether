package mediaservers

import (
	"context"
	"database/sql"
	"maps"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type indexedShows struct {
	revision  uint64
	protocols map[core.Protocol]map[core.RatingKey]struct{}
}

// IndexedShows serves the same committed show decisions as SQL browse.
func (s *Service) IndexedShows(protocol core.Protocol) (map[core.RatingKey]struct{}, uint64) {
	if s != nil {
		if index := s.tvIndex.Load(); index != nil {
			return index.protocols[protocol], index.revision
		}
	}
	return nil, 0
}

func (s *Service) IndexRevision() uint64 {
	_, rev := s.IndexedShows("")
	return rev
}

func (s *Service) reloadIndex(ctx context.Context) error {
	var revision uint64
	if err := s.db.QueryRowContext(ctx, "SELECT revision FROM media_server_index WHERE id=1").Scan(&revision); err != nil {
		return err
	}
	if revision == s.IndexRevision() {
		return nil
	}
	// Read the snapshot and its revision in one statement so a concurrent
	// publication cannot label one set with another set's revision.
	rows, err := s.db.QueryContext(ctx, `SELECT i.revision,h.protocol,h.key FROM media_server_index i
 LEFT JOIN media_server_hidden h ON h.key>? AND h.key<? WHERE i.id=1`, core.ShowKey(0), core.SeasonKey(0, 0))
	if err != nil {
		return err
	}
	defer rows.Close()
	index := indexedShows{protocols: make(map[core.Protocol]map[core.RatingKey]struct{})}
	for rows.Next() {
		var protocol sql.NullString
		var key sql.NullInt64
		if err := rows.Scan(&index.revision, &protocol, &key); err != nil {
			return err
		}
		if key.Valid {
			p := core.Protocol(protocol.String)
			if index.protocols[p] == nil {
				index.protocols[p] = make(map[core.RatingKey]struct{})
			}
			index.protocols[p][core.RatingKey(key.Int64)] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.tvIndex.Store(&index)
	return nil
}

// RunIndex keeps a SQL lookup table for paginated libraries. Readers can probe
// one candidate at a time without binding or building a library-sized list.
func (s *Service) RunIndex(ctx context.Context, plex func() core.StepAsideHeld) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var last map[core.Protocol]map[core.RatingKey]struct{}
	tv := make(map[core.Protocol]*core.StepAsideTVIndex)
	for {
		held := make(map[core.Protocol]core.StepAsideHeld)
		if other := s.held.Load(); other != nil {
			maps.Copy(held, *other)
		}
		held["plex"] = plex()
		next, err := s.compileIndex(ctx, held, tv)
		if err == nil && last == nil {
			// A restart usually compiles what is already stored, so it
			// adopts that set instead of rewriting it.
			var stored bool
			if stored, err = s.storedIndexMatches(ctx, next); err == nil && stored {
				last = next
				s.mu.Lock()
				if err := s.reloadIndex(ctx); err != nil && ctx.Err() == nil {
					s.log.Warn("read step-aside index", "error", err)
				}
				s.mu.Unlock()
			}
		}
		if err == nil && !sameIndex(last, next) {
			err = s.updateIndex(ctx, last, next)
		}
		if err == nil {
			last = next
		} else if ctx.Err() == nil {
			s.log.Warn("update media server index", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// storedIndexMatches reports whether the persisted lookup table already
// holds exactly next.
func (s *Service) storedIndexMatches(ctx context.Context, next map[core.Protocol]map[core.RatingKey]struct{}) (bool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT protocol,key FROM media_server_hidden")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	stored := 0
	for rows.Next() {
		var protocol string
		var key int64
		if err := rows.Scan(&protocol, &key); err != nil {
			return false, err
		}
		if _, ok := next[core.Protocol(protocol)][core.RatingKey(key)]; !ok {
			return false, rows.Err()
		}
		stored++
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	want := 0
	for _, keys := range next {
		want += len(keys)
	}
	return stored == want, nil
}

func sameIndex(a, b map[core.Protocol]map[core.RatingKey]struct{}) bool {
	if a == nil || len(a) != len(b) {
		return false
	}
	for protocol, keys := range a {
		if !maps.Equal(keys, b[protocol]) {
			return false
		}
	}
	return true
}

func (s *Service) compileIndex(ctx context.Context, held map[core.Protocol]core.StepAsideHeld, tv map[core.Protocol]*core.StepAsideTVIndex) (map[core.Protocol]map[core.RatingKey]struct{}, error) {
	out := make(map[core.Protocol]map[core.RatingKey]struct{})
	for protocol := range tv {
		if _, ok := held[protocol]; !ok {
			delete(tv, protocol)
		}
	}
	for protocol, h := range held {
		idx := tv[protocol]
		if idx == nil {
			idx = &core.StepAsideTVIndex{}
			tv[protocol] = idx
		}
		shows, err := idx.Refresh(ctx, s.cat, h, time.Now().Unix())
		if err != nil {
			return nil, err
		}
		maps.Copy(shows, h.Movies)
		out[protocol] = shows
	}
	return out, nil
}

func (s *Service) updateIndex(ctx context.Context, previous, next map[core.Protocol]map[core.RatingKey]struct{}) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if previous == nil {
		// Leadership can move between nodes. Start by reconciling the
		// persisted state with the new leader's compiled snapshot.
		if _, err := tx.ExecContext(ctx, "DELETE FROM media_server_hidden"); err != nil {
			return err
		}
	}
	for protocol, keys := range previous {
		removed := indexDifference(keys, next[protocol])
		for chunk := range store.Chunks(removed, 200) {
			args := make([]any, 1, len(chunk)+1)
			args[0] = protocol
			for _, key := range chunk {
				args = append(args, key)
			}
			bindings := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			if _, err := tx.ExecContext(ctx, "DELETE FROM media_server_hidden WHERE protocol=? AND key IN ("+bindings+")", args...); err != nil {
				return err
			}
		}
	}
	for protocol, keys := range next {
		added := indexDifference(keys, previous[protocol])
		for chunk := range store.Chunks(added, 200) {
			args := make([]any, 0, 2*len(chunk))
			for _, key := range chunk {
				args = append(args, protocol, key)
			}
			values := strings.TrimSuffix(strings.Repeat("(?,?),", len(chunk)), ",")
			if _, err := tx.ExecContext(ctx, "INSERT INTO media_server_hidden(protocol,key) VALUES "+values, args...); err != nil {
				return err
			}
		}
	}
	var revision uint64
	if err := tx.QueryRowContext(ctx, "UPDATE media_server_index SET revision=revision+1 WHERE id=1 RETURNING revision").Scan(&revision); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	if err := s.reloadIndex(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("read step-aside index", "error", err)
	}
	s.mu.Unlock()
	return nil
}

func indexDifference(a, b map[core.RatingKey]struct{}) []core.RatingKey {
	var keys []core.RatingKey
	for key := range a {
		if _, ok := b[key]; !ok {
			keys = append(keys, key)
		}
	}
	return keys
}
