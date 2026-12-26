package sessions

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const versionTokenPrefix = "v3_"
const versionTokenTagSize = 16
const versionClaimsSize = 17 // parent, issuance week, listed flag

// Weekly issuance keeps IDs stable across requests and nodes. The expiry is
// derived from the authenticated week using the previous 90-day retention.
const versionWeekSeconds = int64(7 * 24 * 60 * 60)
const versionLifetime = 90 * 24 * time.Hour

type versionClaims struct {
	item    core.RatingKey
	release string
	week    int64
	listed  bool
}

func versionWeek(now time.Time) int64 {
	return now.Unix() / versionWeekSeconds
}

func (claims versionClaims) expires() time.Time {
	return time.Unix(claims.week*versionWeekSeconds, 0).Add(versionLifetime)
}

func (claims versionClaims) live(now time.Time) bool {
	return claims.week >= 0 && claims.week <= versionWeek(now) && now.Before(claims.expires())
}

func compactVersionID(protocol frontend.Protocol) bool {
	return protocol == "jellyfin" || protocol == "emby"
}

func versionMAC(key []byte, protocol frontend.Protocol, payload []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("ether-version-handle-v3\x00" + string(protocol) + "\x00"))
	mac.Write(payload)
	return mac.Sum(nil)
}

func encodeVersionHandle(key []byte, protocol frontend.Protocol, claims versionClaims) string {
	var header [versionClaimsSize]byte
	binary.BigEndian.PutUint64(header[:8], uint64(claims.item))
	binary.BigEndian.PutUint64(header[8:16], uint64(claims.week))
	if claims.listed {
		header[16] = 1
	}
	payload := append(header[:], claims.release...)
	tag := versionMAC(key, protocol, payload)
	if !compactVersionID(protocol) {
		sealed := append([]byte(nil), tag[:versionTokenTagSize]...)
		versionTokenCipher(key, sealed).XORKeyStream(payload, payload)
		return versionTokenPrefix + base64.RawURLEncoding.EncodeToString(append(sealed, payload...))
	}
	// Preserve UUIDv4 and Infuse's eight-hex prefix. Four bits encode the
	// week modulo 16 (longer than the validity window). The MAC covers the
	// full week, so IDs cannot come back into use when these bits wrap.
	id := tag[:16]
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x20 | 0x80 | byte(claims.week&15)<<1 | header[16]
	copy(id[9:], header[1:8])
	return versionUUID(id)
}

func versionUUID(id []byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

// Compact claims are untrusted until the complete UUID matches a selector
// for the supplied parent and is reproduced with the authenticated week.
func compactVersionClaims(handle string, now time.Time) versionClaims {
	id, err := hex.DecodeString(strings.ReplaceAll(handle, "-", ""))
	if err != nil || len(id) != 16 {
		return versionClaims{}
	}
	var parent [8]byte
	copy(parent[1:], id[9:])
	item := core.RatingKey(binary.BigEndian.Uint64(parent[:]))
	if !item.Valid() {
		return versionClaims{}
	}
	current := versionWeek(now)
	week := current - ((current - int64(id[8]>>1&15)) & 15)
	return versionClaims{item: item, week: week, listed: id[8]&1 != 0}
}

// Selectors can contain private URLs. Deriving the IV from authenticated
// plaintext keeps the ID stable within its issuance week and the selector
// opaque. Authentication and encryption use separate keys.
func versionTokenCipher(key, tag []byte) cipher.Stream {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("ether-version-handle-v3-encryption"))
	block, _ := aes.NewCipher(mac.Sum(nil))
	return cipher.NewCTR(block, tag)
}

func normalizeVersionToken(handle string) string {
	if len(handle) > frontend.MaxVersionHandleLength {
		return ""
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(handle[len(versionTokenPrefix):])
	if err != nil || len(raw) < versionTokenTagSize+versionClaimsSize+1 ||
		len(raw) > versionTokenTagSize+versionClaimsSize+512 ||
		versionTokenPrefix+base64.RawURLEncoding.EncodeToString(raw) != handle {
		return ""
	}
	return handle
}

func decodeVersionClaims(key []byte, protocol frontend.Protocol, handle string) versionClaims {
	if len(key) < 16 || compactVersionID(protocol) || !strings.HasPrefix(handle, versionTokenPrefix) || normalizeVersionToken(handle) == "" {
		return versionClaims{}
	}
	raw, _ := base64.RawURLEncoding.DecodeString(handle[len(versionTokenPrefix):])
	tag, payload := raw[:versionTokenTagSize], raw[versionTokenTagSize:]
	versionTokenCipher(key, tag).XORKeyStream(payload, payload)
	if !hmac.Equal(tag, versionMAC(key, protocol, payload)[:versionTokenTagSize]) || payload[16] > 1 {
		return versionClaims{}
	}
	return versionClaims{
		item:    core.RatingKey(binary.BigEndian.Uint64(payload[:8])),
		week:    int64(binary.BigEndian.Uint64(payload[8:16])),
		listed:  payload[16] == 1,
		release: string(payload[versionClaimsSize:]),
	}
}

// legacyVersionID authenticates a reverse lookup from an older node.
func legacyVersionID(key []byte, protocol frontend.Protocol, item core.RatingKey, release string) string {
	mac := hmac.New(sha256.New, key)
	var k [8]byte
	binary.BigEndian.PutUint64(k[:], uint64(item))
	mac.Write([]byte("ether-version-id-v1\x00" + string(protocol) + "\x00"))
	mac.Write(k[:])
	mac.Write([]byte(release))
	id := mac.Sum(nil)[:16]
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return versionUUID(id)
}
