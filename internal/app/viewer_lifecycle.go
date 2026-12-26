package app

import "github.com/braedonsaunders/ether/internal/store"

// Per-viewer lifecycle for this component's tables: how a viewer's rows
// are purged on removal and moved on merge. See store.RegisterViewerTable.
func init() {
	store.RegisterViewerTable("mediabrowser_personal_home", "mediabrowser_personal_home", "viewer_id", store.ViewerMergeDrop)
	// Restart bindings contain stream grants tied to the original viewer.
	store.RegisterViewerTable("plex_restart_hls", "plex_restart_hls", "viewer_id", store.ViewerMergeDrop)
}
