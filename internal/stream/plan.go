package stream

import (
	"context"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/core"
)

type planKind string

const (
	kindPlain      planKind = "plain"
	kindRAR        planKind = "rar"
	kind7z         planKind = "7z"
	kindZIP        planKind = "zip"
	kindSplit      planKind = "split"
	kindArchiveRaw planKind = "archive-raw"
)

// volInfo is what the layout knows (or assumes) about one volume.
type volInfo struct {
	size     int64 // decoded size of the posted file
	dataOff  int64 // RAR/split/plain: where the video's bytes start in the volume
	dataSize int64 // ... and how many there are
}

// extent maps [inner, inner+size) of the video onto volume vol at off.
type extent struct {
	inner, size int64
	vol         int
	off         int64
}

// layout is an immutable snapshot of the video → volume mapping.
type layout struct {
	version int
	size    int64
	ext     []extent
}

// piece is one contiguous run of a read inside a single volume.
type piece struct {
	vol    int
	off    int64 // offset in the volume
	n      int64
	bufOff int64 // offset in the caller's buffer
}

// pieces splits [off, off+n) into per-volume runs.
func (l *layout) pieces(off, n int64) []piece {
	return l.piecesUpTo(off, n, len(l.ext))
}

// piecesUpTo returns at most limit pieces; callers check the bytes covered.
func (l *layout) piecesUpTo(off, n int64, limit int) []piece {
	if off < 0 || off >= l.size || n <= 0 {
		return nil
	}
	if n > l.size-off {
		n = l.size - off
	}
	i := sort.Search(len(l.ext), func(i int) bool { return l.ext[i].inner+l.ext[i].size > off })
	var out []piece
	var done int64
	for ; i < len(l.ext) && done < n && len(out) < limit; i++ {
		x := l.ext[i]
		start := off + done
		if start < x.inner {
			break // hole: cannot happen for a valid layout
		}
		within := start - x.inner
		take := x.size - within
		if take > n-done {
			take = n - done
		}
		if take <= 0 {
			continue
		}
		out = append(out, piece{vol: x.vol, off: x.off + within, n: take, bufOff: done})
		done += take
	}
	return out
}

// plan is the resolved main video of a release.
type plan struct {
	report   sync.Once
	restored bool
	siblings []*plan
	disc     *disc // selected image and its cached analysis, when available
	kind     planKind
	name     string
	size     int64
	// authoredDuration is the exact main-feature length from DVD IFO or
	// Blu-ray MPLS metadata. MPEG program/transport streams frequently do not
	// publish a container duration even though their track table is valid.
	authoredDuration time.Duration
	vols             []*postedFile
	rel              *release

	// RAR: the member name every continuation header must carry, and
	// whether volumes use RAR5 headers.
	member string
	// 7z: the member's extents in the concatenated archive.
	concatExt []archive.Extent

	// Non-video release planning metadata.
	rawNonVideo    bool   // skip video-only assumptions (ISO expansion, vault layout)
	resolvedMember bool   // archive member already resolved by stream.Engine
	archiveFormat  string // kindArchiveRaw: "rar", "7z", or "zip"
	archiveConcat  bool   // kindArchiveRaw: vols are byte-split pieces of one stream
	shiftedOffsets bool   // volumes address non-zero yEnc offsets (skip vault head cache)

	// Encrypted plans use verified ciphertext extents, plus a plaintext layout
	// for scheduling. Keys exist only in this bounded, in-memory release plan.
	encrypted    *archive.Member
	cipherLayout *layout

	mu       sync.Mutex
	lay      *layout
	info     []volInfo
	verified []bool
	pending  map[int]chan struct{}
	exactErr error
	exact    chan struct{} // non-nil while an exact rebuild runs
	// Parsed headers from an interrupted exact scan. They describe volumes,
	// but cannot verify byte positions until the full layout adds up.
	exactInspected []*volInfo

	// A uniform RAR's file offsets are confirmed from either end. Knowing
	// one volume's header alone does not prove its position in the member.
	uniformRAR bool
	rarFormat  archive.Format
	rarHead    int  // exclusive verified prefix, under mu
	rarTail    int  // inclusive verified suffix, under mu
	rarGap     bool // the initial layout contains an unresolved middle

	// clips, for a Blu-ray main feature of several clips, is where each clip's
	// bytes end and how far its timestamps are from a continuous timeline.
	clips []clipBoundary
	spans []clipSpan // clips as byte ranges, built with the plan
	// sub, for a feature from an encrypted disc image, is where each stretch is
	// read from: the image's own plan, which decrypts it.
	sub []subRange

	// PAR2 verification verdict of the first volume (see verifyPar2).
	par2Done bool
	par2Err  error
	// invalidateLayout drops a persistent RAR listing if a demanded byte read
	// proves its stored offsets stale. It is nil for freshly parsed layouts.
	invalidateLayout func()
}

func newPlan(rel *release, kind planKind, name string, size int64, vols []*postedFile, info []volInfo, verified []bool) *plan {
	return &plan{rel: rel, kind: kind, name: name, size: size, vols: vols, info: info, verified: verified, pending: map[int]chan struct{}{}}
}

// init builds the first layout; it fails if the volume model does not add
// up to the video size.
func (p *plan) init() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, err := p.buildLocked(1)
	if err != nil {
		return err
	}
	p.lay = l
	return nil
}

func (p *plan) layout() *layout {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lay
}

func (p *plan) isVerified(vol int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.uniformRAR {
		return vol < p.rarHead || vol >= p.rarTail
	}
	return p.verified[vol]
}

// extendRARAnchors runs before publication or under mu.
func (p *plan) extendRARAnchors() {
	for p.rarHead < len(p.verified) && p.verified[p.rarHead] {
		p.rarHead++
	}
	for p.rarTail > p.rarHead && p.verified[p.rarTail-1] {
		p.rarTail--
	}
}

// initRARAnchors installs a layout whose middle piece is a marker for
// unresolved bytes. Only confirmed head and tail extents can satisfy reads.
func (p *plan) initRARAnchors() bool {
	last := len(p.info) - 1
	if last <= 2 {
		return false
	}
	lay := &layout{size: p.size, version: 1}
	appendKnown := func(k int, start, available int64) bool {
		v := p.info[k]
		if v.dataOff < 0 || v.dataSize <= 0 || v.dataSize > available || v.dataOff > v.size || v.dataSize > v.size-v.dataOff {
			return false
		}
		lay.ext = append(lay.ext, extent{inner: start, size: v.dataSize, vol: k, off: v.dataOff})
		return true
	}
	if !appendKnown(0, 0, p.size) || !appendKnown(1, p.info[0].dataSize, p.size-p.info[0].dataSize) {
		return false
	}
	headEnd := p.info[0].dataSize + p.info[1].dataSize
	if p.info[last].dataSize <= 0 || p.info[last].dataSize >= p.size-headEnd {
		return false
	}
	tailStart := p.size - p.info[last].dataSize
	lay.ext = append(lay.ext, extent{inner: headEnd, size: tailStart - headEnd, vol: 2})
	if !appendKnown(last, tailStart, p.size-headEnd) {
		return false
	}
	p.rarGap, p.lay = true, lay
	return true
}

func (p *plan) hasRARGap() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rarGap
}

// beforeRARGap clips [from, to) to the reachable prefix. A range entirely
// in the verified tail can still be fetched.
func (p *plan) beforeRARGap(from, to int64) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.rarGap {
		return to
	}
	// initRARAnchors places the gap immediately before the tail extent.
	gap := p.lay.ext[len(p.lay.ext)-2]
	if from >= gap.inner+gap.size {
		return to
	}
	return min(to, max(from, gap.inner))
}

func (p *plan) buildLocked(version int) (*layout, error) {
	if p.encrypted != nil {
		return p.encryptedLayout(version)
	}
	if p.size < 0 || len(p.info) != len(p.vols) || len(p.verified) != len(p.vols) {
		return nil, fmt.Errorf("stream: inconsistent archive layout: %w", ErrCorrupt)
	}
	for k, vi := range p.info {
		if vi.size < 0 || vi.dataSize < 0 {
			return nil, fmt.Errorf("stream: volume %d has a negative size: %w", k, ErrCorrupt)
		}
		if !p.verified[k] || !p.vols[k].SizeKnown() {
			p.vols[k].setAssumed(vi.size)
		}
	}
	l := &layout{version: version, size: p.size}
	switch p.kind {
	case kind7z, kindZIP:
		starts := make([]int64, len(p.info)+1)
		for k, vi := range p.info {
			if vi.size > math.MaxInt64-starts[k] {
				return nil, fmt.Errorf("stream: concatenated archive size overflows: %w", ErrCorrupt)
			}
			starts[k+1] = starts[k] + vi.size
		}
		var inner int64
		for _, x := range p.concatExt {
			total := starts[len(p.info)]
			if x.Volume != 0 || x.Offset < 0 || x.Size < 0 || x.Offset > total || x.Size > total-x.Offset || x.Size > p.size-inner {
				return nil, fmt.Errorf("stream: invalid concatenated archive extent: %w", ErrCorrupt)
			}
			off, rem := x.Offset, x.Size
			k := sort.Search(len(p.info), func(k int) bool { return starts[k+1] > off })
			for rem > 0 {
				if k >= len(p.info) {
					return nil, fmt.Errorf("stream: %s member extends past the last volume: %w", p.kind, ErrCorrupt)
				}
				take := starts[k+1] - off
				if take > rem {
					take = rem
				}
				l.ext = append(l.ext, extent{inner: inner, size: take, vol: k, off: off - starts[k]})
				inner += take
				off += take
				rem -= take
				k++
			}
		}
		if inner != p.size {
			return nil, fmt.Errorf("stream: %s extents cover %d of %d bytes: %w", p.kind, inner, p.size, ErrCorrupt)
		}
	default:
		var inner int64
		for k, vi := range p.info {
			if vi.dataSize <= 0 {
				continue
			}
			if vi.dataOff < 0 || vi.dataOff > vi.size || vi.dataSize > vi.size-vi.dataOff || vi.dataSize > p.size-inner {
				return nil, fmt.Errorf("stream: volume %d data [%d,+%d) exceeds its size %d: %w", k, vi.dataOff, vi.dataSize, vi.size, ErrCorrupt)
			}
			l.ext = append(l.ext, extent{inner: inner, size: vi.dataSize, vol: k, off: vi.dataOff})
			inner += vi.dataSize
		}
		if inner != p.size {
			return nil, fmt.Errorf("stream: volumes hold %d of %d bytes: %w", inner, p.size, ErrCorrupt)
		}
	}
	return l, nil
}

// verifier performs a volume check with a given priority and cache id.
type verifier struct {
	e    *Engine
	prio core.Priority
	fo   fetchOpts
}

// ensure verifies every listed volume. It returns once each is verified
// (possibly after an exact rebuild changed the layout).
func (p *plan) ensure(ctx context.Context, v verifier, vols []int) error {
	for _, k := range vols {
		if !p.uniformRAR {
			if err := p.ensureOne(ctx, v, k); err != nil {
				return err
			}
			continue
		}
		p.mu.Lock()
		head, tail, gap := p.rarHead, p.rarTail, p.rarGap
		p.mu.Unlock()
		if k < head || k >= tail {
			continue
		}
		if gap {
			return p.rebuildExact(ctx, v)
		}
		// Confirm the shortest chain that fixes the requested volume's
		// position. Sequential reads normally need just one new header.
		from, to := head, k+1
		if tail-k < to-from {
			from, to = k, tail
		}
		if err := (&builder{e: v.e}).parallel(ctx, to-from, func(ctx context.Context, i int) error {
			return p.ensureOne(ctx, v, from+i)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (p *plan) ensureOne(ctx context.Context, v verifier, k int) error {
	for {
		p.mu.Lock()
		if p.verified[k] {
			p.mu.Unlock()
			return nil
		}
		if p.exactErr != nil {
			err := p.exactErr
			p.mu.Unlock()
			return err
		}
		if ch := p.exact; ch != nil {
			p.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if ch, ok := p.pending[k]; ok {
			p.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		ch := make(chan struct{})
		p.pending[k] = ch
		p.mu.Unlock()

		actual, err := p.inspect(ctx, v, k)
		p.mu.Lock()
		delete(p.pending, k)
		close(ch)
		if err != nil {
			p.mu.Unlock()
			return err
		}
		if p.verified[k] {
			// An exact rebuild finished meanwhile.
			p.mu.Unlock()
			return nil
		}
		if actual == p.info[k] {
			p.verified[k] = true
			if p.uniformRAR {
				p.extendRARAnchors()
			}
			p.mu.Unlock()
			return nil
		}
		if ch := p.exact; ch != nil {
			// A rebuild is already running; it will settle this volume.
			p.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		// A concurrent verifier can replace info as soon as we unlock.
		// Snapshot the diagnostic value under the same lock as the comparison.
		assumed := p.info[k]
		p.mu.Unlock()
		v.e.log.Warn("archive volume layout differs from the uniform assumption; rebuilding from every volume",
			"name", p.name, "volume", k, "assumed", fmt.Sprintf("%+v", assumed), "actual", fmt.Sprintf("%+v", actual))
		if err := p.rebuildExact(ctx, v); err != nil {
			return err
		}
	}
}

// inspect reads volume k's real parameters.
func (p *plan) inspect(ctx context.Context, v verifier, k int) (volInfo, error) {
	pf := p.vols[k]
	b := &builder{e: v.e, rel: p.rel, prio: v.prio, fo: v.fo}
	if _, err := v.e.segment(ctx, p.rel, pf, 0, v.prio, v.fo); err != nil {
		return volInfo{}, err
	}
	size := pf.Size()
	switch p.kind {
	case kindRAR:
		vol, err := archive.ReadRARVolume(b.reader(ctx, pf), size, b.rarOptionsFor(ctx, pf, 1))
		if err != nil {
			return volInfo{}, fmt.Errorf("stream: rar volume %d (%s): %w", k+1, pf.Name(), err)
		}
		if len(vol.Files) == 0 {
			return volInfo{}, fmt.Errorf("stream: rar volume %d (%s) has no file header: %w", k+1, pf.Name(), ErrCorrupt)
		}
		if (k == 0 && rarVolumeIsContinuation(vol)) || (k > 0 && rarVolumeClaimsFirst(vol)) || (vol.Number >= 0 && vol.Number != k) {
			return volInfo{}, fmt.Errorf("stream: rar volume %d (%s) has unexpected volume number %d: %w", k+1, pf.Name(), vol.Number, errArchivePartsOutOfOrder)
		}
		f := vol.Files[0]
		if f.Name != p.member || (k > 0 && !f.SplitBefore) {
			return volInfo{}, fmt.Errorf("stream: rar volume %d (%s) starts with %q, not a continuation of %q: %w", k+1, pf.Name(), f.Name, p.member, ErrCorrupt)
		}
		if p.uniformRAR && ((p.rarFormat != 0 && vol.Format != p.rarFormat) || f.SplitAfter != (k+1 < len(p.vols)) || f.Encrypted || f.NonRegular) {
			return volInfo{}, fmt.Errorf("stream: rar volume %d (%s) has an invalid continuation: %w", k+1, pf.Name(), ErrCorrupt)
		}
		m := rarMember(vol.Format, &f)
		if err := m.Streamable(); err != nil {
			return volInfo{}, fmt.Errorf("stream: rar volume %d (%s): %w", k+1, pf.Name(), err)
		}
		return volInfo{size: rarVolSize(pf, f.DataOffset, f.PackedSize), dataOff: f.DataOffset, dataSize: f.PackedSize}, nil
	case kind7z, kindZIP:
		return volInfo{size: size}, nil
	default:
		return volInfo{size: size, dataOff: 0, dataSize: size}, nil
	}
}

// rebuildExact inspects every volume and rebuilds the layout from facts.
func (p *plan) rebuildExact(ctx context.Context, v verifier) error {
	for {
		p.mu.Lock()
		if p.exactErr != nil {
			err := p.exactErr
			p.mu.Unlock()
			return err
		}
		if p.rarGap && v.prio != core.PriorityLive {
			p.mu.Unlock()
			return core.ErrSourceUnavailable
		}
		allVerified := true
		for _, ok := range p.verified {
			if !ok {
				allVerified = false
				break
			}
		}
		if allVerified {
			// Every header is already read. A plan whose first layout failed
			// has none to serve from: build it from those facts or reject.
			if p.lay == nil {
				l, err := p.buildLocked(1)
				if err != nil {
					p.exactErr = err
					p.mu.Unlock()
					return err
				}
				p.lay = l
			}
			p.mu.Unlock()
			return nil
		}
		if ch := p.exact; ch != nil {
			p.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		ch := make(chan struct{})
		p.exact = ch
		infos := append([]volInfo(nil), p.info...)
		verified := append([]bool(nil), p.verified...)
		inspected := p.exactInspected
		if inspected == nil {
			inspected = make([]*volInfo, len(p.vols))
		}
		p.mu.Unlock()

		b := &builder{e: v.e, rel: p.rel, prio: v.prio, fo: v.fo}
		err := b.parallel(ctx, len(p.vols), func(ctx context.Context, k int) error {
			if inspected[k] != nil || verified[k] {
				return nil
			}
			vi, err := p.inspect(ctx, v, k)
			if err != nil {
				return err
			}
			inspected[k] = &vi
			return nil
		})

		p.mu.Lock()
		finish := func() {
			p.exact = nil
			close(ch)
			p.mu.Unlock()
		}
		if err != nil {
			if IsRejection(err) && ctx.Err() == nil {
				p.exactErr = err
				p.exactInspected = nil
			} else {
				p.exactInspected = inspected
			}
			finish()
			return err
		}
		p.exactInspected = nil
		for k, vi := range inspected {
			if vi != nil {
				infos[k] = *vi
			}
		}
		p.info = infos
		version := 1
		if p.lay != nil {
			version = p.lay.version + 1
		}
		l, err := p.buildLocked(version)
		if err != nil {
			p.exactErr = err
			finish()
			return err
		}
		for k := range p.verified {
			p.verified[k] = true
		}
		p.rarGap = false
		if p.uniformRAR {
			p.extendRARAnchors()
		}
		p.lay = l
		finish()
		return nil
	}
}

// clipBoundary is one clip of a concatenated Blu-ray main feature.
type clipBoundary struct {
	byteLen  int64 // the clip's size in the played file
	delta90k int64 // added to its PTS/DTS/PCR (90 kHz) for a continuous timeline
}
