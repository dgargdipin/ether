package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func NewPreferences(db *sql.DB, surface frontend.Protocol) *Preferences {
	return &Preferences{db: db, surface: surface}
}

func init() {
	store.RegisterAfter("frontend_preferences", "auth")
	store.Register("frontend_preferences", 1, `CREATE TABLE frontend_preferences (viewer_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, surface TEXT NOT NULL, client TEXT NOT NULL, pref_key TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(viewer_id,surface,client,pref_key));`)
	store.Register("frontend_preferences", 2, `ALTER TABLE frontend_preferences ADD COLUMN revision INTEGER NOT NULL DEFAULT 0; ALTER TABLE frontend_preferences ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;`)
}

const maxPreferenceBytes = 64 * 1024
const maxPreferencesPerViewer = 256

type Preferences struct {
	db      *sql.DB
	surface frontend.Protocol
}

func preferenceKeyOK(s string) bool {
	return s != "" && len(s) <= 128 && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\r\n")
}
func (s Preferences) valid(viewer *core.Viewer, client, key string) error {
	if s.db == nil || s.surface == "" || viewer == nil || viewer.ID <= 0 {
		return core.ErrUnauthorized
	}
	if !preferenceKeyOK(client) || !preferenceKeyOK(key) {
		return frontend.ErrInvalidPreferences
	}
	return nil
}
func (s Preferences) Get(ctx context.Context, viewer *core.Viewer, client, key string) (json.RawMessage, error) {
	if err := s.valid(viewer, client, key); err != nil {
		return nil, err
	}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT p.value FROM frontend_preferences p JOIN auth_users u ON u.id=p.viewer_id WHERE p.viewer_id=? AND p.surface=? AND p.client=? AND p.pref_key=? AND u.active=1`, viewer.ID, string(s.surface), client, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, frontend.ErrPreferencesNotFound
	}
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// GetMany reads a single preference for the active viewers on an admin page.
func (s Preferences) GetMany(ctx context.Context, viewerIDs []int64, client, key string) (map[int64]json.RawMessage, error) {
	out := make(map[int64]json.RawMessage, len(viewerIDs))
	if len(viewerIDs) == 0 {
		return out, nil
	}
	if err := s.valid(&core.Viewer{ID: viewerIDs[0]}, client, key); err != nil {
		return nil, err
	}
	ids, err := json.Marshal(viewerIDs)
	if err != nil {
		return nil, err
	}
	wanted := `SELECT value FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		wanted = `SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))`
	}
	// The requested ids drive the join, so the read follows the page and
	// never scans every viewer.
	rows, err := s.db.QueryContext(ctx, `WITH wanted(id) AS (`+wanted+`)
SELECT p.viewer_id,p.value
FROM wanted w CROSS JOIN auth_users u CROSS JOIN frontend_preferences p
WHERE u.id=w.id AND p.viewer_id=u.id AND p.surface=? AND p.client=? AND p.pref_key=? AND u.active=1`,
		string(ids), string(s.surface), client, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		out[id] = json.RawMessage(raw)
	}
	return out, rows.Err()
}

func (s Preferences) Put(ctx context.Context, viewer *core.Viewer, client, key string, raw json.RawMessage) error {
	_, _, err := s.PutVersioned(ctx, viewer, client, key, raw)
	return err
}
func (s Preferences) Delete(ctx context.Context, viewer *core.Viewer, client, key string) error {
	if err := s.valid(viewer, client, key); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM frontend_preferences WHERE viewer_id=? AND surface=? AND client=? AND pref_key=? AND EXISTS (SELECT 1 FROM auth_users WHERE id=? AND active=1)`, viewer.ID, string(s.surface), client, key, viewer.ID)
	return err
}

func (s Preferences) GetVersioned(ctx context.Context, viewer *core.Viewer, client, key string) (json.RawMessage, int64, time.Time, error) {
	return s.getVersioned(ctx, s.db, viewer, client, key)
}

func (s Preferences) getVersioned(ctx context.Context, db store.Querier, viewer *core.Viewer, client, key string) (json.RawMessage, int64, time.Time, error) {
	if err := s.valid(viewer, client, key); err != nil {
		return nil, 0, time.Time{}, err
	}
	var raw string
	var rev, updated int64
	err := db.QueryRowContext(ctx, `SELECT p.value,p.revision,p.updated_at FROM frontend_preferences p JOIN auth_users u ON u.id=p.viewer_id WHERE p.viewer_id=? AND p.surface=? AND p.client=? AND p.pref_key=? AND u.active=1`, viewer.ID, string(s.surface), client, key).Scan(&raw, &rev, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, time.Time{}, frontend.ErrPreferencesNotFound
	}
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	return json.RawMessage(raw), rev, time.UnixMilli(updated).UTC(), nil
}

type preferenceTx struct {
	Preferences
	tx       *sql.Tx
	viewerID int64
}

func (s Preferences) TransactPreferences(ctx context.Context, viewer *core.Viewer, write func(*sql.Tx, frontend.PreferenceRecords) error) error {
	return s.transactPreferences(ctx, viewer, func(records preferenceTx) error {
		return write(records.tx, records)
	})
}

func (s Preferences) transactPreferences(ctx context.Context, viewer *core.Viewer, write func(preferenceTx) error) error {
	if s.db == nil || s.surface == "" || viewer == nil || viewer.ID <= 0 {
		return core.ErrUnauthorized
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The viewer lock serializes reads and quota checks across writers on
	// SQLite and PostgreSQL.
	lock, err := tx.ExecContext(ctx, `UPDATE auth_users SET id=id WHERE id=? AND active=1`, viewer.ID)
	if err != nil {
		return err
	}
	n, err := lock.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return core.ErrUnauthorized
	}
	if err := write(preferenceTx{Preferences: s, tx: tx, viewerID: viewer.ID}); err != nil {
		return err
	}
	return tx.Commit()
}

func (s preferenceTx) valid(viewer *core.Viewer, client, key string) error {
	if viewer == nil || viewer.ID != s.viewerID {
		return core.ErrUnauthorized
	}
	return s.Preferences.valid(viewer, client, key)
}

func (s preferenceTx) GetVersioned(ctx context.Context, viewer *core.Viewer, client, key string) (json.RawMessage, int64, time.Time, error) {
	if err := s.valid(viewer, client, key); err != nil {
		return nil, 0, time.Time{}, err
	}
	return s.getVersioned(ctx, s.tx, viewer, client, key)
}

func (s preferenceTx) Delete(ctx context.Context, viewer *core.Viewer, client, key string) error {
	if err := s.valid(viewer, client, key); err != nil {
		return err
	}
	_, err := s.tx.ExecContext(ctx, `DELETE FROM frontend_preferences WHERE viewer_id=? AND surface=? AND client=? AND pref_key=?`, viewer.ID, string(s.surface), client, key)
	return err
}

func (s Preferences) PutVersioned(ctx context.Context, viewer *core.Viewer, client, key string, raw json.RawMessage) (int64, time.Time, error) {
	return s.write(ctx, viewer, client, key, raw, nil, nil)
}

func (s Preferences) Update(ctx context.Context, viewer *core.Viewer, client, key string, update frontend.PreferenceUpdate) error {
	return s.UpdateInTransaction(ctx, viewer, client, key, update, nil)
}

// UpdateInTransaction applies the preference update and an optional companion
// write under the same viewer lock and commit boundary.
func (s Preferences) UpdateInTransaction(ctx context.Context, viewer *core.Viewer, client, key string, update frontend.PreferenceUpdate, companion func(*sql.Tx) error) error {
	_, _, err := s.write(ctx, viewer, client, key, nil, update, companion)
	return err
}

func (s Preferences) write(ctx context.Context, viewer *core.Viewer, client, key string, raw json.RawMessage, update frontend.PreferenceUpdate, companion func(*sql.Tx) error) (int64, time.Time, error) {
	if err := s.valid(viewer, client, key); err != nil {
		return 0, time.Time{}, err
	}
	if update == nil {
		if err := validatePreferenceValue(raw); err != nil {
			return 0, time.Time{}, err
		}
	}
	var rev int64
	var updated time.Time
	err := s.transactPreferences(ctx, viewer, func(records preferenceTx) error {
		var err error
		rev, updated, err = records.write(ctx, viewer, client, key, raw, update)
		if err != nil {
			return err
		}
		if companion != nil {
			return companion(records.tx)
		}
		return nil
	})
	if err != nil {
		return 0, time.Time{}, err
	}
	return rev, updated, nil
}

func (s preferenceTx) PutVersioned(ctx context.Context, viewer *core.Viewer, client, key string, raw json.RawMessage) (int64, time.Time, error) {
	return s.write(ctx, viewer, client, key, raw, nil)
}

func (s preferenceTx) write(ctx context.Context, viewer *core.Viewer, client, key string, raw json.RawMessage, update frontend.PreferenceUpdate) (int64, time.Time, error) {
	if err := s.valid(viewer, client, key); err != nil {
		return 0, time.Time{}, err
	}
	if update == nil {
		if err := validatePreferenceValue(raw); err != nil {
			return 0, time.Time{}, err
		}
	}
	var previous string
	err := s.tx.QueryRowContext(ctx, `SELECT value FROM frontend_preferences WHERE viewer_id=? AND surface=? AND client=? AND pref_key=?`, viewer.ID, string(s.surface), client, key).Scan(&previous)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return 0, time.Time{}, err
	}
	if update != nil {
		var current json.RawMessage
		if !missing {
			current = json.RawMessage(previous)
		}
		raw, err = update(current)
		if err != nil {
			return 0, time.Time{}, err
		}
		if err = validatePreferenceValue(raw); err != nil {
			return 0, time.Time{}, err
		}
	}
	if missing {
		var count int
		if err = s.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM frontend_preferences WHERE viewer_id=?`, viewer.ID).Scan(&count); err != nil {
			return 0, time.Time{}, err
		}
		if count >= maxPreferencesPerViewer {
			return 0, time.Time{}, frontend.ErrPreferencesLimit
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	var rev int64
	err = s.tx.QueryRowContext(ctx, `INSERT INTO frontend_preferences(viewer_id,surface,client,pref_key,value,revision,updated_at) VALUES(?,?,?,?,?,1,?) ON CONFLICT(viewer_id,surface,client,pref_key) DO UPDATE SET value=excluded.value,revision=frontend_preferences.revision+1,updated_at=excluded.updated_at RETURNING revision`, viewer.ID, string(s.surface), client, key, string(raw), now.UnixMilli()).Scan(&rev)
	if err != nil {
		return 0, time.Time{}, err
	}
	return rev, now, nil
}

func validatePreferenceValue(raw json.RawMessage) error {
	if len(raw) > maxPreferenceBytes {
		return frontend.ErrPreferencesLimit
	}
	if !json.Valid(raw) {
		return frontend.ErrInvalidPreferences
	}
	return nil
}

var _ frontend.Preferences = Preferences{}
var _ frontend.UpdatingPreferences = Preferences{}
var _ frontend.PreferenceTransactions = Preferences{}
