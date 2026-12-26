package debrid

// claimReason is why a removal site wants an item gone.
type claimReason string

const (
	reasonUncachedTrial claimReason = "uncached-trial" // a cached-only add that is not ready
	reasonFailedTrial   claimReason = "failed-trial"   // file choice or the torrent itself failed
	reasonBlockedLink   claimReason = "blocked-link"   // the provider will not serve the chosen file
	reasonQueuedTrial   claimReason = "queued-trial"   // TorBox queued a cached-only add
	reasonReadyLoser    claimReason = "ready-loser"    // a ready Play trial lost the selection
	reasonOwnerPress    claimReason = "owner-press"
	reasonReplaced      claimReason = "replaced"
)
