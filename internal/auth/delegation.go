package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const delegationPrefix = "ether-cast-"

// Plex cast receivers reuse the transient token for the whole playback session.
const delegationTTL = 48 * time.Hour

func init() {
	store.Register("auth", 3, `
CREATE TABLE auth_delegations (
 token_hash TEXT PRIMARY KEY,
 user_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE,
 expires_at INTEGER NOT NULL
);
CREATE INDEX auth_delegations_user ON auth_delegations(user_id);
`)
	const addCastGeneration = `ALTER TABLE auth_users ADD COLUMN cast_generation BIGINT NOT NULL DEFAULT 0`
	const createCastSigningKey = `CREATE TABLE auth_cast_signing_key (id INTEGER PRIMARY KEY, secret TEXT NOT NULL)`
	store.Register("auth", 16, addCastGeneration+"; "+createCastSigningKey)
}

// seedDelegationSigningKey runs after logical imports, before serving clients.
// Concurrent startups share the winning key, and a restored key is preserved.
func seedDelegationSigningKey(ctx context.Context, db *sql.DB) error {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auth_cast_signing_key WHERE id=1)`).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `INSERT INTO auth_cast_signing_key(id,secret) VALUES(1,?) ON CONFLICT(id) DO NOTHING`, hex.EncodeToString(key[:]))
	return err
}

var _ core.DelegationAuth = (*Service)(nil)

const signedDelegationPrefix = delegationPrefix + "v2."
const delegationPayloadSize = 24 + sha256.Size

type delegationDeviceKey struct{}

// WithDelegationDevice identifies the sender requesting a cast credential.
// The receiving Plex player uses the credential as a bearer, since it is
// a different device and need not repeat the sender's client identifier.
func WithDelegationDevice(ctx context.Context, device string) context.Context {
	return context.WithValue(ctx, delegationDeviceKey{}, device)
}

func (s *Service) delegationSigningState(ctx context.Context, userID int64) (secret string, generation uint64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT k.secret,u.cast_generation
FROM auth_users u CROSS JOIN auth_cast_signing_key k
WHERE u.id=? AND u.active=1 AND u.origin<>'dlna_guest' AND k.id=1`, userID).Scan(&secret, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		err = core.ErrUnauthorized
	}
	return
}

func delegationMAC(secret string, payload []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(signedDelegationPrefix))
	mac.Write(payload)
	return mac.Sum(nil)
}

// IssueDelegation signs a server-local credential using cluster-shared key
// material. Issuing a token does not create a durable credential row.
func (s *Service) IssueDelegation(ctx context.Context, userID int64) (string, error) {
	secret, generation, err := s.delegationSigningState(ctx, userID)
	if err != nil {
		return "", err
	}
	var payload [delegationPayloadSize]byte
	binary.BigEndian.PutUint64(payload[:8], uint64(userID))
	binary.BigEndian.PutUint64(payload[8:16], uint64(s.o.Now().Add(delegationTTL).Unix()))
	binary.BigEndian.PutUint64(payload[16:24], generation)
	device, _ := ctx.Value(delegationDeviceKey{}).(string)
	deviceHash := sha256.Sum256([]byte(device))
	copy(payload[24:], deviceHash[:])
	signed := append(payload[:], delegationMAC(secret, payload[:])...)
	return signedDelegationPrefix + base64.RawURLEncoding.EncodeToString(signed), nil
}

func (s *Service) validateSignedDelegation(ctx context.Context, encoded string) (int64, time.Time, uint64, error) {
	if len(encoded) != base64.RawURLEncoding.EncodedLen(delegationPayloadSize+sha256.Size) {
		return 0, time.Time{}, 0, core.ErrUnauthorized
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return 0, time.Time{}, 0, core.ErrUnauthorized
	}
	id := int64(binary.BigEndian.Uint64(raw[:8]))
	expires := time.Unix(int64(binary.BigEndian.Uint64(raw[8:16])), 0).UTC()
	generation := binary.BigEndian.Uint64(raw[16:24])
	if id <= 0 || !s.o.Now().Before(expires) {
		return 0, time.Time{}, 0, core.ErrUnauthorized
	}
	secret, current, err := s.delegationSigningState(ctx, id)
	if err != nil {
		return 0, time.Time{}, 0, err
	}
	if generation != current || !hmac.Equal(raw[delegationPayloadSize:], delegationMAC(secret, raw[:delegationPayloadSize])) {
		return 0, time.Time{}, 0, core.ErrUnauthorized
	}
	return id, expires, generation, nil
}

// PruneDelegations removes credentials that authentication already rejects.
func (s *Service) PruneDelegations(ctx context.Context) (int64, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM auth_delegations WHERE expires_at<=?`, s.o.Now().Unix())
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Service) authenticateDelegation(ctx context.Context, token string) (*core.User, time.Time, uint64, error) {
	var id int64
	var expires time.Time
	var generation uint64
	if encoded, signed := strings.CutPrefix(token, signedDelegationPrefix); signed {
		var err error
		id, expires, generation, err = s.validateSignedDelegation(ctx, encoded)
		if err != nil {
			return nil, time.Time{}, 0, err
		}
	} else {
		// Recognize credentials issued before the stateless format landed.
		var expiresAt int64
		err := s.db.QueryRowContext(ctx, `SELECT user_id, expires_at FROM auth_delegations WHERE token_hash=? AND expires_at>?`, HashToken(token), s.o.Now().Unix()).Scan(&id, &expiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, time.Time{}, 0, core.ErrUnauthorized
		}
		if err != nil {
			return nil, time.Time{}, 0, err
		}
		expires = time.Unix(expiresAt, 0).UTC()
	}
	r, err := scanRow(s.db.QueryRowContext(ctx, `SELECT `+userColumns(ctx, s.db)+` FROM auth_users WHERE id=? AND active=1 AND origin<>'dlna_guest'`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, 0, core.ErrUnauthorized
	}
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	u := r.effective()
	u.IsOwner, u.Delegated = false, true
	return &u, expires, generation, nil
}
