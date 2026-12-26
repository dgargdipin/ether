package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("identity_invites", "auth")
	store.Register("identity_invites", 1, `CREATE TABLE identity_invites (hash TEXT PRIMARY KEY, viewer_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE, expires INTEGER NOT NULL, used INTEGER NOT NULL DEFAULT 0);`)
	store.Register("identity_invites", 2, `CREATE TABLE identity_invite_requests (
		request_hash TEXT PRIMARY KEY,
		invite_hash TEXT NOT NULL,
		viewer_id INTEGER REFERENCES auth_users(id) ON DELETE SET NULL
	);
	CREATE INDEX identity_invite_requests_viewer ON identity_invite_requests(viewer_id);`)
}

// InviteEvent describes an invite lifecycle event. InviteID is a non-secret
// identifier derived from the invite hash (never the redeemable secret).
type InviteEvent struct {
	Kind      string // "created", "accepted", "viewer_created"
	InviteID  string
	ViewerID  int64
	Label     string
	MaxUses   int
	ExpiresAt time.Time
	Settings  ViewerSettings // set only for viewer_created
}

func invitePublicID(hash string) string {
	if len(hash) > 12 {
		return "inv_" + hash[:12]
	}
	return "inv_" + hash
}

// Invite issues one-use links to an existing active viewer.
type Invite struct {
	db            *sql.DB
	now           func() time.Time
	ttl, grantTTL time.Duration
	onEvent       atomic.Pointer[func(InviteEvent)]
}

// SetOnEvent installs an optional non-blocking observer for invite lifecycle events.
func (i *Invite) SetOnEvent(fn func(InviteEvent)) {
	if i == nil {
		return
	}
	if fn == nil {
		i.onEvent.Store(nil)
		return
	}
	i.onEvent.Store(&fn)
}

func (i *Invite) emitEvent(ev InviteEvent) {
	if i == nil {
		return
	}
	if fn := i.onEvent.Load(); fn != nil && *fn != nil {
		(*fn)(ev)
	}
}

func NewInvite(db *sql.DB, ttl, grantTTL time.Duration, now func() time.Time) (*Invite, error) {
	if db == nil || ttl < time.Second || grantTTL < time.Second {
		return nil, errors.New("identity: invalid invite configuration")
	}
	if now == nil {
		now = time.Now
	}
	return &Invite{db: db, now: now, ttl: ttl, grantTTL: grantTTL}, nil
}
func (i *Invite) Create(ctx context.Context, viewerID int64) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	secret := base64.RawURLEncoding.EncodeToString(raw[:])
	hash, _ := secretHash(secret)
	expires := i.now().Add(i.ttl)
	res, err := i.db.ExecContext(ctx, `INSERT INTO identity_invites(hash,viewer_id,expires) SELECT ?,?,? WHERE EXISTS(SELECT 1 FROM auth_users WHERE id=? AND active=1 AND is_owner=0 AND origin NOT IN ('dlna_guest','sign_in'))`, hash, viewerID, expires.UnixMilli(), viewerID)
	if err != nil {
		return "", err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return "", core.ErrUnauthorized
	}
	i.emitEvent(InviteEvent{
		Kind:      "created",
		InviteID:  invitePublicID(hash),
		ViewerID:  viewerID,
		MaxUses:   1,
		ExpiresAt: expires.UTC(),
	})
	return secret, nil
}
func (i *Invite) Redeem(ctx context.Context, secret string) (string, error) {
	hash, ok := secretHash(secret)
	if !ok {
		return "", core.ErrUnauthorized
	}
	tx, err := i.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := i.now().UnixMilli()
	var viewer int64
	err = tx.QueryRowContext(ctx, `UPDATE identity_invites SET used=1 WHERE hash=? AND used=0 AND expires>? AND EXISTS(SELECT 1 FROM auth_users WHERE id=identity_invites.viewer_id AND active=1 AND is_owner=0 AND origin NOT IN ('dlna_guest','sign_in')) RETURNING viewer_id`, hash, now).Scan(&viewer)
	if errors.Is(err, sql.ErrNoRows) {
		return "", core.ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO identity_links(viewer_id,provider,subject,display,verified_at) VALUES(?,'invite',?,'Invite',?) RETURNING id`, viewer, hash, now).Scan(&id)
	if err != nil {
		return "", err
	}
	var raw [32]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := grantPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	gh, _ := grantHash(token)
	_, err = tx.ExecContext(ctx, `INSERT INTO identity_grants(hash,viewer_id,identity_id,surface,device_id,client,product,version,created,last_used,expires) VALUES(?,?,?,'viewer-portal','','Ether browser','','',?,?,?)`, gh, viewer, id, now, now, now+i.grantTTL.Milliseconds())
	if err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	i.emitEvent(InviteEvent{
		Kind:     "accepted",
		InviteID: invitePublicID(hash),
		ViewerID: viewer,
	})
	return token, nil
}

// CreateViewer creates an owner-managed passwordless viewer and its first
// invite atomically, so a failed invite cannot leave an unreachable account.
func (i *Invite) CreateViewer(ctx context.Context, display string) (int64, string, error) {
	return i.CreateViewerForRequest(ctx, display, "")
}

var (
	ErrInvalidInviteRequest  = errors.New("identity: invalid invite request")
	ErrInviteRequestConflict = errors.New("identity: invite request no longer available")
)

// CreateViewerForRequest accepts an optional, random 32-byte key encoded as
// hex. Retrying the same request recovers its result without storing the link
// secret. Keep the request record even if the invite or viewer is removed.
func (i *Invite) CreateViewerForRequest(ctx context.Context, display, key string) (int64, string, error) {
	return i.CreateViewerWithSettings(ctx, display, key, ViewerSettings{})
}

func ValidInviteDisplay(display string) bool {
	return len(display) > 0 && len(display) <= 128 && strings.TrimSpace(display) == display
}

// CreateViewerWithSettings creates the first invite and applies settings in
// the same transaction as membership.
func (i *Invite) CreateViewerWithSettings(ctx context.Context, display, key string, settings ViewerSettings) (int64, string, error) {
	if !ValidInviteDisplay(display) {
		return 0, "", ErrInvalidInviteRequest
	}
	var raw [32]byte
	var requestHash string
	if key == "" {
		if _, err := rand.Read(raw[:]); err != nil {
			return 0, "", err
		}
	} else {
		keyBytes, err := hex.DecodeString(key)
		if err != nil || len(keyBytes) != len(raw) {
			return 0, "", ErrInvalidInviteRequest
		}
		seed := string(keyBytes)
		requestID := sha256.Sum256([]byte("ether invite request:" + seed))
		requestHash = hex.EncodeToString(requestID[:])
		material := "ether invite secret:" + seed + display
		if settings.HasOverrides() {
			data, err := json.Marshal(settings)
			if err != nil {
				return 0, "", err
			}
			material += "\x00" + string(data)
		}
		raw = sha256.Sum256([]byte(material))
	}
	secret := base64.RawURLEncoding.EncodeToString(raw[:])
	hash, _ := secretHash(secret)
	tx, err := i.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback()
	if requestHash != "" {
		result, err := tx.ExecContext(ctx, `INSERT INTO identity_invite_requests(request_hash,invite_hash)
			VALUES(?,?) ON CONFLICT(request_hash) DO NOTHING`, requestHash, hash)
		if err != nil {
			return 0, "", err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return 0, "", err
		}
		if inserted == 0 {
			var existingID int64
			err := tx.QueryRowContext(ctx, `SELECT r.viewer_id FROM identity_invite_requests r
				JOIN identity_invites i ON i.hash=r.invite_hash AND i.viewer_id=r.viewer_id
				WHERE r.request_hash=? AND r.invite_hash=? AND i.expires>?`, requestHash, hash, i.now().UnixMilli()).Scan(&existingID)
			if errors.Is(err, sql.ErrNoRows) {
				return 0, "", ErrInviteRequestConflict
			}
			if err != nil {
				return 0, "", err
			}
			return existingID, secret, nil
		}
	}
	now := i.now().Unix()
	expires := i.now().Add(i.ttl)
	var id int64
	err = tx.QueryRowContext(ctx, auth.InsertAccountSQL(`plex_id,username,title,is_owner,active,origin,created_at,updated_at`, `NULL,'',?,0,1,'invite',?,?`, `RETURNING id`), display, now, now).Scan(&id)
	if err != nil {
		return 0, "", err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO identity_invites(hash,viewer_id,expires) VALUES(?,?,?)`, hash, id, expires.UnixMilli())
	if err != nil {
		return 0, "", err
	}
	if err = settings.write(ctx, tx, id); err != nil {
		return 0, "", err
	}

	if requestHash != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE identity_invite_requests SET viewer_id=? WHERE request_hash=?`, id, requestHash); err != nil {
			return 0, "", err
		}
	}
	if err = tx.Commit(); err != nil {
		return 0, "", err
	}
	pubID := invitePublicID(hash)
	i.emitEvent(InviteEvent{
		Kind:      "created",
		InviteID:  pubID,
		ViewerID:  id,
		Label:     display,
		MaxUses:   1,
		ExpiresAt: expires.UTC(),
	})
	i.emitEvent(InviteEvent{
		Kind:     "viewer_created",
		InviteID: pubID,
		ViewerID: id,
		Label:    display,
		Settings: settings,
	})
	return id, secret, nil
}
