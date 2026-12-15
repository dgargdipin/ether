package mdblist

import "github.com/braedonsaunders/ether/internal/store"

// Per-viewer lifecycle for this component's tables: how a viewer's rows
// are purged on removal and moved on merge. See store.RegisterViewerTable.
func init() {
	store.RegisterViewerSealedTable("mdblist", "mdblist_accounts", "", nil, nil, "api_key")
	store.RegisterViewerTable("mdblist", "mdblist_outbox", "user_id", store.ViewerMergeDrop)
}
