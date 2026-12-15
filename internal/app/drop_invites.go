package app

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	// Preserve the migration IDs in backup headers and existing databases.
	store.Register("invites", 1, "SELECT 1;")
	store.Register("invites", 2, "SELECT 1;")
	store.Register("invites", 3, `
DROP TABLE IF EXISTS invites_pins;
DROP TABLE IF EXISTS invites_claims;
DROP TABLE IF EXISTS invites_links;
`)
}
