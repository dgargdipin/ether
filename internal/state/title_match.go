package state

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("state_title_match", "state")
	store.Register("state_title_match", 1, `
CREATE INDEX IF NOT EXISTS state_history_title_match ON state_history(rating_key);
CREATE INDEX IF NOT EXISTS state_playlist_items_title_match ON state_playlist_items(rating_key);
`)
}

// RekeyTitle moves title-bound state in the caller's transaction.
func RekeyTitle(ctx context.Context, tx *sql.Tx, ranges []core.TitleKeyRange) error {
	return rekeyTitle(ctx, tx, ranges, 0)
}

func rekeyTitle(ctx context.Context, tx *sql.Tx, ranges []core.TitleKeyRange, sourceKind core.KeyKind) error {
	if err := advanceRekeyedPlaylistRevisions(ctx, tx, ranges); err != nil {
		return fmt.Errorf("title match: playlist revisions: %w", err)
	}
	historyKeys := make(map[[2]int64]bool)
	for _, r := range ranges {
		if r.Delta == 0 {
			continue
		}
		if err := rekeyWatch(ctx, tx, r); err != nil {
			return err
		}
		if err := rekeyHistory(ctx, tx, r, historyKeys, sourceKind); err != nil {
			return fmt.Errorf("title match: history: %w", err)
		}
		if err := rekeyPlaybackDetails(ctx, tx, r); err != nil {
			return fmt.Errorf("title match: playback details: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE state_playlist_items SET rating_key=rating_key+? WHERE rating_key BETWEEN ? AND ?`, r.Delta, r.First, r.Last); err != nil {
			return fmt.Errorf("title match: state_playlist_items: %w", err)
		}
	}
	for keys := range historyKeys {
		if err := rebuildHistoryRanks(ctx, tx, keys); err != nil {
			return fmt.Errorf("title match: history ranks: %w", err)
		}
	}
	return nil
}

// Lock affected headers before changing entries, in the same order as
// playlist edits. A playlist with entries in multiple ranges advances once.
func advanceRekeyedPlaylistRevisions(ctx context.Context, tx *sql.Tx, ranges []core.TitleKeyRange) error {
	const batchSize = 400
	affected := make(map[int64]struct{})
	for chunk := range store.Chunks(ranges, batchSize) {
		var matches []string
		var args []any
		for _, r := range chunk {
			if r.Delta != 0 {
				matches = append(matches, "SELECT playlist_id FROM state_playlist_items WHERE rating_key BETWEEN ? AND ?")
				args = append(args, r.First, r.Last)
			}
		}
		if len(matches) == 0 {
			continue
		}
		rows, err := tx.QueryContext(ctx, strings.Join(matches, " UNION "), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			affected[id] = struct{}{}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	now := time.Now().UnixNano()
	for chunk := range store.Chunks(slices.Sorted(maps.Keys(affected)), batchSize) {
		args := []any{now, now}
		for _, id := range chunk {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE state_playlists
   SET updated_at=CASE WHEN updated_at>=? THEN updated_at+1 ELSE ? END
   WHERE id IN (`+store.Placeholders(len(chunk))+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

func rekeyHistory(ctx context.Context, tx *sql.Tx, r core.TitleKeyRange, affected map[[2]int64]bool, sourceKind core.KeyKind) error {
	if sourceKind == 0 {
		sourceKind = core.RatingKey(r.First).Kind()
	}
	destinationKind := core.RatingKey(r.First + r.Delta).Kind()
	isEpisode := sourceKind == core.KindEpisode
	for _, table := range []string{"state_history_events", "state_lifetime_events"} {
		if isEpisode {
			query := `SELECT DISTINCT parent.rating_key FROM ` + table + ` episode
				JOIN ` + table + ` parent ON parent.history_id=episode.history_id
				AND parent.rating_key<>episode.rating_key WHERE episode.rating_key BETWEEN ? AND ?`
			if err := collectHistoryKeys(ctx, tx, affected, query, r.First, r.Last); err != nil {
				return err
			}
		}
	}

	// An imported destination history row wins. Delete its duplicate's
	// lifetime projections too so it cannot count twice after the rematch.
	const duplicate = `SELECT old.id FROM state_history old WHERE old.rating_key BETWEEN ? AND ?
		AND old.imported=1 AND EXISTS (SELECT 1 FROM state_history dest
		WHERE dest.rating_key=old.rating_key+? AND dest.user_id=old.user_id AND dest.viewed_at=old.viewed_at AND dest.imported=1)`
	for _, query := range []string{
		`DELETE FROM state_lifetime_events WHERE history_id IN (` + duplicate + `)`,
		`DELETE FROM state_history WHERE id IN (` + duplicate + `)`,
	} {
		if _, err := tx.ExecContext(ctx, query, r.First, r.Last, r.Delta); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE state_history SET rating_key=rating_key+? WHERE rating_key BETWEEN ? AND ?`, r.Delta, r.First, r.Last); err != nil {
		return err
	}

	// Reproject parents from the moved leaf, including lifetime-only plays.
	for _, table := range []string{"state_history_events", "state_lifetime_events"} {
		if isEpisode {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE history_id IN (SELECT history_id FROM `+table+
				` WHERE rating_key BETWEEN ? AND ?) AND rating_key NOT BETWEEN ? AND ?`,
				r.First, r.Last, r.First, r.Last); err != nil {
				return err
			}
		}
		query := `UPDATE ` + table + ` AS leaf SET rating_key=leaf.rating_key+? WHERE leaf.rating_key BETWEEN ? AND ?`
		if sourceKind == core.KindShow || sourceKind == core.KindSeason {
			query += ` AND NOT EXISTS (SELECT 1 FROM ` + table + ` ep WHERE ep.history_id=leaf.history_id AND ` +
				store.RatingKeyKindSQL("ep.rating_key") + `=4)`
		}
		if _, err := tx.ExecContext(ctx, query, r.Delta, r.First, r.Last); err != nil {
			return err
		}
		if destinationKind == core.KindEpisode {
			projected := historyEventProjection(`SELECT history_id,rating_key,user_id,viewed_at
				FROM ` + table + ` WHERE rating_key BETWEEN ? AND ?`)
			// Use only the rows in the destination range after the move.
			args := []any{r.First + r.Delta, r.Last + r.Delta}
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+" "+projected+
				` ON CONFLICT(history_id,rating_key) DO NOTHING`, args...); err != nil {
				return err
			}
			if err := collectHistoryKeys(ctx, tx, affected, `SELECT DISTINCT rating_key FROM (`+projected+`) moved`, args...); err != nil {
				return err
			}
		}
	}
	affected[[2]int64{r.First, r.Last}] = true
	affected[[2]int64{r.First + r.Delta, r.Last + r.Delta}] = true
	return nil
}

func collectHistoryKeys(ctx context.Context, tx *sql.Tx, affected map[[2]int64]bool, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return err
		}
		affected[[2]int64{key, key}] = true
	}
	return rows.Err()
}

func rebuildHistoryRanks(ctx context.Context, tx *sql.Tx, keys [2]int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM state_history_rank WHERE rating_key BETWEEN ? AND ?`, keys[0], keys[1]); err != nil {
		return err
	}
	const where = " WHERE rating_key BETWEEN ? AND ?"
	_, err := tx.ExecContext(ctx, historyRankInsert(where), keys[0], keys[1], keys[0], keys[1])
	return err
}

func rekeyPlaybackDetails(ctx context.Context, tx *sql.Tx, r core.TitleKeyRange) error {
	// Keep the latest dismissal and the newest accepted playback sample.
	if _, err := tx.ExecContext(ctx, `INSERT INTO state_continue_hidden(user_id,item_key,hidden_at)
		SELECT user_id,item_key+?,hidden_at FROM state_continue_hidden WHERE item_key BETWEEN ? AND ?
		ON CONFLICT(user_id,item_key) DO UPDATE SET hidden_at=excluded.hidden_at
		WHERE excluded.hidden_at>state_continue_hidden.hidden_at`, r.Delta, r.First, r.Last); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM state_continue_hidden WHERE item_key BETWEEN ? AND ?`, r.First, r.Last); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO state_last_source(user_id,rating_key,session_order,sequence,revision,release_digest,video_codec,height,hdr)
		SELECT user_id,rating_key+?,session_order,sequence,revision,release_digest,video_codec,height,hdr
		FROM state_last_source WHERE rating_key BETWEEN ? AND ?
		ON CONFLICT(user_id,rating_key) DO UPDATE SET session_order=excluded.session_order,sequence=excluded.sequence,revision=excluded.revision,
		release_digest=excluded.release_digest,video_codec=excluded.video_codec,height=excluded.height,hdr=excluded.hdr
		WHERE state_last_source.session_order<excluded.session_order OR
			(state_last_source.session_order=excluded.session_order AND state_last_source.sequence<excluded.sequence)`, r.Delta, r.First, r.Last); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM state_last_source WHERE rating_key BETWEEN ? AND ?`, r.First, r.Last)
	return err
}

func rekeyWatch(ctx context.Context, tx *sql.Tx, r core.TitleKeyRange) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_offset_ns,duration_ns,view_count,counted,last_viewed_at,user_rating,updated_at,version,watch_at,rating_at)
		SELECT user_id,rating_key+?,view_offset_ns,duration_ns,view_count,counted,last_viewed_at,user_rating,?,version+1,watch_at,rating_at
		FROM state_watch WHERE rating_key BETWEEN ? AND ?
		ON CONFLICT(user_id,rating_key) DO UPDATE SET
		view_offset_ns=CASE WHEN excluded.watch_at>state_watch.watch_at OR excluded.last_viewed_at>state_watch.last_viewed_at THEN excluded.view_offset_ns ELSE state_watch.view_offset_ns END,
		duration_ns=CASE WHEN excluded.watch_at>state_watch.watch_at OR excluded.last_viewed_at>state_watch.last_viewed_at THEN excluded.duration_ns ELSE state_watch.duration_ns END,
		counted=CASE WHEN excluded.watch_at>state_watch.watch_at OR excluded.last_viewed_at>state_watch.last_viewed_at THEN excluded.counted ELSE state_watch.counted END,
		view_count=CASE WHEN excluded.view_count>state_watch.view_count THEN excluded.view_count ELSE state_watch.view_count END,
		last_viewed_at=CASE WHEN excluded.last_viewed_at>state_watch.last_viewed_at THEN excluded.last_viewed_at ELSE state_watch.last_viewed_at END,
		user_rating=CASE WHEN excluded.rating_at>state_watch.rating_at OR state_watch.rating_at=0 AND state_watch.user_rating=0 THEN excluded.user_rating ELSE state_watch.user_rating END,
		rating_at=CASE WHEN excluded.rating_at>state_watch.rating_at THEN excluded.rating_at ELSE state_watch.rating_at END,
		watch_at=CASE WHEN excluded.watch_at>state_watch.watch_at THEN excluded.watch_at ELSE state_watch.watch_at END,
		updated_at=excluded.updated_at,version=state_watch.version+1`, r.Delta, time.Now().UnixNano(), r.First, r.Last)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM state_watch WHERE rating_key BETWEEN ? AND ?`, r.First, r.Last)
	return err
}
