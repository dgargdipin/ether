package sessions

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const maxSourceTokenPayload = 4096

// Each token type has its own encryption key. Associated data binds the
// token to the authenticated surface, viewer and device without storing them.
func sourceTokenAEAD(key []byte, prefix string, scope frontend.VersionScope) (cipher.AEAD, []byte, bool) {
	if len(key) < 16 || scope.Protocol == "" || scope.Viewer == nil || scope.Viewer.ID <= 0 ||
		scope.Device.ID == "" || len(scope.Device.ID) > 512 {
		return nil, nil, false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("ether-playback-source:" + prefix))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, nil, false
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	aad := []byte(string(scope.Protocol) + "\x00" + strconv.FormatInt(scope.Viewer.ID, 10) + "\x00" + scope.Device.ID)
	return aead, aad, err == nil
}

func sealSourceToken(key []byte, prefix string, scope frontend.VersionScope, claims any) (string, error) {
	aead, aad, ok := sourceTokenAEAD(key, prefix, scope)
	if !ok {
		return "", core.ErrNotAvailable
	}
	raw, err := json.Marshal(claims)
	if err != nil || len(raw) > maxSourceTokenPayload {
		return "", core.ErrNotAvailable
	}
	return prefix + base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, raw, aad)), nil
}

func openSourceToken(key []byte, prefix string, scope frontend.VersionScope, token string, claims any) bool {
	encoded, ok := strings.CutPrefix(token, prefix)
	if !ok || len(encoded) > base64.RawURLEncoding.EncodedLen(maxSourceTokenPayload+28) {
		return false
	}
	aead, aad, ok := sourceTokenAEAD(key, prefix, scope)
	if !ok {
		return false
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || base64.RawURLEncoding.EncodeToString(sealed) != encoded {
		return false
	}
	raw, err := aead.Open(nil, nil, sealed, aad)
	return err == nil && len(raw) <= maxSourceTokenPayload && json.Unmarshal(raw, claims) == nil
}
