package stream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	archiveListCacheMax   = 128
	archiveListCacheTTL   = 15 * time.Minute
	archiveListTimeout    = 15 * time.Second
	archiveListMaxBytes   = 16 << 20 // 16 MiB total header reads per NZB
	archiveListMaxSets    = 8
	archiveListMaxRARVols = 32
	archiveListMaxMembers = 4096
)

// archiveListParallelVolumes parses a RAR set's volumes concurrently when
// listing members. The serial scan stays reachable (tests compare the two).
var archiveListParallelVolumes = true

// archiveListParallelCeilingFactor caps the bytes a parallel scan reads in
// total at this multiple of the budget left when it starts. Volumes reading
// together each count against their own copy of the budget, so without it a
// hostile set could make the scan read volumes x budget. When the cap is hit
// the parallel attempt is dropped and the serial scan runs once instead, so the
// listing is the serial one and at most (factor + 1) x budget is read.
const archiveListParallelCeilingFactor = 2

var errArchiveListBudget = errors.New("stream: archive member listing byte budget exceeded")

type archiveListCacheEntry struct {
	sets      map[int]ArchiveSetResult
	expiresAt time.Time
	lastUsed  time.Time
}

// An archive scan owns its canceled segment flights until they exit.
type archiveListWorkKey struct{}

type archiveListFlight struct {
	done chan struct{}
	sets map[int]ArchiveSetResult
	err  error
}

type budgetReaderAt struct {
	r         io.ReaderAt
	remaining *atomic.Int64
	// speculative limits header reads across all parallel attempts in one listing.
	speculative *atomic.Int64
	ctx         context.Context
	trip        func()
}

func (b budgetReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.ctx != nil && b.ctx.Err() != nil {
		return 0, b.ctx.Err()
	}
	size := int64(len(p))
	if !reserveArchiveListBytes(b.remaining, size) {
		return 0, errArchiveListBudget
	}
	if b.speculative != nil && !reserveArchiveListBytes(b.speculative, size) {
		b.remaining.Add(size)
		b.trip()
		return 0, errArchiveListBudget
	}
	return b.r.ReadAt(p, off)
}

func reserveArchiveListBytes(remaining *atomic.Int64, size int64) bool {
	for {
		left := remaining.Load()
		if size > left {
			return false
		}
		if remaining.CompareAndSwap(left, left-size) {
			return true
		}
	}
}

// ArchiveSetResult records the scan of one set, including readable members of
// a partial scan. A nil Err means the complete member list was read.
type ArchiveSetResult struct {
	Path    string
	Members []core.ReleaseMember
	Err     error
}

// ListArchiveMembers returns available members, including those from partial
// scans. Callers that publish a complete file set use ListArchiveSets.
func (e *Engine) ListArchiveMembers(ctx context.Context, nzbData []byte) (map[int][]core.ReleaseMember, error) {
	sets, err := e.ListArchiveSets(ctx, nzbData)
	return archiveMembers(sets), err
}

func archiveMembers(sets map[int]ArchiveSetResult) map[int][]core.ReleaseMember {
	out := make(map[int][]core.ReleaseMember)
	for index, set := range sets {
		if len(set.Members) != 0 {
			out[index] = set.Members
		}
	}
	return out
}

// ListArchiveSets scans RAR, 7z and ZIP sets within the archive listing budget.
// Results are keyed by the NZB index of the first volume.
func (e *Engine) ListArchiveSets(ctx context.Context, nzbData []byte) (map[int]ArchiveSetResult, error) {
	if e == nil || len(nzbData) == 0 {
		return nil, nil
	}
	if err := e.ctx.Err(); err != nil {
		return nil, ErrClosed
	}

	sum := sha256.Sum256(nzbData)
	key := hex.EncodeToString(sum[:])
	now := time.Now()

	e.archiveListMu.Lock()
	if ent := e.archiveList[key]; ent != nil && ent.expiresAt.After(now) {
		ent.lastUsed = now
		out := cloneArchiveSets(ent.sets)
		e.archiveListMu.Unlock()
		return out, nil
	}
	if fl := e.archiveListFlights[key]; fl != nil {
		e.archiveListMu.Unlock()
		select {
		case <-fl.done:
			return cloneArchiveSets(fl.sets), fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		e.archiveListMu.Unlock()
		return nil, err
	}
	if e.archiveListFlights == nil {
		e.archiveListFlights = map[string]*archiveListFlight{}
	}
	fl := &archiveListFlight{done: make(chan struct{})}
	e.archiveListFlights[key] = fl
	e.archiveListMu.Unlock()

	// Run the archive scan detached from the caller's deadline (e.g. a 5 s
	// plugin /resolve slice) so multi-volume RAR probes finish within
	// archiveListTimeout and cache the full member list for the next slice
	// instead of caching a caller-truncated partial scan.
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		e.archiveListMu.Lock()
		if e.archiveListFlights[key] == fl {
			delete(e.archiveListFlights, key)
		}
		fl.err = ErrClosed
		close(fl.done)
		e.archiveListMu.Unlock()
		return nil, ErrClosed
	}
	e.wg.Add(1)
	e.mu.Unlock()

	scanCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(e.ctx, cancel)
	dataCopy := bytes.Clone(nzbData)
	go func() {
		defer e.wg.Done()
		defer stop()
		defer cancel()
		var (
			sets map[int]ArchiveSetResult
			err  error
		)
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("stream: archive member listing panic: %v", p)
			}
			e.archiveListMu.Lock()
			if e.archiveListFlights[key] == fl {
				delete(e.archiveListFlights, key)
			}
			if err == nil && e.ctx.Err() == nil && completeArchiveSets(sets) {
				if e.archiveList == nil {
					e.archiveList = map[string]*archiveListCacheEntry{}
				}
				now := time.Now()
				for k, ent := range e.archiveList {
					if !ent.expiresAt.After(now) {
						delete(e.archiveList, k)
					}
				}
				for len(e.archiveList) >= archiveListCacheMax {
					var oldestKey string
					var oldest *archiveListCacheEntry
					for k, ent := range e.archiveList {
						if oldest == nil || ent.lastUsed.Before(oldest.lastUsed) {
							oldestKey = k
							oldest = ent
						}
					}
					if oldest == nil {
						break
					}
					delete(e.archiveList, oldestKey)
				}
				e.archiveList[key] = &archiveListCacheEntry{
					sets:      cloneArchiveSets(sets),
					expiresAt: now.Add(archiveListCacheTTL),
					lastUsed:  now,
				}
			}
			fl.sets = sets
			fl.err = err
			close(fl.done)
			e.archiveListMu.Unlock()
		}()
		sets, err = e.scanArchiveSets(scanCtx, dataCopy)
	}()

	select {
	case <-fl.done:
		return cloneArchiveSets(fl.sets), fl.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (e *Engine) scanArchiveSets(ctx context.Context, nzbData []byte) (map[int]ArchiveSetResult, error) {
	rel, err := e.acquire(nzbData)
	if err != nil {
		return nil, err
	}
	defer e.release(rel)

	rel.infoMu.RLock()
	sets := rel.archivePlanLocked().sets
	rel.infoMu.RUnlock()
	if len(sets) == 0 {
		return nil, nil
	}

	listCtx, cancel := context.WithTimeout(ctx, archiveListTimeout)
	defer cancel()
	listCtx = core.WithStreamKey(listCtx, rel)
	listCtx = context.WithValue(listCtx, archiveListWorkKey{}, true)

	b := &builder{e: e, rel: rel, prio: core.PriorityLive}
	var remaining atomic.Int64
	remaining.Store(archiveListMaxBytes)
	wrap := func(r io.ReaderAt) io.ReaderAt {
		return budgetReaderAt{r: r, remaining: &remaining}
	}
	b.budget = &remaining
	b.rarSpeculativeLeft = archiveListParallelCeilingFactor * archiveListMaxBytes

	out := make(map[int]ArchiveSetResult, len(sets))
	for i, set := range sets {
		first := set.files[0]
		result := ArchiveSetResult{Path: first.file.OriginalName()}
		switch {
		case listCtx.Err() != nil:
			result.Err = listCtx.Err()
		case i >= archiveListMaxSets || remaining.Load() <= 0:
			result.Err = errArchiveListBudget
		default:
			result.Members, result.Err = b.listArchiveSetMembers(listCtx, set.files, wrap)
			if result.Err == nil && !set.Complete() {
				result.Err = errArchiveListIncomplete
			}
		}
		out[first.idx] = result
	}
	return out, nil
}

var errArchiveListIncomplete = errors.New("stream: incomplete archive member listing")

func (b *builder) listArchiveSetMembers(ctx context.Context, vols []*postedFile, wrap func(io.ReaderAt) io.ReaderAt) ([]core.ReleaseMember, error) {
	head, err := b.sniff(ctx, vols[0])
	if err != nil {
		return nil, err
	}
	switch archive.Detect(head) {
	case archive.FormatRAR4, archive.FormatRAR5:
		return b.listRARSetMembers(ctx, vols, wrap)
	case archive.Format7z:
		return b.list7zSetMembers(ctx, vols, head, wrap)
	case archive.FormatZIP:
		return b.listZIPSetMembers(ctx, vols, wrap)
	default:
		return nil, archive.ErrUnsupported
	}
}

func (b *builder) listRARSetMembers(ctx context.Context, vols []*postedFile, wrap func(io.ReaderAt) io.ReaderAt) ([]core.ReleaseMember, error) {
	if err := b.heads(ctx, vols[:1]); err != nil {
		return nil, err
	}
	// Check whether multi-volume sets are native RAR volumes or byte-split
	// single RAR (.rar.001/.rar.002 where only volume 0 carries a RAR signature).
	if len(vols) > 1 {
		if head2, err := b.sniff(ctx, vols[1]); err == nil {
			f2 := archive.Detect(head2)
			if f2 != archive.FormatRAR4 && f2 != archive.FormatRAR5 {
				return b.listConcatRARMembers(ctx, vols, wrap)
			}
		}
	}

	limit := min(len(vols), archiveListMaxRARVols)
	var parsed []*archive.RARVolume
	var scanErr error
	if archiveListParallelVolumes {
		parsed, scanErr = b.readRARVolumesParallel(ctx, vols[:limit], wrap)
	} else {
		parsed, scanErr = b.readRARVolumesSerial(ctx, vols[:limit], wrap)
	}
	if scanErr == nil && len(parsed) < len(vols) {
		scanErr = errArchiveListBudget
	}
	if scanErr == nil {
		for _, v := range parsed {
			if len(v.Files) >= archiveListMaxMembers {
				scanErr = errArchiveListBudget
				break
			}
		}
		if parsed[0].Number > 0 || parsed[len(parsed)-1].MoreVolumes {
			scanErr = archive.ErrMissingVolume
		}
	}
	members, err := archive.ComposeRAR(parsed)
	if err != nil {
		return partialRARMembers(parsed), errors.Join(scanErr, err)
	}
	if scanErr == nil {
		b.keepArchiveScan(vols, parsed)
	}
	out, err := listedMembers(members)
	return out, errors.Join(scanErr, err)
}

// readRARVolumesSerial is the original scan: volume heads are prefetched in
// parallel, but each volume's headers are read one volume after another.
func (b *builder) readRARVolumesSerial(ctx context.Context, vols []*postedFile, wrap func(io.ReaderAt) io.ReaderAt) ([]*archive.RARVolume, error) {
	limit := len(vols)
	// Fetch heads concurrently, but consume them in volume order. A later
	// fetch failure must leave the already parsed prefix available.
	heads := make([]chan error, limit-1)
	for i := range heads {
		heads[i] = make(chan error, 1)
	}
	if len(heads) > 0 {
		headCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = b.parallel(headCtx, len(heads), func(ctx context.Context, i int) error {
				_, err := b.e.segment(ctx, b.rel, vols[i+1], 0, b.prio, b.fo)
				heads[i] <- err
				return nil
			})
		}()
		defer func() {
			cancel()
			<-done
		}()
	}

	parsed := make([]*archive.RARVolume, 0, limit)
	for k := 0; k < limit; k++ {
		if k > 0 {
			select {
			case err := <-heads[k-1]:
				if err != nil {
					return parsed, err
				}
			case <-ctx.Done():
				return parsed, ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			return parsed, err
		}
		v, err := archive.ReadRARVolume(wrap(b.reader(ctx, vols[k])), vols[k].Size(), b.rarOptionsFor(ctx, vols[k], archiveListMaxMembers))
		if err != nil {
			return parsed, err
		}
		parsed = append(parsed, v)
	}
	return parsed, nil
}

// readRARVolumesParallel parses every volume's headers concurrently (bounded by
// OpenParallel) and keeps the longest prefix of volumes that parsed, exactly the
// result of the serial scan: a failed volume k ends the prefix at k.
//
// Header bytes: every volume reads against its own copy of the budget left when
// the scan started, and the bytes it read are then charged to the shared budget
// in volume order. A volume is accepted only while the running total stays
// within that budget. The boundary volume is replayed with the exact
// remaining budget if the serial scanner would have stopped earlier.
//
// Failure: when volume k fails, the volumes after it are cancelled, as the
// serial scan cancelled its head prefetch. A volume's error is recorded in its
// slot and not returned, so a later failure never discards the prefix before it.
func (b *builder) readRARVolumesParallel(ctx context.Context, vols []*postedFile, wrap func(io.ReaderAt) io.ReaderAt) ([]*archive.RARVolume, error) {
	if b.budget == nil || len(vols) == 1 {
		return b.readRARVolumesSerial(ctx, vols, wrap)
	}
	start := b.budget.Load()
	ceiling := min(archiveListParallelCeilingFactor*start, b.rarSpeculativeLeft)
	if ceiling <= 0 {
		return b.readRARVolumesSerial(ctx, vols, wrap)
	}
	var speculative atomic.Int64
	speculative.Store(ceiling)
	var tripped atomic.Bool
	slots := make([]*archive.RARVolume, len(vols))
	used := make([]int64, len(vols))
	scanErrors := make([]error, len(vols))
	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()
	ctxs := make([]context.Context, len(vols))
	cancels := make([]context.CancelFunc, len(vols))
	for k := range vols {
		ctxs[k], cancels[k] = context.WithCancel(attemptCtx)
	}
	defer func() {
		for _, c := range cancels {
			c()
		}
	}()
	trip := func() {
		tripped.Store(true)
		cancelAttempt()
	}
	fail := func(k int) {
		for j := k + 1; j < len(vols); j++ {
			cancels[j]()
		}
	}
	_ = b.parallel(attemptCtx, len(vols), func(_ context.Context, k int) error {
		vctx := ctxs[k]
		if vctx.Err() != nil {
			return nil
		}
		if k > 0 {
			// Learns the volume's size from its first article, as the serial
			// scan's head prefetch does.
			if _, err := b.e.segment(vctx, b.rel, vols[k], 0, b.prio, b.fo); err != nil {
				scanErrors[k] = err
				fail(k)
				return nil
			}
		}
		if vctx.Err() != nil {
			return nil
		}
		var left atomic.Int64
		left.Store(start)
		r := budgetReaderAt{r: b.reader(vctx, vols[k]), remaining: &left, speculative: &speculative, ctx: vctx, trip: trip}
		v, err := archive.ReadRARVolume(r, vols[k].Size(), b.rarOptionsFor(vctx, vols[k], archiveListMaxMembers))
		used[k] = start - left.Load()
		if err != nil {
			scanErrors[k] = err
			fail(k)
			return nil
		}
		slots[k] = v
		return nil
	})
	// b.parallel has returned: every volume goroutine is joined.
	b.rarParallelBytes = ceiling - speculative.Load()
	b.rarSpeculativeLeft -= b.rarParallelBytes
	if tripped.Load() && ctx.Err() == nil {
		b.rarFellBack = true
		return b.readRARVolumesSerial(ctx, vols, wrap)
	}
	parsed := make([]*archive.RARVolume, 0, len(vols))
	for k, v := range slots {
		left := b.budget.Load()
		if used[k] > left && left != start {
			if err := ctx.Err(); err != nil {
				return parsed, err
			}
			// The serial parser would hit its budget at an earlier read.
			// Replay from this volume with the exact remaining budget so
			// both the result and the charge match the serial scan.
			rest, err := b.readRARVolumesSerial(ctx, vols[k:], wrap)
			return append(parsed, rest...), err
		}
		b.budget.Add(-used[k])
		if v == nil {
			return parsed, errors.Join(scanErrors[k], ctx.Err(), errArchiveListIncomplete)
		}
		parsed = append(parsed, v)
	}
	return parsed, nil
}

// keepArchiveScan hands the headers a listing has just parsed to the open path
// (see archive_scan_cache.go), so the first open of a member does not read them
// again. Only a complete, untruncated scan of volumes with exact sizes is kept,
// the same entries rarFullScan stores.
func (b *builder) keepArchiveScan(vols []*postedFile, parsed []*archive.RARVolume) {
	if len(parsed) != len(vols) {
		return
	}
	for _, v := range parsed {
		if v != nil && len(v.Files) >= archiveListMaxMembers {
			return
		}
	}
	sizes := make([]int64, len(vols))
	for k, pf := range vols {
		if !pf.SizeKnown() {
			return
		}
		sizes[k] = pf.Size()
	}
	b.e.storeArchiveScan(archiveScanKey(vols, b.rel.doc.Password()), parsed, sizes)
}

func (b *builder) listConcatRARMembers(ctx context.Context, vols []*postedFile, wrap func(io.ReaderAt) io.ReaderAt) ([]core.ReleaseMember, error) {
	if len(vols) > archiveListMaxRARVols {
		return nil, errArchiveListBudget
	}
	if err := b.heads(ctx, vols); err != nil {
		return nil, err
	}
	av := make([]archive.Volume, len(vols))
	var total int64
	for k, pf := range vols {
		s := pf.Size()
		if s < 0 || s > math.MaxInt64-total {
			return nil, errArchiveListIncomplete
		}
		av[k] = archive.Volume{R: wrap(b.reader(ctx, pf)), Size: s}
		total += s
	}
	v, err := archive.ReadRARVolume(archive.NewMultiReader(av), total, b.rarOptionsFor(ctx, vols[0], archiveListMaxMembers))
	if err != nil {
		return nil, err
	}
	if v.MoreVolumes || v.Number > 0 {
		return partialRARMembers([]*archive.RARVolume{v}), archive.ErrMissingVolume
	}
	if len(v.Files) >= archiveListMaxMembers {
		return partialRARMembers([]*archive.RARVolume{v}), errArchiveListBudget
	}
	members, err := archive.ComposeRAR([]*archive.RARVolume{v})
	if err != nil {
		return partialRARMembers([]*archive.RARVolume{v}), err
	}
	return listedMembers(members)
}

func (b *builder) list7zSetMembers(ctx context.Context, vols []*postedFile, head []byte, wrap func(io.ReaderAt) io.ReaderAt) ([]core.ReleaseMember, error) {
	if len(head) < 32 {
		return nil, errArchiveListIncomplete
	}
	n := len(vols)
	probe := []*postedFile{vols[0]}
	if n > 1 {
		probe = append(probe, vols[n-1])
	}
	if err := b.heads(ctx, probe); err != nil {
		return nil, err
	}
	last := vols[n-1]
	if !last.SizeKnown() {
		slot := last.numSlots() - 1
		ls, err := b.e.segment(ctx, b.rel, last, slot, b.prio, b.fo)
		if err != nil {
			return nil, err
		}
		last.learn(slot, ls.begin, ls.end(), ls.end(), 0)
	}
	want := 32 + int64(binary.LittleEndian.Uint64(head[12:20])) + int64(binary.LittleEndian.Uint64(head[20:28]))
	sizes := make([]int64, n)
	calcTotal := func(allKnown bool) int64 {
		var t int64
		for k := range vols {
			if k == 0 || k == n-1 || allKnown || vols[k].SizeKnown() {
				sizes[k] = vols[k].Size()
			} else {
				sizes[k] = vols[0].Size()
			}
			t += sizes[k]
		}
		return t
	}
	total := calcTotal(false)
	if total != want {
		if len(vols) > archiveListMaxRARVols {
			return nil, errArchiveListBudget
		}
		if err := b.heads(ctx, vols); err != nil {
			return nil, err
		}
		if total = calcTotal(true); total != want {
			return nil, errArchiveListIncomplete
		}
	}
	av := make([]archive.Volume, n)
	for k, pf := range vols {
		pf.setAssumed(sizes[k])
		av[k] = archive.Volume{R: wrap(b.reader(ctx, pf)), Size: sizes[k]}
	}
	members, err := archive.List7zWithPassword(ctx, archive.NewMultiReader(av), total, b.rel.doc.Password())
	if err != nil {
		return nil, err
	}
	return listedMembers(members)
}

func (b *builder) listZIPSetMembers(ctx context.Context, vols []*postedFile, wrap func(io.ReaderAt) io.ReaderAt) ([]core.ReleaseMember, error) {
	if len(vols) > archiveListMaxRARVols {
		return nil, errArchiveListBudget
	}
	if err := b.heads(ctx, vols); err != nil {
		return nil, err
	}
	last := vols[len(vols)-1]
	if !last.SizeKnown() {
		slot := last.numSlots() - 1
		ls, err := b.e.segment(ctx, b.rel, last, slot, b.prio, b.fo)
		if err != nil {
			return nil, err
		}
		last.learn(slot, ls.begin, ls.end(), ls.end(), 0)
	}
	av := make([]archive.Volume, len(vols))
	for k, pf := range vols {
		av[k] = archive.Volume{R: wrap(b.reader(ctx, pf)), Size: pf.Size()}
	}
	entries, err := archive.ReadZIPDirectory(av)
	if err != nil {
		return nil, err
	}
	return listedMembers(archive.ZIPDirectoryMembers(entries))
}

func listedMembers(members []archive.Member) ([]core.ReleaseMember, error) {
	out := make([]core.ReleaseMember, 0, min(len(members), archiveListMaxMembers))
	for idx, m := range archive.FileEntries(members) {
		if idx == archiveListMaxMembers {
			return out, errArchiveListBudget
		}
		out = append(out, core.ReleaseMember{
			Index:  idx,
			Path:   m.Name,
			Size:   m.Size,
			Stored: m.Stored,
		})
	}
	return out, nil
}

func partialRARMembers(vols []*archive.RARVolume) []core.ReleaseMember {
	seen := make(map[string]bool)
	var out []core.ReleaseMember
	idx := 0
	for _, v := range vols {
		for _, f := range v.Files {
			if f.Dir || f.Name == "" || seen[f.Name] {
				continue
			}
			seen[f.Name] = true
			out = append(out, core.ReleaseMember{
				Index:  idx,
				Path:   f.Name,
				Size:   f.UnpackedSize,
				Stored: f.Stored,
			})
			idx++
			if len(out) >= archiveListMaxMembers {
				return out
			}
		}
	}
	return out
}

func cloneArchiveSets(in map[int]ArchiveSetResult) map[int]ArchiveSetResult {
	out := make(map[int]ArchiveSetResult, len(in))
	for i, set := range in {
		set.Members = append([]core.ReleaseMember(nil), set.Members...)
		out[i] = set
	}
	return out
}

func completeArchiveSets(sets map[int]ArchiveSetResult) bool {
	for _, set := range sets {
		if set.Err != nil {
			return false
		}
	}
	return true
}
