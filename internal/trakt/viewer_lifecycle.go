package trakt

import "github.com/braedonsaunders/ether/internal/store"

// Per-viewer lifecycle for this component's tables: how a viewer's rows
// are purged on removal and moved on merge. See store.RegisterViewerTable.
func init() {
	store.RegisterViewerSealedTable("trakt", "trakt_tokens", "", nil, nil, "access_token", "refresh_token")
	store.RegisterViewerTable("trakt", "trakt_import_queue", "user_id", store.ViewerMergeDrop)
}
