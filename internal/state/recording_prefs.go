package state

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// A viewer may prefer one release of a recording (the same song on an album,
// a single and a compilation) and hide the others from their own lists.
const hiddenRecordingInvalidation = "recording-hidden"

func init() {
	store.Register("state_recording_prefs", 2, "")
	store.RegisterDialect("state_recording_prefs", 2, store.Postgres, store.PostgresCacheInvalidationSQL("state_recording_hidden", "invalidate:"+hiddenRecordingInvalidation))
	store.Register("state_recording_prefs", 1, `
CREATE TABLE state_recording_pref(user_id INTEGER NOT NULL, library_id INTEGER NOT NULL, recording TEXT NOT NULL, preferred_key INTEGER NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY(user_id, library_id, recording));
CREATE TABLE state_recording_hidden(user_id INTEGER NOT NULL, item_key INTEGER NOT NULL, library_id INTEGER NOT NULL, recording TEXT NOT NULL, PRIMARY KEY(user_id, item_key));
CREATE INDEX state_recording_hidden_recording ON state_recording_hidden(user_id, library_id, recording);`)
	store.RegisterViewerTable("state", "state_recording_pref", "user_id", store.ViewerMergeMove, "library_id", "recording")
	store.RegisterViewerPurge("state", []string{"state_recording_hidden"}, func(ctx context.Context, tx *sql.Tx, id int64) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM state_recording_hidden WHERE user_id=?", id)
		return err
	})
	store.RegisterViewerMerge("state", []string{"state_recording_hidden"}, mergeRecordingHides)
}

func mergeRecordingHides(ctx context.Context, tx *sql.Tx, from, into int64) error {
	rows, err := tx.QueryContext(ctx, `INSERT INTO state_recording_hidden(user_id,item_key,library_id,recording)
		SELECT ?,item_key,library_id,recording FROM state_recording_hidden WHERE user_id=?
		ON CONFLICT(user_id,item_key) DO NOTHING RETURNING library_id,item_key`, into, from)
	if err != nil {
		return err
	}
	changed := make(map[int64][]core.RatingKey)
	for rows.Next() {
		var library int64
		var key core.RatingKey
		if err := rows.Scan(&library, &key); err != nil {
			rows.Close()
			return err
		}
		changed[library] = append(changed[library], key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM state_recording_hidden WHERE user_id=?", from); err != nil {
		return err
	}
	if len(changed) == 0 {
		return nil
	}
	d, err := store.ViewerTransactionDialect(ctx, tx)
	if err != nil {
		return err
	}
	return store.MaintainRecordingShelfLibraries(ctx, tx, d, into, changed)
}

// SetRecordingPreference records a viewer's preferred release of a recording
// and which of its other releases they hide (replacing earlier hides).
func (s *State) SetRecordingPreference(ctx context.Context, uid int64, library core.LibraryID, recording string, preferred core.RatingKey, hide []core.RatingKey) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	d := store.DialectOf(s.db)
	if err := store.LockPluginShelfViewers(ctx, tx, d, uid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO state_recording_pref(user_id, library_id, recording, preferred_key, updated_at) VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(user_id, library_id, recording) DO UPDATE SET preferred_key = excluded.preferred_key, updated_at = excluded.updated_at`,
		uid, int64(library), recording, int64(preferred), time.Now().UnixNano()); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `DELETE FROM state_recording_hidden
		WHERE user_id=? AND library_id=? AND recording=? RETURNING item_key`, uid, library, recording)
	if err != nil {
		return err
	}
	changed := make(map[core.RatingKey]struct{})
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		changed[key] = struct{}{}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	retained := make(map[core.RatingKey]struct{})
	for _, k := range hide {
		if _, seen := retained[k]; k == preferred || seen {
			continue
		}
		retained[k] = struct{}{}
		if _, wasHidden := changed[k]; wasHidden {
			delete(changed, k)
		} else {
			changed[k] = struct{}{}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_recording_hidden(user_id, item_key, library_id, recording) VALUES(?, ?, ?, ?)
			ON CONFLICT(user_id, item_key) DO UPDATE SET library_id = excluded.library_id, recording = excluded.recording`, uid, int64(k), int64(library), recording); err != nil {
			return err
		}
	}
	keys := make([]core.RatingKey, 0, len(changed))
	for key := range changed {
		keys = append(keys, key)
	}
	if err := store.MaintainRecordingShelves(ctx, tx, d, uid, int64(library), keys); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.InvalidateViewerState()
	s.hiddenInvalidator.Notify("")
	reqmemo.Forget(ctx, hiddenRecordingMemoKey(uid))
	return nil
}

// RecordingPreferences answers a viewer's preferred release of each listed
// recording in a library (absent when none).
func (s *State) RecordingPreferences(ctx context.Context, uid int64, library core.LibraryID, recordings []string) (map[string]core.RatingKey, error) {
	out := map[string]core.RatingKey{}
	if len(recordings) == 0 {
		return out, nil
	}
	args := []any{uid, int64(library)}
	ph := make([]string, len(recordings))
	for i, r := range recordings {
		ph[i] = "?"
		args = append(args, r)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT recording, preferred_key FROM state_recording_pref WHERE user_id = ? AND library_id = ? AND recording IN (`+strings.Join(ph, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rec string
		var key int64
		if err := rows.Scan(&rec, &key); err != nil {
			return nil, err
		}
		out[rec] = core.RatingKey(key)
	}
	return out, rows.Err()
}

// HiddenRecordingCopies lists the releases a viewer hid in favour of another
// release of the same recording.
func (s *State) HiddenRecordingCopies(ctx context.Context, uid int64) ([]core.RatingKey, error) {
	keys, err := reqmemo.Do(ctx, hiddenRecordingMemoKey(uid), func() ([]core.RatingKey, error) {
		return s.cachedHiddenRecordings(ctx, uid)
	})
	return slices.Clone(keys), err
}

// HasHiddenRecordingCopies reports whether a viewer has hidden any releases.
func (s *State) HasHiddenRecordingCopies(ctx context.Context, uid int64) (bool, error) {
	keys, err := s.HiddenRecordingCopies(ctx, uid)
	return len(keys) != 0, err
}

func hiddenRecordingMemoKey(uid int64) string {
	return "state:hidden-recordings:" + strconv.FormatInt(uid, 10)
}

func (s *State) hiddenRecordingCopies(ctx context.Context, uid int64) ([]core.RatingKey, error) {
	rows, err := store.QueryRead(ctx, s.db, `SELECT item_key FROM state_recording_hidden WHERE user_id = ? ORDER BY item_key`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, core.RatingKey(k))
	}
	return out, rows.Err()
}

type hiddenRecordings struct {
	keys       []core.RatingKey
	generation uint64
	expires    time.Time
}

func (s *State) cachedHiddenRecordings(ctx context.Context, uid int64) ([]core.RatingKey, error) {
	generation := s.hiddenGeneration.Load()
	now := time.Now()
	s.hiddenMu.Lock()
	row, ok := s.hiddenCache.Get(uid)
	s.hiddenMu.Unlock()
	if ok && row.generation == generation && (s.hiddenTTL == 0 || now.Before(row.expires)) {
		return row.keys, nil
	}
	// The painters of one response ask at the same time when the cache is
	// cold; they share one read. A read started before an invalidation is
	// not shared with callers that arrive after it.
	flight := strconv.FormatInt(uid, 10) + ":" + strconv.FormatUint(generation, 10)
	loaded := s.hiddenLoads.DoChan(flight, func() (any, error) {
		// Cache only committed rows from the primary. A lagging catalogue
		// reader could otherwise repopulate the cache after an invalidation.
		keys, err := s.hiddenRecordingCopies(context.WithoutCancel(ctx), uid)
		if err == nil {
			s.hiddenMu.Lock()
			if s.hiddenGeneration.Load() == generation {
				s.hiddenCache.Add(uid, hiddenRecordings{keys, generation, now.Add(s.hiddenTTL)})
			}
			s.hiddenMu.Unlock()
		}
		return keys, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-loaded:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.([]core.RatingKey), nil
	}
}
