package segcache

// AdmissibleRoom estimates how many bytes fit below budget eviction and
// within the measured free-space cap. It deducts resident segments, writes
// still reserved, the dropped bytes still waiting to be unlinked and, with a
// file pool attached, the whole-file bytes its last admission saw. It is
// conservative: eviction candidates earn no credit, and a file removed since
// that admission still counts until the next one.
//
// It reads one value the accounting publishes whenever one of those figures
// changes, so it never takes a lock, runs a query or measures the volume.
// It is a planning hint: every write still goes through the real admission.
//
// Unknown reads as 0: before the startup accounting completes, before the
// first measurement of the volume, after a failed measurement until the next
// good one, with no limit and nothing measured, before the first admission
// with a file pool attached, with the cache off or closed, and for a cache
// shared between nodes, whose usage lives in the shared database rather than
// in this node's memory. Without an active local fallback a clustered
// cache therefore gets only ordinary playback depth.
func (c *Cache) AdmissibleRoom() int64 {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.AdmissibleRoom()
		}
	}
	return c.room.Load()
}

// PlaybackUsageLimit returns the last published UsageLimit. A progress
// report must not wait for a disk measurement under floorMu.
func (c *Cache) PlaybackUsageLimit() int64 {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.PlaybackUsageLimit()
		}
	}
	return c.playbackLimit.Load()
}

// publishRoomLocked publishes both the ordinary cap and extension room
// under mu whenever their accounting changes.
func (c *Cache) publishRoomLocked() {
	limit := c.usageLimitLocked(c.floorCapSnap, c.floorOKSnap)
	c.playbackLimit.Store(limit)
	c.room.Store(c.roomLocked(limit))
}

func (c *Cache) roomLocked(limit int64) int64 {
	if c.closed || c.passThrough || c.shared != nil || c.policy.Mode == "off" || !c.indexed.Load() ||
		(c.files != nil && !c.filesKnown) || c.admissionFailed || c.floorFailed || c.floorEnabled && !c.floorOKSnap && !c.measuredFloor.valid {
		return 0 // includes a floor with no measurement yet
	}
	if limit < 0 {
		return 0 // no limit and nothing measured
	}
	// Leave the same headroom when the free-space cap binds first.
	if mark := highWatermark(c.budget); c.budget > 0 && limit >= mark {
		limit = mark - 1
	} else {
		limit = highWatermark(limit) - 1
	}
	used := c.used + c.segmentReserved + c.roomUnlinkBytes
	if c.files != nil {
		// Conservative against the segment volume floor when whole files
		// live on a separate disk. Both still count against the budget.
		used += c.fileAccounted
	}
	return max(0, limit-used)
}
