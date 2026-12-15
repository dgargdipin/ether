package simkl

import "github.com/braedonsaunders/ether/internal/store"

// Per-viewer lifecycle for this component's tables: how a viewer's rows
// are purged on removal and moved on merge. See store.RegisterViewerTable.
func init() {
	store.RegisterViewerSealedTable("simkl", "simkl_tokens", "client_id", nil, nil, "access_token", "refresh_token")
	store.RegisterViewerSealedTable("simkl", "simkl_devices", "client_id", nil, nil, "device_code")
	store.RegisterViewerTable("simkl", "simkl_outbox", "user_id", store.ViewerMergeDrop)
}
