package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// ErrUsernameExists indicates another viewer already uses the local username.
var ErrUsernameExists = errors.New("identity: username already exists")

var ErrInvalidUsername = errors.New("identity: invalid username")

// CreateViewer atomically creates an owner-managed local viewer with a password.
func (l *Local) CreateViewer(ctx context.Context, username, password string) (int64, error) {
	return l.CreateNamedViewer(ctx, username, username, password, ViewerSettings{})
}

// CreateNamedViewer sets the display name independently of the login name.
func (l *Local) CreateNamedViewer(ctx context.Context, username, display, password string, settings ViewerSettings) (int64, error) {
	if err := ValidateViewerCredentials(username, password); err != nil {
		return 0, err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return 0, err
	}
	return l.insertLocalViewer(ctx, username, display, hash, settings)
}

// ValidateViewerCredentials checks the format without hashing the password.
func ValidateViewerCredentials(username, password string) error {
	if !validUsername(username) {
		return ErrInvalidUsername
	}
	if len(password) < MinPasswordLength {
		return ErrPasswordTooShort
	}
	return nil
}

// CreateViewerPasswordless atomically creates an owner-managed local viewer
// with no local password yet (e.g. Emby POST /Users/New followed by POST
// /Users/{id}/Password). The viewer cannot sign in until a password is set.
func (l *Local) CreateViewerPasswordless(ctx context.Context, username string) (int64, error) {
	if !validUsername(username) {
		return 0, ErrInvalidUsername
	}
	return l.insertLocalViewer(ctx, username, username, "", ViewerSettings{})
}

func (l *Local) insertLocalViewer(ctx context.Context, username, display, hash string, settings ViewerSettings) (int64, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM identity_links WHERE provider='local' AND LOWER(subject)=LOWER(?)`, username).Scan(&exists); err != nil {
		return 0, err
	}
	if exists > 0 {
		return 0, ErrUsernameExists
	}
	now := time.Now().Unix()
	var id int64
	err = tx.QueryRowContext(ctx, auth.InsertAccountSQL(`plex_id,username,title,is_owner,active,origin,created_at,updated_at`, `NULL,?,?,0,1,'local',?,?`, `RETURNING id`), username, display, now, now).Scan(&id)
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO identity_links(viewer_id,provider,subject,display,verified_at,password_hash) VALUES(?,'local',?,?,?,?)`, id, username, username, now, hash)
	if err != nil {
		return 0, err
	}
	if err = settings.write(ctx, tx, id); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	l.emitViewerCreated(id, username, "local", "local", settings)
	return id, nil
}

// CreateDLNAGuest creates an inactive, passwordless local guest with the
// given content rating limit. Callers must install its safety policy before
// activating it.
func (l *Local) CreateDLNAGuest(ctx context.Context, display, maxRating string) (int64, error) {
	if display == "" || len(display) > 128 || strings.TrimSpace(display) != display {
		return 0, errors.New("identity: invalid display")
	}
	now := time.Now().Unix()
	var id int64
	err := l.db.QueryRowContext(ctx, auth.InsertAccountSQL(`plex_id,username,title,is_owner,active,origin,max_content_rating,created_at,updated_at`, `NULL,'',?,0,0,'dlna_guest',?,?,?`, `RETURNING id`), display, strings.TrimSpace(maxRating), now, now).Scan(&id)
	return id, err
}

// ActivateDLNAGuest fails closed until an explicit safety policy exists.
func (l *Local) ActivateDLNAGuest(ctx context.Context, id int64) error {
	result, err := l.db.ExecContext(ctx, `UPDATE auth_users SET active=1,updated_at=? WHERE id=? AND origin='dlna_guest' AND active=0 AND EXISTS(SELECT 1 FROM safety_policies WHERE user_id=?)`, time.Now().Unix(), id, id)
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
	return nil
}

// ViewerSettings are saved with membership before the account can sign in.
type ViewerSettings struct {
	StreamLimit       int               `json:"streamLimit,omitempty"`
	AllowedLibraries  []core.LibraryID  `json:"allowedLibraries,omitempty"`
	StreamPreferences *trackprefs.Rules `json:"streamPreferences,omitempty"`
}

// Valid uses the same rule validation as the viewer's playback settings.
func (s ViewerSettings) Valid() bool {
	if s.StreamPreferences == nil {
		return s.StreamLimit >= 0
	}
	_, err := trackprefs.InitialRules(*s.StreamPreferences)
	return s.StreamLimit >= 0 && err == nil
}

// HasOverrides reports whether creation sets any per-viewer access or playback policy.
func (s ViewerSettings) HasOverrides() bool {
	return s.StreamLimit != 0 || len(s.AllowedLibraries) > 0 || s.StreamPreferences != nil
}

func (s ViewerSettings) write(ctx context.Context, tx *sql.Tx, id int64) error {
	if s.StreamLimit != 0 || len(s.AllowedLibraries) > 0 {
		libraries := s.AllowedLibraries
		if libraries == nil {
			libraries = []core.LibraryID{}
		}
		data, err := json.Marshal(libraries)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET stream_limit=?, allowed_libraries=? WHERE id=?`, s.StreamLimit, string(data), id); err != nil {
			return err
		}
	}
	if s.StreamPreferences != nil {
		return trackprefs.WriteInitialRules(ctx, tx, id, *s.StreamPreferences)
	}
	return nil
}
