package identity

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("identity_quickconnect", 1, `
CREATE TABLE identity_quickconnect (
 code TEXT PRIMARY KEY, secret_hash TEXT NOT NULL UNIQUE,
 surface TEXT NOT NULL, device_id TEXT NOT NULL, client TEXT NOT NULL,
 product TEXT NOT NULL, version TEXT NOT NULL,
 expires INTEGER NOT NULL, viewer_id INTEGER, consumed INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX identity_quickconnect_expiry ON identity_quickconnect(expires);
`)
	store.Register("identity_quickconnect", 2, `ALTER TABLE identity_quickconnect ADD COLUMN device_name TEXT NOT NULL DEFAULT ''; ALTER TABLE identity_quickconnect ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0;`)
	store.Register("identity_quickconnect", 3, `ALTER TABLE identity_quickconnect ADD COLUMN replay_token TEXT NOT NULL DEFAULT ''; ALTER TABLE identity_quickconnect ADD COLUMN replay_until INTEGER NOT NULL DEFAULT 0;`)
	// Retire plaintext receipts from older versions. Their grants stay valid.
	store.Register("identity_quickconnect", 4, `UPDATE identity_quickconnect SET replay_token='', replay_until=0 WHERE replay_token<>'';`)
}

// quickReplayWindow is how long a cancelled client may repeat the same secret
// from the same device and receive the original token.
const quickReplayWindow = 60 * time.Second

// QuickConnect is a shared, one-use approval broker. HTTP handlers must rate
// limit code approval and secret polling; codes are intentionally short.
type QuickConnect struct {
	beforeApprove  func(context.Context, int64) error
	db             *sql.DB
	ttl, grantTTL  time.Duration
	now            func() time.Time
	expire, insert *sql.Stmt
	onApproved     atomic.Pointer[func(viewerID int64, target ApprovedTarget)]
}

// SetViewerRecheck installs the provider membership check before serving requests.
func (q *QuickConnect) SetViewerRecheck(check func(context.Context, int64) error) {
	if q != nil {
		q.beforeApprove = check
	}
}

// SetOnApproved installs an optional non-blocking observer notified when a
// Quick Connect code is approved by a viewer.
func (q *QuickConnect) SetOnApproved(fn func(viewerID int64, target ApprovedTarget)) {
	if q == nil {
		return
	}
	if fn == nil {
		q.onApproved.Store(nil)
		return
	}
	q.onApproved.Store(&fn)
}

const (
	quickExpireSQL = `DELETE FROM identity_quickconnect WHERE expires<=?`
	quickInsertSQL = `INSERT INTO identity_quickconnect(code,secret_hash,surface,device_id,client,product,version,device_name,created_at,expires) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(code) DO NOTHING`
)

func NewQuickConnect(db *sql.DB, ttl, grantTTL time.Duration, now func() time.Time) (*QuickConnect, error) {
	if db == nil || ttl < time.Second || grantTTL < time.Second {
		return nil, errors.New("identity: invalid quick connect configuration")
	}
	if now == nil {
		now = time.Now
	}
	expire, err := db.Prepare(quickExpireSQL)
	if err != nil {
		return nil, err
	}
	insert, err := db.Prepare(quickInsertSQL)
	if err != nil {
		return nil, err
	}
	q := &QuickConnect{db: db, ttl: ttl, grantTTL: grantTTL, now: now, expire: expire, insert: insert}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	// A committed cleanup parses the statement and flushes the journal before
	// a viewer is waiting. Later browse traffic can evict an unpinned plan.
	_, _ = expire.ExecContext(ctx, int64(0))
	return q, nil
}

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

var jellyfinCodeRange = big.NewInt(900000)

// quickCode generates a 6-character Quick Connect code. Jellyfin's server
// generates a 6-digit number in [100000, 999999] and Jellyfin Web's Quick
// Connect input enforces numeric digits (pattern="[0-9\s]*" minLength={6}),
// so the jellyfin surface uses the same 6-digit space.
func quickCode(surface string) (string, error) {
	if surface == "jellyfin" {
		n, err := rand.Int(rand.Reader, jellyfinCodeRange)
		if err != nil {
			return "", err
		}
		return strconv.FormatInt(100000+n.Int64(), 10), nil
	}
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	b := make([]byte, 6)
	for i, v := range raw {
		b[i] = codeAlphabet[int(v)%len(codeAlphabet)]
	}
	return string(b), nil
}
func secretHash(secret string) (string, bool) {
	b, e := base64.RawURLEncoding.Strict().DecodeString(secret)
	if e != nil || len(b) != 32 || base64.RawURLEncoding.EncodeToString(b) != secret {
		return "", false
	}
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:]), true
}

// Initiate creates a code to be shown on the device and a separate secret for polling.
func (q *QuickConnect) Initiate(ctx context.Context, surface string, device core.Device) (code, secret string, err error) {
	if surface == "" {
		return "", "", errors.New("identity: surface required")
	}
	if surface == SurfaceOwnerAPI {
		return "", "", core.ErrUnauthorized
	}
	var raw [32]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return
	}
	secret = base64.RawURLEncoding.EncodeToString(raw[:])
	hash, _ := secretHash(secret)
	// One transaction: the expired-code delete and the insert share a journal
	// flush. Expired codes are removed so a short code can be reused.
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	expire := tx.StmtContext(ctx, q.expire)
	insert := tx.StmtContext(ctx, q.insert)
	if _, err = expire.ExecContext(ctx, q.now().UnixMilli()); err != nil {
		return "", "", err
	}
	for i := 0; i < 10; i++ {
		code, err = quickCode(surface)
		if err != nil {
			return
		}
		now := q.now()
		res, e := insert.ExecContext(ctx, code, hash, surface, device.ID, device.Client, device.Product, device.Version, device.DeviceName, now.UnixMilli(), now.Add(q.ttl).UnixMilli())
		if e != nil {
			return "", "", e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return "", "", e
		}
		if n == 1 {
			if err = tx.Commit(); err != nil {
				return "", "", err
			}
			return code, secret, nil
		}
	}
	return "", "", errors.New("identity: could not allocate quick connect code")
}

// Approve binds a pending, unexpired code to an active viewer exactly once.
func (q *QuickConnect) Approve(ctx context.Context, code string, viewerID int64) error {
	return q.approve(ctx, "", code, viewerID)
}

// ApproveSurface restricts an approval to a request for the given surface.
func (q *QuickConnect) ApproveSurface(ctx context.Context, surface, code string, viewerID int64) error {
	if surface == "" {
		return core.ErrUnauthorized
	}
	return q.approve(ctx, surface, code, viewerID)
}

func normalizeQuickCode(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, code)
}

func (q *QuickConnect) approve(ctx context.Context, surface, code string, viewerID int64) error {
	code = normalizeQuickCode(code)
	if q.beforeApprove != nil {
		if err := q.beforeApprove(ctx, viewerID); err != nil {
			return err
		}
	}
	res, err := q.db.ExecContext(ctx, `UPDATE identity_quickconnect SET viewer_id=? WHERE code=? AND (?='' OR surface=?) AND viewer_id IS NULL AND consumed=0 AND expires>? AND EXISTS (SELECT 1 FROM auth_users WHERE id=? AND active=1 AND origin<>'dlna_guest')`, viewerID, code, surface, surface, q.now().UnixMilli(), viewerID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return q.rejectCode(ctx, code)
	}
	if fn := q.onApproved.Load(); fn != nil && *fn != nil {
		target, _ := q.ApprovedTarget(ctx, code, viewerID)
		(*fn)(viewerID, target)
	}
	return nil
}

func (q *QuickConnect) rejectCode(ctx context.Context, code string) error {
	var expires int64
	var consumed int
	var viewer sql.NullInt64
	err := q.db.QueryRowContext(ctx, `SELECT expires, consumed, viewer_id FROM identity_quickconnect WHERE code=?`, code).Scan(&expires, &consumed, &viewer)
	if err != nil {
		return core.ErrUnauthorized
	}
	// A code that already signed a device in stays "used" after its window
	// closes. Only a real code that was never approved is expired.
	if consumed != 0 || viewer.Valid {
		return ErrQuickConnectUsed
	}
	if expires <= q.now().UnixMilli() {
		return ErrQuickConnectExpired
	}
	return core.ErrUnauthorized
}

// ApprovedTarget reports the device bound to a code this viewer just approved.
func (q *QuickConnect) ApprovedTarget(ctx context.Context, code string, viewerID int64) (ApprovedTarget, error) {
	var target ApprovedTarget
	err := q.db.QueryRowContext(ctx, `SELECT device_name, client, product, surface FROM identity_quickconnect WHERE code=? AND viewer_id=?`, normalizeQuickCode(code), viewerID).Scan(&target.DeviceName, &target.Client, &target.Product, &target.Surface)
	return target, err
}

// Poll consumes an approved request and creates its grant in one transaction.
// ErrQuickConnectPending means that approval has not yet happened.
var ErrQuickConnectPending = errors.New("identity: quick connect pending")

// ErrQuickConnectExpired means the code was real and its window has closed.
var ErrQuickConnectExpired = errors.New("identity: quick connect expired")

// ErrQuickConnectUsed means the code was already approved or redeemed.
var ErrQuickConnectUsed = errors.New("identity: quick connect already used")

// ApprovedTarget is the device a successful approval was bound to.
type ApprovedTarget struct {
	DeviceName string
	Client     string
	Product    string
	Surface    string
}

// StatusSurface reports approval without consuming the secret or issuing a grant.
func (q *QuickConnect) StatusSurface(ctx context.Context, surface, secret string) (bool, error) {
	details, err := q.DetailsSurface(ctx, surface, secret)
	return details.Approved, err
}

type QuickConnectDetails struct {
	Approved  bool
	Code      string
	Device    core.Device
	CreatedAt time.Time
	ExpiresAt time.Time
}

// DetailsSurface reads metadata without consuming a valid surface-bound secret.
func (q *QuickConnect) DetailsSurface(ctx context.Context, surface, secret string) (QuickConnectDetails, error) {
	var details QuickConnectDetails
	hash, ok := secretHash(secret)
	if !ok || surface == "" {
		return details, core.ErrUnauthorized
	}
	var viewer sql.NullInt64
	var active bool
	var created, expires int64
	err := q.db.QueryRowContext(ctx, `SELECT code,device_id,client,product,version,device_name,created_at,expires,viewer_id, EXISTS (SELECT 1 FROM auth_users WHERE id=identity_quickconnect.viewer_id AND active=1) FROM identity_quickconnect WHERE secret_hash=? AND surface=? AND consumed=0 AND expires>?`, hash, surface, q.now().UnixMilli()).Scan(&details.Code, &details.Device.ID, &details.Device.Client, &details.Device.Product, &details.Device.Version, &details.Device.DeviceName, &created, &expires, &viewer, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return details, core.ErrUnauthorized
	}
	if err != nil {
		return details, err
	}
	if viewer.Valid && !active {
		return details, core.ErrUnauthorized
	}
	if created == 0 {
		created = expires - q.ttl.Milliseconds()
	}
	details.CreatedAt = time.UnixMilli(created)
	details.ExpiresAt = time.UnixMilli(expires)
	details.Approved = viewer.Valid
	return details, nil
}

func (q *QuickConnect) Poll(ctx context.Context, secret string) (string, error) {
	return q.poll(ctx, "", secret, nil)
}

// PollSurface verifies the surface atomically before consuming the request.
func (q *QuickConnect) PollSurface(ctx context.Context, surface, secret string) (string, error) {
	if surface == "" {
		return "", core.ErrUnauthorized
	}
	return q.poll(ctx, surface, secret, nil)
}

// PollSurfaceDevice redeems a secret, or repeats the same token for a short
// window when the device and client match the one that started the code.
func (q *QuickConnect) PollSurfaceDevice(ctx context.Context, surface, secret string, device core.Device) (string, error) {
	if surface == "" {
		return "", core.ErrUnauthorized
	}
	return q.poll(ctx, surface, secret, &device)
}

// The device retains the polling secret. The database stores only its hash,
// which cannot open a replay receipt.
func quickReplayCipher(secret string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, "ether quick connect replay", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (q *QuickConnect) poll(ctx context.Context, requestedSurface, secret string, replayDevice *core.Device) (string, error) {
	hash, ok := secretHash(secret)
	if !ok {
		return "", core.ErrUnauthorized
	}
	if q.beforeApprove != nil {
		var pendingViewer int64
		if err := q.db.QueryRowContext(ctx, `SELECT viewer_id FROM identity_quickconnect WHERE secret_hash=? AND (?='' OR surface=?) AND viewer_id IS NOT NULL AND consumed=0 AND expires>?`, hash, requestedSurface, requestedSurface, q.now().UnixMilli()).Scan(&pendingViewer); err == nil {
			if err := q.beforeApprove(ctx, pendingViewer); err != nil {
				return "", err
			}
		}
	}
	receiptCipher, err := quickReplayCipher(secret)
	if err != nil {
		return "", err
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := q.now().UnixMilli()
	var raw [32]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := grantPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	receipt := base64.RawURLEncoding.EncodeToString(receiptCipher.Seal(nil, nil, []byte(token), nil))
	replayUntil := now + quickReplayWindow.Milliseconds()
	var viewer int64
	var surface, device, client, product, version string
	err = tx.QueryRowContext(ctx, `UPDATE identity_quickconnect SET consumed=1, replay_token=?, replay_until=? WHERE secret_hash=? AND (?='' OR surface=?) AND surface<>'`+SurfaceOwnerAPI+`' AND viewer_id IS NOT NULL AND consumed=0 AND expires>? AND EXISTS (SELECT 1 FROM auth_users WHERE id=identity_quickconnect.viewer_id AND active=1 AND origin<>'dlna_guest') RETURNING viewer_id,surface,device_id,client,product,version`, receipt, replayUntil, hash, requestedSurface, requestedSurface, now).Scan(&viewer, &surface, &device, &client, &product, &version)
	if errors.Is(err, sql.ErrNoRows) {
		if replayDevice != nil {
			replayed, e := q.replay(ctx, tx, requestedSurface, hash, *replayDevice, now, receiptCipher)
			if e == nil {
				if err = tx.Commit(); err != nil {
					return "", err
				}
				return replayed, nil
			}
			if !errors.Is(e, sql.ErrNoRows) {
				return "", e
			}
		}
		var pending int
		e := tx.QueryRowContext(ctx, `SELECT 1 FROM identity_quickconnect WHERE secret_hash=? AND (?='' OR surface=?) AND viewer_id IS NULL AND consumed=0 AND expires>?`, hash, requestedSurface, requestedSurface, now).Scan(&pending)
		if e == nil {
			return "", ErrQuickConnectPending
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return "", e
		}
		return "", core.ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	if err = q.insertGrant(ctx, tx, token, viewer, surface, device, client, product, version, now); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return token, nil
}

func (q *QuickConnect) insertGrant(ctx context.Context, tx *sql.Tx, token string, viewer int64, surface, device, client, product, version string, now int64) error {
	hash, _ := grantHash(token)
	_, err := tx.ExecContext(ctx, `INSERT INTO identity_grants(hash,viewer_id,surface,device_id,client,product,version,created,last_used,expires) VALUES(?,?,?,?,?,?,?,?,?,?)`, hash, viewer, surface, device, client, product, version, now, now, now+q.grantTTL.Milliseconds())
	return err
}

func (q *QuickConnect) replay(ctx context.Context, tx *sql.Tx, requestedSurface, hash string, device core.Device, now int64, receiptCipher cipher.AEAD) (string, error) {
	var receipt, storedDevice, storedClient, surface string
	var viewer int64
	err := tx.QueryRowContext(ctx, `SELECT replay_token,device_id,client,viewer_id,surface FROM identity_quickconnect WHERE secret_hash=? AND (?='' OR surface=?) AND surface<>'`+SurfaceOwnerAPI+`' AND consumed=1 AND replay_until>? AND replay_token<>''`, hash, requestedSurface, requestedSurface, now).Scan(&receipt, &storedDevice, &storedClient, &viewer, &surface)
	if err != nil {
		return "", err
	}
	// Android TV initiates with a random user-scoped device hash, but
	// redeems with its installation ID. The approved secret authorizes
	// redemption; keep the original grant binding on retries as well.
	rotatingAndroidTV := surface == "jellyfin" && frontend.JellyfinAndroidTVClient(storedClient) && frontend.JellyfinAndroidTVClient(device.Client)
	if !rotatingAndroidTV && (device.ID != storedDevice || device.Client != storedClient) {
		return "", core.ErrUnauthorized
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(receipt)
	if err != nil {
		return "", core.ErrUnauthorized
	}
	plain, err := receiptCipher.Open(nil, nil, ciphertext, nil)
	if err != nil {
		return "", core.ErrUnauthorized
	}
	token := string(plain)
	grantHashValue, ok := grantHash(token)
	if !ok {
		return "", core.ErrUnauthorized
	}
	var live int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM identity_grants g JOIN auth_users u ON u.id=g.viewer_id WHERE g.hash=? AND g.surface=? AND g.viewer_id=? AND g.revoked=0 AND g.expires>? AND u.active=1`, grantHashValue, surface, viewer, now).Scan(&live)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", core.ErrUnauthorized
		}
		return "", err
	}
	return token, nil
}
