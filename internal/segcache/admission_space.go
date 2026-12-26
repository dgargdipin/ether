package segcache

import "errors"

// PreparedFileRoom carries one admission's measurement into the allocation
// callback. A later writer can't replace the sample this admission uses.
type PreparedFileRoom func(staging bool, accounted, unwritten, additional int64, candidates FileCandidates) error

type diskLimit struct {
	bytes int64
	valid bool
}

func measureDiskLimit(disk DiskUsageFunc, resident int64) (diskLimit, error) {
	total, free, err := disk()
	if err != nil {
		return diskLimit{}, err
	}
	if total <= 0 {
		return diskLimit{}, errors.New("cannot measure media cache volume")
	}
	free = min(max(free, 0), total)
	// Keep the signed limit: a drive can already be below its reserve
	// even after every byte accounted to this cache is removed.
	return diskLimit{bytes: resident + free - MinFreeBytes(total), valid: true}, nil
}

func (c *Cache) fileVolume() (DiskUsageFunc, bool) {
	c.floorMu.Lock()
	defer c.floorMu.Unlock()
	if c.fileDiskFn != nil {
		return c.fileDiskFn, true
	}
	return c.diskFn, false
}

// PrepareFileRoom samples the local volume before entering the allocation lock.
func (c *Cache) PrepareFileRoom(incoming int64) (PreparedFileRoom, error) {
	c, limit, err := c.prepareFileRoom(incoming, true)
	if err != nil {
		return nil, err
	}
	return func(staging bool, accounted, unwritten, additional int64, candidates FileCandidates) error {
		return c.makeRoom(accounted, unwritten, additional, candidates, roomPolicy{staging: staging, admission: true, disk: limit})
	}, nil
}

func (c *Cache) measureFileRoom(disk DiskUsageFunc, files FilePool, separate bool) (diskLimit, error) {
	resident, _, err := files.FileUsage()
	if err != nil {
		return diskLimit{}, err
	}
	if !separate {
		segments, _, err := c.segmentAllocation()
		if err != nil {
			return diskLimit{}, err
		}
		resident += segments
	}
	return measureDiskLimit(disk, resident)
}

func (c *Cache) prepareFileRoom(incoming int64, remoteBudget bool) (*Cache, diskLimit, error) {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.prepareFileRoom(incoming, remoteBudget)
		}
	}
	disk, separate := c.fileVolume()
	c.mu.Lock()
	files := c.files
	c.mu.Unlock()
	if disk == nil || files == nil {
		return c, diskLimit{}, nil
	}
	limit, err := c.measureFileRoom(disk, files, separate)
	c.mu.Lock()
	c.admissionFailed = err != nil
	if err == nil && !separate {
		c.measuredFloor = limit
	}
	c.publishRoomLocked()
	c.mu.Unlock()
	if err != nil {
		return c, diskLimit{}, err
	}
	if remoteBudget && separate && c.shared != nil && c.shared.ready.Load() {
		if err := c.trimRemoteBudget(files, incoming); err != nil {
			c.logger.Debug("NAS media budget", "err", err)
		}
	}
	return c, limit, nil
}
