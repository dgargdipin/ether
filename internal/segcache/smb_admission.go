package segcache

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

type smbDiskSample struct {
	limit diskLimit
	at    time.Time // monotonic time captured before the RPC
}

// measureSMB samples outside allocation and database locks. The live tally
// in the reservation transaction accounts for concurrent node writes.
func (s *sharedCache) measureSMB(force bool) (diskLimit, bool, error) {
	s.smbSpaceMu.Lock()
	defer s.smbSpaceMu.Unlock()
	if !force && time.Since(s.smbSpace.at) < floorStatEvery && s.smbSpace.limit.valid {
		return s.smbSpace.limit, false, nil
	}
	c := s.c
	c.floorMu.Lock()
	disk := c.diskFn
	c.floorMu.Unlock()
	if disk == nil {
		disk = s.smb.diskUsage
	}
	at := time.Now()
	ctx, cancel := s.context()
	defer cancel()
	var resident, removed int64
	if err := s.db.QueryRowContext(ctx, `SELECT used,disk_removed FROM segcache_pool WHERE id=1`).Scan(&resident, &removed); err != nil {
		return diskLimit{}, false, err
	}
	limit, err := measureDiskLimit(disk, resident)
	if err != nil {
		s.smbSpace = smbDiskSample{}
		return diskLimit{}, false, err
	}
	var after int64
	if err := s.db.QueryRowContext(ctx, `SELECT disk_removed FROM segcache_pool WHERE id=1`).Scan(&after); err != nil {
		return diskLimit{}, false, err
	}
	// Don't count a deletion both in the old tally and in the new free
	// space. This adjustment applies only to deletions during this sample.
	limit.bytes -= max(after-removed, 0)
	s.smbSpace = smbDiskSample{limit: limit, at: at}
	c.mu.Lock()
	c.measuredFloor = limit
	c.publishRoomLocked()
	c.mu.Unlock()
	return limit, true, nil
}

type smbRoom struct {
	resident, pending, reclaiming int64
}

func (s *sharedCache) smbRoom(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (smbRoom, error) {
	var room smbRoom
	err := q.QueryRowContext(ctx, `SELECT used,`+s.pendingWritesSQL()+`,
		(SELECT COALESCE(SUM(bytes),0) FROM segcache_reclaim WHERE at>`+s.nowSQL()+`-?)
		FROM segcache_pool WHERE id=1`, reclaimStale).
		Scan(&room.resident, &room.pending, &room.reclaiming)
	return room, err
}

func (s *sharedCache) claimSMBSegment(size, files int64, limit diskLimit) (lease string, diskShort, budgetShort int64, err error) {
	budget := s.c.MediaFileCapacity()
	ctx, cancel := s.context()
	defer cancel()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		room, err := s.smbRoom(ctx, tx)
		if err != nil {
			return err
		}
		physical, err := sumSizes(room.resident, room.pending, room.reclaiming, size)
		if err != nil {
			return err
		}
		budgetUse, err := sumSizes(room.resident, room.pending, files, size)
		if err != nil {
			return err
		}
		diskShort, budgetShort = max(physical-limit.bytes, 0), max(budgetUse-budget, 0)
		if diskShort > 0 || budgetShort > 0 {
			s.localFileBudgetCharge.Store(room.resident + room.pending)
			return ErrPoolFull
		}
		lease = randomName()
		_, err = tx.ExecContext(ctx, `INSERT INTO segcache_writes(id,bytes,expires) VALUES(?,?,`+s.nowSQL()+`+600)`, lease, size)
		if err == nil {
			s.localFileBudgetCharge.Store(room.resident + room.pending + size)
		}
		return err
	})
	return lease, diskShort, budgetShort, err
}

func (s *sharedCache) reserveSMBSegment(files FilePool, size int64) (string, error) {
	if size > s.c.MediaFileCapacity() {
		return "", ErrTooLarge
	}
	retained, reserved := int64(0), int64(0)
	if files != nil && s.c.MediaFileCapacity() != math.MaxInt64 {
		var err error
		retained, reserved, err = files.FileUsage()
		if err != nil {
			return "", err
		}
	}
	limit, fresh, err := s.measureSMB(false)
	if err != nil {
		return "", err
	}
	lease, disk, budget, err := s.claimSMBSegment(size, retained+reserved, limit)
	if errors.Is(err, ErrPoolFull) && !fresh {
		limit, _, err = s.measureSMB(true)
		if err != nil {
			return "", err
		}
		lease, disk, budget, err = s.claimSMBSegment(size, retained+reserved, limit)
	}
	if !errors.Is(err, ErrPoolFull) {
		return lease, err
	}
	freed, err := s.c.evictSegmentsBefore(max(disk, budget), time.Time{}, true)
	if err != nil {
		return "", err
	}
	if shortage := budget - freed; shortage > 0 && files != nil {
		oldFiles := retained + reserved
		allocCtx, cancel := s.context()
		err = files.WithAllocation(allocCtx, func(accounted, _ int64, candidates FileCandidates) error {
			var need int64
			if accounted <= oldFiles {
				need = shortage - (oldFiles - accounted)
			} else {
				extra := accounted - oldFiles
				need = min(shortage, math.MaxInt64-extra) + extra
			}
			_, err := evictWholeFiles(need, candidates)
			return err
		})
		cancel()
		if err != nil && !errors.Is(err, ErrPoolFull) {
			return "", err
		}
		retained, reserved, err = files.FileUsage()
		if err != nil {
			return "", err
		}
	}
	// Recheck actual free space after deleting files. Unlinked files may
	// still be open, or someone else may have used the released space.
	limit, _, err = s.measureSMB(true)
	if err != nil {
		return "", err
	}
	lease, _, _, err = s.claimSMBSegment(size, retained+reserved, limit)
	return lease, err
}

func evictWholeFiles(need int64, candidates FileCandidates) (int64, error) {
	if need <= 0 || candidates == nil {
		return 0, nil
	}
	files, err := candidates()
	if err != nil {
		return 0, err
	}
	var freed int64
	selected := false
	for _, file := range files {
		n, err := file.Evict()
		selected = selected || file.Deferred && n > 0
		if err != nil {
			return freed, err
		}
		freed += n
		if freed >= need {
			break
		}
	}
	if selected {
		return freed, ErrFileUnlinkPending
	}
	return freed, nil
}

// trimRemoteBudget is only called before acquiring the local file pool
// lock. This lets a local file admission reclaim a full remote budget.
func (c *Cache) trimRemoteBudget(files FilePool, incoming int64) error {
	budget := c.MediaFileCapacity()
	if budget == math.MaxInt64 {
		c.shared.localFileBudgetCharge.Store(0)
		return nil
	}
	used, pending, err := c.segmentAllocation()
	if err != nil {
		return err
	}
	retained, reserved, err := files.FileUsage()
	if err != nil {
		return err
	}
	total, err := sumSizes(used, pending, retained, reserved, incoming)
	if err != nil {
		return err
	}
	c.shared.localFileBudgetCharge.Store(used + pending)
	if total > budget && used > 0 {
		if _, _, err := c.shared.measureSMB(true); err != nil {
			return err
		}
		if _, err := c.evictSegmentsBefore(total-budget, time.Time{}, true); err != nil {
			return err
		}
		used, pending, err := c.segmentAllocation()
		if err == nil {
			c.shared.localFileBudgetCharge.Store(used + pending)
		}
		return err
	}
	return nil
}

func (s *sharedCache) trimDiskSpace(watermarked, forceSample bool) error {
	limit, fresh, err := s.measureSMB(forceSample)
	if err != nil {
		return err
	}
	ctx, cancel := s.context()
	defer cancel()
	room, err := s.smbRoom(ctx, s.db)
	if err != nil {
		return err
	}
	budget := s.c.MediaFileCapacity()
	need := func(room smbRoom, limit diskLimit) int64 {
		shortage := room.resident + room.pending + room.reclaiming - limit.bytes
		if watermarked && budget < math.MaxInt64 && room.resident >= highWatermark(budget) {
			if room.resident > budget || s.c.hasMultipleSegments() {
				shortage = max(shortage, room.resident-lowWatermark(budget))
			}
		}
		return shortage
	}
	shortage := need(room, limit)
	if shortage > 0 && !fresh {
		limit, _, err = s.measureSMB(true)
		if err != nil {
			return err
		}
		room, err = s.smbRoom(ctx, s.db)
		if err != nil {
			return err
		}
		shortage = need(room, limit)
	}
	if shortage > 0 {
		if _, err := s.c.evictSegmentsBefore(shortage, time.Time{}, false); err != nil {
			return err
		}
		room, err = s.smbRoom(ctx, s.db)
	}
	if err == nil && s.c.MediaFileCapacity() != math.MaxInt64 {
		s.localFileBudgetCharge.Store(room.resident + room.pending)
	}
	return err
}

// Retire only the leases. Future measurements see any bytes an expired
// writer left behind until the orphan cleanup removes them.
func (s *sharedCache) retireSMBAllocations(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM segcache_writes WHERE expires<=`+s.nowSQL()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM segcache_reclaim WHERE at<=`+s.nowSQL()+`-?`, reclaimStale)
		return err
	})
}
