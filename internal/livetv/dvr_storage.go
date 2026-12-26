package livetv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

const (
	dvrStorageEvery  = 5 * time.Minute
	dvrEvictionLimit = 256
	// dvrDiskFloor stops a recording before the disk is completely full.
	dvrDiskFloor = int64(512) << 20
	// dvrBytesPerSecond estimates a recording's size before it starts
	// (8 Mbit/s, a high-bitrate HD channel).
	dvrBytesPerSecond = int64(1) << 20
)

// dvrDiskUsage reads the volume holding the recordings; tests replace it.
var dvrDiskUsage = datafs.Usage

// dvrSpace is the recordings folder's use and the disk's free space.
type dvrSpace struct {
	Used      int64 `json:"usedBytes"`
	Free      int64 `json:"freeBytes"`
	FreeKnown bool  `json:"freeKnown"`
	MaxBytes  int64 `json:"maxBytes"`
	MinFree   int64 `json:"minFreeBytes"`

	// Recordings is how many recordings the folder holds (storage view).
	Recordings int64 `json:"recordings"`
}

func (d *dvrRuntime) diskSpace(set DVRSettings, used int64) dvrSpace {
	sp := dvrSpace{Used: used, MaxBytes: set.MaxBytes, MinFree: set.MinFreeBytes}
	dir := set.Dir
	for dir != "" {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if _, free, err := dvrDiskUsage(dir); err == nil {
		sp.Free, sp.FreeKnown = free, true
	}
	return sp
}

// short reports whether need more bytes would break a limit.
func (sp dvrSpace) short(need int64) bool {
	if sp.MaxBytes > 0 && sp.Used+need > sp.MaxBytes {
		return true
	}
	return sp.freeShort(need)
}

func (sp dvrSpace) freeShort(need int64) bool {
	return sp.FreeKnown && sp.Free-need < max(sp.MinFree, dvrDiskFloor)
}

// cleanStorage only selects eviction candidates while storage is short.
func (d *dvrRuntime) cleanStorage(ctx context.Context, need int64) (dvrSpace, error) {
	set := d.settings()
	totals, err := d.store.Totals(ctx, 0)
	if err != nil {
		return dvrSpace{}, err
	}
	used := totals.Bytes
	if set.MaxBytes > 0 {
		pending, err := d.store.PendingRemovalBytes(ctx)
		if err != nil {
			return dvrSpace{}, err
		}
		used += pending
	}
	sp := d.diskSpace(set, used)
	removed := 0
	for _, watchedFirst := range []bool{true, false} {
		if watchedFirst && d.watched == nil {
			continue
		}
		var cursor dvr.Recording
		for removed < dvrEvictionLimit && sp.short(need) {
			recs, err := d.store.EvictionBatch(ctx, cursor)
			if err != nil {
				return sp, err
			}
			if len(recs) == 0 {
				break
			}
			cursor = recs[len(recs)-1]
			for _, rec := range recs {
				if removed == dvrEvictionLimit || !sp.short(need) {
					break
				}
				if seen, _ := dvr.WatchedState(d.watched, rec); seen != watchedFirst {
					continue
				}
				if d.removeRecording(ctx, set.Dir, rec, "space was needed", false, nil) == nil {
					removed++
					sp = d.diskSpace(set, sp.Used-rec.SizeBytes)
				}
			}
		}
	}
	return sp, nil
}

// removeRecording first commits the database change, then removes its files.
func (d *dvrRuntime) removeRecording(ctx context.Context, dir string, r dvr.Recording, why string, owner bool, policy *dvr.RetentionPolicy) error {
	root, rel, err := openRecordingRemoval(dir, r.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	if d.settings().Placed && r.SizeBytes > 0 {
		_, finalErr := root.Lstat(rel)
		_, partialErr := root.Lstat(rel + dvrPartialSuffix)
		if os.IsNotExist(finalErr) && os.IsNotExist(partialErr) {
			return errors.New("the recording file is unavailable on this node")
		}
	}
	committed, err := d.store.DeleteRecordingFile(ctx, r, owner, policy, func() error {
		return removeRecordingFiles(root, rel)
	})
	if committed {
		d.recordingsChanged()
	}
	if err != nil {
		d.s.logger().Warn("dvr cannot delete recording", "path", r.Path, "error", err)
		return err
	}
	d.s.logger().Info("dvr recording deleted", "path", r.Path, "reason", why)
	return nil
}

// Open and check both paths before committing. The final unlink can still
// fail, so maintenance retries committed deletions that were left on disk.
func openRecordingRemoval(dir, path string) (*os.Root, string, error) {
	if !dvrInside(dir, path) {
		return nil, "", os.ErrPermission
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", err
	}
	for _, p := range []string{rel, rel + dvrPartialSuffix} {
		info, err := root.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			root.Close()
			return nil, "", err
		}
		if info.IsDir() {
			root.Close()
			return nil, "", core.ErrNotAvailable
		}
	}
	return root, rel, nil
}

func removeRecordingFiles(root *os.Root, rel string) error {
	for _, p := range []string{rel, rel + dvrPartialSuffix} {
		if err := root.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for parent := filepath.Dir(rel); parent != "."; parent = filepath.Dir(parent) {
		if root.Remove(parent) != nil {
			break
		}
	}
	return nil
}

func (d *dvrRuntime) retryRecordingRemovals(ctx context.Context) error {
	pending, err := d.store.PendingRecordingRemovals(ctx)
	if err != nil {
		return err
	}
	dir := d.settings().Dir
	for _, rec := range pending {
		claimed, err := d.store.DeferRecordingRemoval(ctx, rec.ID)
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		root, rel, err := openRecordingRemoval(dir, rec.Path)
		if err == nil {
			err = removeRecordingFiles(root, rel)
			root.Close()
		}
		if err != nil {
			d.s.logger().Warn("dvr cannot finish deleting recording", "path", rec.Path, "error", err)
			continue
		}
		if err := d.store.AckRecordingRemoval(ctx, rec.ID); err != nil {
			return err
		}
	}
	return nil
}

// preflight makes room for a job about to start. It returns a reason when
// the job cannot record at all.
func (d *dvrRuntime) preflight(ctx context.Context, j dvr.Job) string {
	d.storageMu.Lock()
	defer d.storageMu.Unlock()
	start, end := j.Window()
	now := d.s.o.Now()
	if !now.Before(end) {
		return "the recording time has passed"
	}
	if start.Before(now) {
		start = now
	}
	reservation := max(0, int64(end.Sub(start)/time.Second)) * dvrBytesPerSecond
	need := reservation
	for _, existing := range d.reserved {
		need += existing
	}
	sp, err := d.cleanStorage(ctx, need)
	if err != nil {
		return "could not check recording space"
	}
	switch {
	case sp.MaxBytes > 0 && sp.Used+need > sp.MaxBytes:
		return "the recordings folder is full"
	case !sp.FreeKnown || sp.freeShort(need):
		return "the disk is full"
	}
	if !d.s.o.Now().Before(end) {
		return "the recording time has passed"
	}
	d.reserved[j.ID] = reservation
	return ""
}

// diskFull is checked while recording: it frees space if it can and
// reports whether the recording must stop.
func (d *dvrRuntime) diskFull(ctx context.Context, jobID string, bytesWritten int64) bool {
	d.storageMu.Lock()
	defer d.storageMu.Unlock()
	d.reserved[jobID] = max(0, d.reserved[jobID]-bytesWritten)
	sp, err := d.cleanStorage(ctx, 0)
	return err != nil || !sp.FreeKnown || sp.short(0)
}

// applyRuleRetention deletes the recordings one rule's keep policy no longer
// keeps, reading that rule's recordings only.
func (d *dvrRuntime) applyRuleRetention(ctx context.Context, rule dvr.Rule) error {
	switch rule.Keep.Mode {
	case dvr.KeepLatest, dvr.KeepDays, dvr.KeepUntilWatched:
	default:
		// "all" and "until space is needed" never expire a recording.
		return nil
	}
	d.storageMu.Lock()
	defer d.storageMu.Unlock()
	delete(d.watchedCursor, rule.ID)
	_, err := d.applyRuleRetentionLocked(ctx, rule)
	return err
}

func (d *dvrRuntime) applyRuleRetentionLocked(ctx context.Context, rule dvr.Rule) (bool, error) {
	policy := dvr.RetentionPolicy{Keep: rule.Keep, Now: d.s.o.Now()}
	var cursor dvr.Recording
	if rule.Keep.Mode == dvr.KeepUntilWatched {
		cursor = d.watchedCursor[rule.ID]
	}
	recs, err := d.store.RetentionBatch(ctx, rule, policy, cursor)
	if err != nil {
		return false, err
	}
	if rule.Keep.Mode == dvr.KeepUntilWatched {
		if len(recs) == dvr.RetentionBatchSize {
			d.watchedCursor[rule.ID] = recs[len(recs)-1]
		} else {
			delete(d.watchedCursor, rule.ID)
		}
	}
	dir := d.settings().Dir
	var failures error
	for _, rec := range recs {
		if rule.Keep.Mode == dvr.KeepUntilWatched {
			seen, at := dvr.WatchedState(d.watched, rec)
			if !policy.Expired(rec, 0, seen, at) {
				continue
			}
		}
		if err := d.removeRecording(ctx, dir, rec, "its rule no longer keeps it", false, &policy); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if !errors.Is(err, core.ErrNotFound) {
				failures = errors.Join(failures, err)
			}
		}
	}
	return len(recs) == dvr.RetentionBatchSize, failures
}

// sweepStorage applies timed retention to a bounded batch per rule.
func (d *dvrRuntime) sweepStorage(ctx context.Context) error {
	d.storageMu.Lock()
	defer d.storageMu.Unlock()
	if err := d.retryRecordingRemovals(ctx); err != nil {
		return err
	}
	rules, err := d.store.TimedRules(ctx)
	if err != nil {
		return err
	}
	var failures error
	for _, rule := range rules {
		if _, err := d.applyRuleRetentionLocked(ctx, rule); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failures = errors.Join(failures, err)
		}
	}
	_, err = d.cleanStorage(ctx, 0)
	return errors.Join(failures, err)
}

// processLatest handles only rules with pending work from a save or finish.
func (d *dvrRuntime) processLatest(ctx context.Context) error {
	work, err := d.store.PendingLatest(ctx)
	if err != nil {
		return err
	}
	now := d.s.o.Now().UnixMilli()
	var failures error
	for _, item := range work {
		if item.RetryMS > now {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		d.storageMu.Lock()
		rule, err := d.store.Rule(ctx, item.RuleID)
		more := false
		if errors.Is(err, core.ErrNotFound) {
			err = nil
		} else if err == nil && rule.Keep.Mode == dvr.KeepLatest {
			more, err = d.applyRuleRetentionLocked(ctx, rule)
		}
		d.storageMu.Unlock()
		if more || err != nil {
			failures = errors.Join(failures, err, d.store.RetryLatest(ctx, item, err != nil))
		} else {
			failures = errors.Join(failures, d.store.AckLatest(ctx, item))
		}
	}
	return failures
}

func (d *dvrRuntime) releaseSpace(jobID string) {
	d.storageMu.Lock()
	delete(d.reserved, jobID)
	d.storageMu.Unlock()
}
