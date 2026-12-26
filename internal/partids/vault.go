package partids

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

const vaultPackPrefix = "vault-pack:"

// VaultPack returns the Part binding for one item's choice of a Vault pack.
// The rating key supplies the episode identity. The pack can still use any
// applicable file numbering when the resolver opens it.
func VaultPack(release core.Release) string {
	key, ok := strings.CutPrefix(release.GUID, "vault:")
	if !ok || key == "" || !release.UsenetEpisodePack() {
		return ""
	}
	return vaultPackPrefix + key
}

func IsVaultPack(id string) bool {
	return strings.HasPrefix(id, vaultPackPrefix)
}
