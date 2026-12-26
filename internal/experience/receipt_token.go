package experience

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

const velaReceiptPrefix = "vr1."

var receiptCompressors = sync.Pool{New: func() any {
	writer, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return writer
}}

func init() {
	store.Register("experience_receipt_tokens", 1, `
CREATE TABLE IF NOT EXISTS experience_receipt_token_claims (
 digest TEXT NOT NULL, action TEXT NOT NULL, expires BIGINT NOT NULL,
 PRIMARY KEY(digest,action)
);
CREATE INDEX IF NOT EXISTS experience_receipt_token_claims_expiry ON experience_receipt_token_claims(expires);`)
}

type receiptToken struct {
	Expires, Generation int64
	Kind, ID, Purpose   string
	Rank                int
	Snapshot            string
	Delivered           bool `json:",omitempty"`
}

func newReceiptSeal(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func receiptBinding(viewer int64, device string, protocol core.Protocol) []byte {
	data, _ := json.Marshal([]any{velaReceiptPrefix, viewer, device, protocol})
	return data
}

func (s *Receipts) sealReceipt(t receiptToken, binding []byte) (string, error) {
	plain, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	writer := receiptCompressors.Get().(*gzip.Writer)
	writer.Reset(&b)
	defer func() {
		writer.Reset(io.Discard)
		receiptCompressors.Put(writer)
	}()
	if _, err := writer.Write(plain); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	nonce := make([]byte, s.seal.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	wire := s.seal.Seal(nonce, nonce, b.Bytes(), binding)
	return velaReceiptPrefix + base64.RawURLEncoding.EncodeToString(wire), nil
}

func (s *Receipts) openReceipt(token string, binding []byte) (receiptToken, string, bool) {
	var t receiptToken
	if s.seal == nil || !strings.HasPrefix(token, velaReceiptPrefix) || len(token) > 128<<10 {
		return t, "", false
	}
	wire, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, velaReceiptPrefix))
	if err != nil || len(wire) < s.seal.NonceSize() {
		return t, "", false
	}
	compressed, err := s.seal.Open(nil, wire[:s.seal.NonceSize()], wire[s.seal.NonceSize():], binding)
	if err != nil {
		return t, "", false
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return t, "", false
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, (256<<10)+1))
	if err != nil || len(data) > 256<<10 || json.Unmarshal(data, &t) != nil || t.Expires <= s.opts.Now().Unix() {
		return t, "", false
	}
	digest := sha256.Sum256(wire)
	return t, hex.EncodeToString(digest[:]), true
}

// The interaction POST makes the durable, cross-node at-most-once claim.
func (s *Receipts) claimReceiptToken(ctx context.Context, digest string, kind frontend.RowInteractionKind, expires, epoch int64) (bool, error) {
	if expires <= s.opts.Now().Unix() {
		return false, ErrReceipt
	}
	result, err := s.opts.DB.ExecContext(ctx, `INSERT INTO experience_receipt_token_claims(digest,action,expires)
		SELECT ?,?,? FROM viewer_policy_generation WHERE id=1 AND generation=?
		ON CONFLICT(digest,action) DO NOTHING`, digest, string(kind), expires, epoch)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 1 {
		return count == 1, err
	}
	current, err := viewerpolicy.Read(ctx, s.opts.DB)
	if err != nil {
		return false, err
	}
	if current != epoch {
		return false, ErrReceipt
	}
	return false, nil
}
