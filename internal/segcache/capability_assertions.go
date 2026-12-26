package segcache

import "github.com/braedonsaunders/ether/internal/core"

// Assert extension contracts at the producer so a removed method cannot
// silently make downstream consumers select their fallback.
var (
	_ core.SegmentPresence    = (*Cache)(nil)
	_ core.ReleaseSizeSource  = (*Cache)(nil)
	_ core.CachePlayRecorder  = (*Cache)(nil)
	_ core.SegmentCacheLimit  = (*Cache)(nil)
	_ core.SegmentCacheRoom   = (*Cache)(nil)
	_ core.SegmentPartsWriter = (*Cache)(nil)
)
