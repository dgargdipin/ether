package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	MinAdapterCodeLength     = 6
	MaxAdapterCodeLength     = 10
	DefaultAdapterCodeLength = 10
)

func init() {
	store.Register("identity_grants", 8, `ALTER TABLE identity_grants ADD COLUMN adapter_paired INTEGER NOT NULL DEFAULT 0;`)
}

// HasAdapterPairing checks for an active grant issued by redeeming a pairing
// code. The consumed request also covers grants issued before the marker.
func HasAdapterPairing(ctx context.Context, db *sql.DB, surface string, viewerID int64, now time.Time) (bool, error) {
	if !strings.HasPrefix(surface, "plugin:") || viewerID <= 0 {
		return false, core.ErrUnauthorized
	}
	var paired bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM identity_grants g JOIN auth_users u ON u.id=g.viewer_id
		WHERE g.viewer_id=? AND g.surface=? AND g.revoked=0 AND g.expires>? AND u.active=1 AND u.origin<>'dlna_guest'
		AND (g.adapter_paired=1 OR EXISTS (
			SELECT 1 FROM identity_quickconnect q
			WHERE q.viewer_id=g.viewer_id AND q.surface=g.surface AND q.device_id=g.device_id
			AND q.consumed=1 AND q.created_at<=g.created
		))
	)`, viewerID, surface, now.UnixMilli()).Scan(&paired)
	return paired, err
}

func (q *QuickConnect) HasAdapterPairing(ctx context.Context, surface string, viewerID int64) (bool, error) {
	return HasAdapterPairing(ctx, q.db, surface, viewerID, q.now())
}

type AdapterPairingCode struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type PendingAdapterPairing struct {
	Code       string    `json:"code"`
	DeviceName string    `json:"deviceName"`
	Client     string    `json:"client"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

func (q *QuickConnect) PendingAdapterPairings(ctx context.Context, surface string) ([]PendingAdapterPairing, error) {
	if !strings.HasPrefix(surface, "plugin:") {
		return nil, core.ErrUnauthorized
	}
	rows, err := q.db.QueryContext(ctx, `SELECT code,device_name,client,expires FROM identity_quickconnect WHERE surface=? AND viewer_id IS NULL AND consumed=0 AND expires>? ORDER BY created_at DESC, code LIMIT 20`, surface, q.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []PendingAdapterPairing
	for rows.Next() {
		var request PendingAdapterPairing
		var expires int64
		if err := rows.Scan(&request.Code, &request.DeviceName, &request.Client, &expires); err != nil {
			return nil, err
		}
		request.ExpiresAt = time.UnixMilli(expires).UTC()
		pending = append(pending, request)
	}
	return pending, rows.Err()
}

func (q *QuickConnect) DenyAdapterPairing(ctx context.Context, surface, code string) error {
	if !strings.HasPrefix(surface, "plugin:") {
		return core.ErrUnauthorized
	}
	res, err := q.db.ExecContext(ctx, `DELETE FROM identity_quickconnect
		WHERE surface=? AND code=? AND viewer_id IS NULL AND consumed=0 AND expires>?`,
		surface, normalizeQuickCode(code), q.now().UnixMilli())
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return core.ErrUnauthorized
	}
	return nil
}

func adapterCodeHash(surface, code string) string {
	hash := sha256.Sum256([]byte(surface + "\x00" + code))
	return "exchange:" + hex.EncodeToString(hash[:])
}

func (q *QuickConnect) CreateAdapterCode(ctx context.Context, surface string, viewer int64, client string, length int) (AdapterPairingCode, error) {
	if length == 0 {
		length = DefaultAdapterCodeLength
	}
	if !strings.HasPrefix(surface, "plugin:") || length < MinAdapterCodeLength || length > MaxAdapterCodeLength {
		return AdapterPairingCode{}, core.ErrUnauthorized
	}
	if q.beforeApprove != nil {
		if err := q.beforeApprove(ctx, viewer); err != nil {
			return AdapterPairingCode{}, err
		}
	}
	var random [MaxAdapterCodeLength + 16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return AdapterPairingCode{}, err
	}
	code := make([]byte, length)
	for index, value := range random[:length] {
		code[index] = codeAlphabet[int(value)%len(codeAlphabet)]
	}
	hash := adapterCodeHash(surface, string(code))
	device := surface + "-" + hex.EncodeToString(random[MaxAdapterCodeLength:])
	now := q.now()
	expires := now.Add(min(q.ttl, 5*time.Minute))
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return AdapterPairingCode{}, err
	}
	defer tx.Rollback()
	if _, err := tx.StmtContext(ctx, q.expire).ExecContext(ctx, now.UnixMilli()); err != nil {
		return AdapterPairingCode{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO identity_quickconnect(code,secret_hash,surface,device_id,client,product,version,created_at,expires,viewer_id)
		SELECT ?,?,?,?,?,?,'',?,?,id FROM auth_users WHERE id=? AND active=1 AND origin<>'dlna_guest'`, hash, hash, surface, device, client, client, now.UnixMilli(), expires.UnixMilli(), viewer)
	if err != nil {
		return AdapterPairingCode{}, err
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		return AdapterPairingCode{}, core.ErrUnauthorized
	}
	if err := tx.Commit(); err != nil {
		return AdapterPairingCode{}, err
	}
	return AdapterPairingCode{Code: string(code), ExpiresAt: expires.UTC()}, nil
}

func (q *QuickConnect) ExchangeAdapterCode(ctx context.Context, surface, code string) (string, error) {
	code = normalizeQuickCode(code)
	// The stored hash matches the full code issued for this surface. Allow
	// outstanding codes to expire normally when the manifest changes length.
	if !strings.HasPrefix(surface, "plugin:") || len(code) < MinAdapterCodeLength || len(code) > MaxAdapterCodeLength || strings.Trim(code, codeAlphabet) != "" {
		return "", core.ErrUnauthorized
	}
	codeHash := adapterCodeHash(surface, code)
	if q.beforeApprove != nil {
		var pendingViewer int64
		if err := q.db.QueryRowContext(ctx, `SELECT viewer_id FROM identity_quickconnect WHERE secret_hash=? AND surface=? AND viewer_id IS NOT NULL AND consumed=0 AND expires>?`, codeHash, surface, q.now().UnixMilli()).Scan(&pendingViewer); err == nil {
			if err := q.beforeApprove(ctx, pendingViewer); err != nil {
				return "", err
			}
		}
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	token := grantPrefix + base64.RawURLEncoding.EncodeToString(random[:])
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := q.now().UnixMilli()
	var viewer int64
	var device, client, product, version string
	err = tx.QueryRowContext(ctx, `UPDATE identity_quickconnect SET consumed=1 WHERE secret_hash=? AND surface=? AND consumed=0 AND expires>?
		AND EXISTS (SELECT 1 FROM auth_users WHERE id=identity_quickconnect.viewer_id AND active=1 AND origin<>'dlna_guest')
		RETURNING viewer_id,device_id,client,product,version`, codeHash, surface, now).Scan(&viewer, &device, &client, &product, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", core.ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	if err := q.insertGrant(ctx, tx, token, viewer, surface, device, client, product, version, now); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return token, nil
}
