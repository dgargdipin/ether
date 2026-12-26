package debrid

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

// KeepFingerprint uses the account identity returned by the adapter.
// Skip reconciliation until the adapter has identified the account.
func (a Account) KeepFingerprint(cfg config.DebridProvider, lookupErr error) string {
	user := strings.TrimSpace(a.User)
	if lookupErr != nil || user == "" || user == "<nil>" {
		return ""
	}
	identity := "user\x00" + user
	sum := sha256.Sum256([]byte(cfg.Kind + "\x00" + identity))
	return hex.EncodeToString(sum[:])
}
