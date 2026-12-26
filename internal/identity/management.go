package identity

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type LinkedIdentity struct {
	ID       int64  `json:"id"`
	Provider string `json:"provider"`
	Display  string `json:"display"`
}

func (l *Local) Links(ctx context.Context, viewerID int64) ([]LinkedIdentity, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT id,provider,display FROM identity_links WHERE viewer_id=? ORDER BY id`, viewerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []LinkedIdentity{}
	for rows.Next() {
		var v LinkedIdentity
		if err = rows.Scan(&v.ID, &v.Provider, &v.Display); err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}

// HasLocalLink reports whether a viewer has a local sign-in.
func (l *Local) HasLocalLink(ctx context.Context, viewerID int64) (bool, error) {
	var exists bool
	err := l.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_links WHERE viewer_id=? AND provider='local')`, viewerID).Scan(&exists)
	return exists, err
}

// UpsertPassword updates the named local link, or creates a first local link
// for the viewer. Lock the viewer while checking for an existing link so
// concurrent resets cannot create extra sign-in names on different nodes.
func (l *Local) UpsertPassword(ctx context.Context, viewerID int64, username, password string) error {
	return l.upsertPassword(ctx, viewerID, username, password, false, nil)
}

// ChangePassword sets a viewer's password after proving the current password
// when one is configured.
func (l *Local) ChangePassword(ctx context.Context, viewerID int64, username, current, password string) error {
	return l.upsertPassword(ctx, viewerID, username, password, false, &current)
}

func (l *Local) upsertPassword(ctx context.Context, viewerID int64, username, password string, ownerOnly bool, current *string) error {
	if viewerID <= 0 || !validUsername(username) {
		return errors.New("identity: invalid local identity")
	}
	var hash, oldHash string
	var err error
	if current == nil {
		hash, err = hashPassword(password)
	} else {
		oldHash, err = currentPasswordHash(ctx, l.db, viewerID, username)
		if err != nil {
			return err
		}
		hash, err = passwordHashForChange(ctx, oldHash, *current, password)
	}
	if err != nil {
		return err
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Take the viewer row's write lock before reading its local links. On
	// PostgreSQL the next statement then sees the previous reset's commit.
	locked, err := tx.ExecContext(ctx, `UPDATE auth_users SET updated_at=updated_at WHERE id=? AND origin NOT IN ('dlna_guest','sign_in')
		AND (?=0 OR (is_owner=1 AND active=1)) AND (?=0 OR active=1)`,
		viewerID, store.BoolInt(ownerOnly), store.BoolInt(current != nil))
	if err != nil {
		return err
	}
	if n, err := locked.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return core.ErrUnauthorized
	}
	if current != nil {
		latest, err := currentPasswordHash(ctx, tx, viewerID, username)
		if err != nil {
			return err
		}
		if latest != oldHash {
			return ErrCurrentPassword
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO identity_links
		(viewer_id, provider, subject, display, verified_at, password_hash)
		SELECT id, 'local', ?, ?, ?, ? FROM auth_users
		WHERE id=? AND origin NOT IN ('dlna_guest','sign_in')
			AND (NOT EXISTS(SELECT 1 FROM identity_links WHERE viewer_id=auth_users.id AND provider='local')
				OR EXISTS(SELECT 1 FROM identity_links WHERE viewer_id=auth_users.id AND provider='local' AND subject=?))
		ON CONFLICT(provider, subject) DO UPDATE SET password_hash=excluded.password_hash
		WHERE identity_links.viewer_id=excluded.viewer_id`,
		username, username, time.Now().Unix(), hash, viewerID, username)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return core.ErrUnauthorized
	}
	return tx.Commit()
}

func currentPasswordHash(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, viewerID int64, username string) (string, error) {
	var hash string
	err := q.QueryRowContext(ctx, `SELECT password_hash FROM identity_links
		WHERE viewer_id=? AND provider='local' AND password_hash<>''
		ORDER BY CASE WHEN subject=? THEN 0 ELSE 1 END,id LIMIT 1`, viewerID, username).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return hash, err
}

// ClearPassword removes a viewer's local password hash without removing the
// viewer row or its local link (used by Jellyfin/Emby ResetPassword).
func (l *Local) ClearPassword(ctx context.Context, viewerID int64) error {
	if viewerID <= 0 {
		return core.ErrNotFound
	}
	_, err := l.db.ExecContext(ctx, `UPDATE identity_links SET password_hash='' WHERE viewer_id=? AND provider='local' AND EXISTS(SELECT 1 FROM auth_users WHERE id=? AND origin<>'dlna_guest')`, viewerID, viewerID)
	return err
}

// LocalUsername returns the viewer's existing local link subject, or "" if none.
func (l *Local) LocalUsername(ctx context.Context, viewerID int64) (string, error) {
	var subject string
	err := l.db.QueryRowContext(ctx, `SELECT subject FROM identity_links WHERE viewer_id=? AND provider='local' ORDER BY id LIMIT 1`, viewerID).Scan(&subject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return subject, nil
}

// ManagedViewerHasPassword reports whether a managed viewer has a stored
// local password, including while the account is disabled.
func (l *Local) ManagedViewerHasPassword(ctx context.Context, viewerID int64) (bool, error) {
	var found bool
	err := l.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_links WHERE viewer_id=? AND provider='local' AND password_hash<>'')`, viewerID).Scan(&found)
	return found, err
}

// LocalPasswordViewerIDs returns the set of viewer IDs (active or paused) that
// currently have a non-empty local password configured, in one query.
func (l *Local) LocalPasswordViewerIDs(ctx context.Context) (map[int64]bool, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT DISTINCT viewer_id FROM identity_links WHERE provider='local' AND password_hash<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

type GrantInfo struct {
	XtreamUsername    string `json:"xtreamUsername,omitempty"`
	XtreamStreamLimit int    `json:"xtreamStreamLimit,omitempty"`
	RevealAvailable   bool   `json:"revealAvailable,omitempty"`
	Hash              string `json:"hash"`
	Surface           string `json:"surface"`
	DeviceID          string `json:"deviceId"`
	Client            string `json:"client"`
	Product           string `json:"product"`
	Version           string `json:"version"`
	LastUsed          int64  `json:"lastUsed"`
}

// List returns the viewer's sign-ins and device grants. Owner API tokens are
// listed by ListOwnerAPI instead.
func (g *Grants) List(ctx context.Context, viewerID int64) ([]GrantInfo, error) {
	now := g.now().UnixMilli()
	// An expired access grant still represents a login if the family can rotate it.
	rows, err := g.db.QueryContext(ctx, `SELECT hash,surface,device_id,client,product,version,last_used,COALESCE(xtream_username,''),xtream_stream_limit,(xtream_password<>'')
		FROM identity_grants g WHERE viewer_id=? AND revoked=0 AND surface<>'`+SurfaceOwnerAPI+`' AND (expires>? OR EXISTS (
			SELECT 1 FROM identity_refresh_families f WHERE f.access_hash=g.hash AND f.viewer_id=g.viewer_id AND f.revoked=0 AND f.absolute_expiry>? AND f.idle_expiry>?
		)) ORDER BY last_used DESC`, viewerID, now, now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []GrantInfo{}
	for rows.Next() {
		var v GrantInfo
		if err = rows.Scan(&v.Hash, &v.Surface, &v.DeviceID, &v.Client, &v.Product, &v.Version, &v.LastUsed, &v.XtreamUsername, &v.XtreamStreamLimit, &v.RevealAvailable); err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}

// LinkPlex records an already verified Plex identity. A provider subject may
// belong to only one viewer; conflicts never move it between viewers.
// LinkPlex links an external account subject; it does not select frontend behavior.
func (l *Local) LinkPlex(ctx context.Context, viewerID, subjectID int64, display string) error {
	if viewerID <= 0 || subjectID <= 0 {
		return core.ErrUnauthorized
	}
	subject := strconv.FormatInt(subjectID, 10)
	_, err := l.db.ExecContext(ctx, `INSERT INTO identity_links(viewer_id,provider,subject,display,verified_at) SELECT ?,'plex',?,?,? WHERE EXISTS(SELECT 1 FROM auth_users WHERE id=? AND origin NOT IN ('dlna_guest','sign_in')) ON CONFLICT(provider,subject) DO NOTHING`, viewerID, subject, display, time.Now().Unix(), viewerID)
	if err != nil {
		return err
	}
	var existing int64
	if err = l.db.QueryRowContext(ctx, `SELECT l.viewer_id FROM identity_links l JOIN auth_users u ON u.id=l.viewer_id WHERE l.provider='plex' AND l.subject=? AND u.origin NOT IN ('dlna_guest','sign_in')`, subject).Scan(&existing); err != nil {
		return err
	}
	if existing != viewerID {
		return core.ErrUnauthorized
	}
	return nil
}
