package playback

// Container metadata is untrusted. Indexing reads only bounded headers/tables;
// media payloads are skipped by offset and malformed/unsupported files retain
// the duration-based TimeMap fallback.
import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/container/ebml"
	"github.com/braedonsaunders/ether/internal/core"
)

// maxInlineMoov bounds whole-moov reads; larger moovs switch to selective
// video-track table reads so multi-track audio sample tables are skipped.
const maxInlineMoov = 8 << 20

// indexBudget bounds total metadata bytes read while building a container seek
// index, sized so feature-length 4K MP4 video sample tables (stsz/co64/ctts/
// stsc/stts/stss) fit cleanly without truncating.
const indexBudget = 24 << 20
const maxIndexEntries = 1000000

var errIndex = errors.New("playback: unsupported or invalid container index")

type indexReader struct {
	ctx  context.Context
	src  io.ReaderAt
	size int64
	left int
	head []byte
}

func (r *indexReader) read(off int64, n int) ([]byte, error) {
	if r.ctx.Err() != nil {
		return nil, r.ctx.Err()
	}
	if off < 0 || n < 0 || off > r.size-int64(n) {
		return nil, errIndex
	}
	if off+int64(n) <= int64(len(r.head)) {
		return r.head[off : off+int64(n)], nil
	}
	if n > r.left {
		return nil, fmt.Errorf("%w: budget exhausted (need %d, left %d)", errIndex, n, r.left)
	}
	r.left -= n
	b := make([]byte, n)
	var got int
	var err error
	if cr, ok := r.src.(core.MetadataReaderAt); ok {
		got, err = cr.ReadMetadataAtContext(r.ctx, b, off)
	} else if cr, ok := r.src.(core.ContextReaderAt); ok {
		got, err = cr.ReadAtContext(r.ctx, b, off)
	} else {
		got, err = r.src.ReadAt(b, off)
	}
	if got == n && errors.Is(err, io.EOF) {
		err = nil
	}
	if err == nil && got != n {
		err = io.ErrUnexpectedEOF
	}
	return b, err
}
func containerIndex(ctx context.Context, src io.ReaderAt, size int64) []IndexPoint {
	pts, _ := containerIndexWithSource(ctx, src, size)
	return pts
}

func containerIndexWithSource(ctx context.Context, src io.ReaderAt, size int64) ([]IndexPoint, core.KeyframeIndexSource) {
	pts, source, _ := containerIndexWithSourceErr(ctx, src, size)
	return pts, source
}

func containerIndexWithSourceErr(ctx context.Context, src io.ReaderAt, size int64) ([]IndexPoint, core.KeyframeIndexSource, error) {
	r := &indexReader{ctx: ctx, src: src, size: size, left: indexBudget}
	b, err := r.read(0, 4)
	if err != nil {
		return nil, "", err
	}
	var pts []IndexPoint
	var source core.KeyframeIndexSource
	if binary.BigEndian.Uint32(b) == 0x1a45dfa3 {
		// Keep the startup header batch on larger files. When the entire
		// file would fit in the batch, walk the headers so a SeekHead can
		// jump to Cues without reading all the intervening clusters.
		const headBytes = 16 << 10
		if size > headBytes {
			if head, err := r.read(0, headBytes); err == nil {
				r.head = head
			}
		}
		pts, err = r.matroska()
		if len(pts) > 0 {
			source = core.KeyframeIndexMKVCues
		}
	} else {
		pts, source, err = r.mp4()
	}
	return normalizeContainerIndex(pts, source, size, err)
}

func normalizeContainerIndex(pts []IndexPoint, source core.KeyframeIndexSource, size int64, err error) ([]IndexPoint, core.KeyframeIndexSource, error) {
	rawLen := len(pts)
	sort.Slice(pts, func(i, j int) bool {
		if pts[i].Offset == pts[j].Offset {
			return pts[i].Time < pts[j].Time
		}
		return pts[i].Offset < pts[j].Offset
	})
	out := pts[:0]
	for _, p := range pts {
		if p.Offset < 0 || p.Offset >= size || p.Time < 0 {
			continue
		}
		if len(out) > 0 && (p.Offset <= out[len(out)-1].Offset || p.Time < out[len(out)-1].Time) {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		if err == nil {
			err = errIndex
		}
		return nil, "", err
	}
	// Any dropped, duplicate, or out-of-order sync sample invalidates exact
	// per-keyframe stss provenance.
	if source == core.KeyframeIndexMP4STSS && len(out) != rawLen {
		source = ""
	}
	return out, source, nil
}

type atom struct {
	kind string
	data []byte
}

func atoms(b []byte) ([]atom, error) {
	var out []atom
	for len(b) > 0 {
		if len(b) < 8 {
			return nil, errIndex
		}
		n := uint64(binary.BigEndian.Uint32(b))
		h := 8
		if n == 1 {
			if len(b) < 16 {
				return nil, errIndex
			}
			n = binary.BigEndian.Uint64(b[8:])
			h = 16
		}
		if n == 0 {
			n = uint64(len(b))
		}
		if n < uint64(h) || n > uint64(len(b)) {
			return nil, errIndex
		}
		out = append(out, atom{string(b[4:8]), b[h:int(n)]})
		b = b[int(n):]
		if len(out) > maxIndexEntries {
			return nil, errIndex
		}
	}
	return out, nil
}
func child(b []byte, k string) []byte {
	as, e := atoms(b)
	if e != nil {
		return nil
	}
	for _, a := range as {
		if a.kind == k {
			return a.data
		}
	}
	return nil
}

type mp4Range struct{ start, end int64 }

func (r *indexReader) mp4BoxHeader(off, end int64) (string, int64, int64, error) {
	h, e := r.read(off, 8)
	if e != nil {
		return "", 0, 0, e
	}
	size := int64(binary.BigEndian.Uint32(h))
	head := int64(8)
	if size == 1 {
		x, e := r.read(off+8, 8)
		if e != nil {
			return "", 0, 0, e
		}
		u := binary.BigEndian.Uint64(x)
		if u > uint64(end-off) {
			return "", 0, 0, errIndex
		}
		size = int64(u)
		head = 16
	}
	if size == 0 {
		size = end - off
	}
	if size < head || size > end-off {
		return "", 0, 0, errIndex
	}
	return string(h[4:8]), size, head, nil
}

func (r *indexReader) mp4() ([]IndexPoint, core.KeyframeIndexSource, error) {
	var sidxPts []IndexPoint // fragmented MP4 fallback (sidx)
	for off, n := int64(0), 0; off < r.size && n < 1024; n++ {
		kind, size, head, e := r.mp4BoxHeader(off, r.size)
		if e != nil {
			return nil, "", e
		}
		if kind == "moov" {
			if size-head <= maxInlineMoov && size-head <= int64(r.left) {
				b, e := r.read(off+head, int(size-head))
				if e != nil {
					return nil, "", e
				}
				p, source, e := mp4MoovIndex(b, r.size)
				if e != nil || len(p) > 0 {
					return p, source, e
				}
			} else {
				p, exactSTSS, e := r.mp4LargeMoov(off+head, off+size)
				if e == nil && len(p) > 0 {
					if exactSTSS {
						return p, core.KeyframeIndexMP4STSS, nil
					}
					return p, "", nil
				}
				if e != nil && !errors.Is(e, errIndex) {
					return nil, "", e
				}
			}
			// No usable sync-sample table (fragmented MP4 keeps empty
			// sample tables): keep scanning for an sidx.
		}
		if kind == "sidx" && sidxPts == nil && size-head <= 1<<20 {
			b, e := r.read(off+head, int(size-head))
			if e != nil {
				return nil, "", e
			}
			sidxPts, _ = parseSidx(b, off+size, r.size)
		}
		off += size
	}
	if len(sidxPts) > 0 {
		return sidxPts, core.KeyframeIndexMP4SIDX, nil
	}
	return nil, "", errIndex
}

func mp4MoovIndex(b []byte, size int64) ([]IndexPoint, core.KeyframeIndexSource, error) {
	as, e := atoms(b)
	if e != nil {
		return nil, "", e
	}
	hasMvex := child(b, "mvex") != nil
	scale := mp4Scale(child(b, "mvhd"))
	var fallbackPts []IndexPoint
	var fallbackExact bool
	for _, a := range as {
		if a.kind == "trak" {
			if p, exactSTSS, e := mp4Track(a.data, size, scale); e == nil && len(p) > 0 {
				if len(p) == 1 && !exactSTSS && len(fallbackPts) == 0 {
					fallbackPts, fallbackExact = p, exactSTSS
					continue
				}
				if !hasMvex && exactSTSS {
					return p, core.KeyframeIndexMP4STSS, nil
				}
				return p, "", nil
			}
		}
	}
	if len(fallbackPts) > 0 {
		if !hasMvex && fallbackExact {
			return fallbackPts, core.KeyframeIndexMP4STSS, nil
		}
		return fallbackPts, "", nil
	}
	return nil, "", nil
}

// mp4LargeMoov indexes MP4s whose full moov exceeds indexBudget (common on
// feature-length 4K remuxes with TrueHD or multi-track audio sample tables).
// It walks box headers, skips non-video tracks without reading their sample
// tables, and reads only the video track's sync-index boxes within indexBudget.
func (r *indexReader) mp4LargeMoov(start, end int64) ([]IndexPoint, bool, error) {
	var mvhdRange mp4Range
	var traks []mp4Range
	hasMvex := false
	for off, n := start, 0; off < end && n < 1024; n++ {
		kind, size, head, e := r.mp4BoxHeader(off, end)
		if e != nil {
			return nil, false, e
		}
		switch kind {
		case "mvex":
			hasMvex = true
		case "mvhd":
			if mvhdRange.end == 0 && size-head <= 1024 {
				mvhdRange = mp4Range{off + head, off + size}
			}
		case "trak":
			traks = append(traks, mp4Range{off + head, off + size})
		}
		off += size
	}
	var movieScale uint32
	if mvhdRange.end > mvhdRange.start {
		b, e := r.read(mvhdRange.start, int(mvhdRange.end-mvhdRange.start))
		if e != nil {
			return nil, false, e
		}
		movieScale = mp4Scale(b)
	}
	var fallbackPts []IndexPoint
	var fallbackExact bool
	var lastErr error
	for _, tr := range traks {
		p, exactSTSS, e := r.mp4VideoTrack(tr.start, tr.end, movieScale)
		if e == nil && len(p) > 0 {
			if len(p) == 1 && !exactSTSS && len(fallbackPts) == 0 {
				fallbackPts, fallbackExact = p, exactSTSS
				continue
			}
			return p, !hasMvex && exactSTSS, nil
		}
		if e != nil {
			if !errors.Is(e, errIndex) {
				return nil, false, e
			}
			lastErr = e
		}
	}
	if len(fallbackPts) > 0 {
		return fallbackPts, !hasMvex && fallbackExact, nil
	}
	if lastErr != nil {
		return nil, false, lastErr
	}
	return nil, false, errIndex
}

func (r *indexReader) mp4VideoTrack(start, end int64, movieScale uint32) ([]IndexPoint, bool, error) {
	var edtsRange, mdiaRange mp4Range
	for off, n := start, 0; off < end && n < 128; n++ {
		kind, size, head, e := r.mp4BoxHeader(off, end)
		if e != nil {
			return nil, false, e
		}
		switch kind {
		case "edts":
			if edtsRange.end == 0 {
				edtsRange = mp4Range{off + head, off + size}
			}
		case "mdia":
			if mdiaRange.end == 0 {
				mdiaRange = mp4Range{off + head, off + size}
			}
		}
		off += size
	}
	if mdiaRange.end <= mdiaRange.start {
		return nil, false, errIndex
	}
	var hdlrRange, mdhdRange, minfRange mp4Range
	for off, n := mdiaRange.start, 0; off < mdiaRange.end && n < 128; n++ {
		kind, size, head, e := r.mp4BoxHeader(off, mdiaRange.end)
		if e != nil {
			return nil, false, e
		}
		switch kind {
		case "hdlr":
			if hdlrRange.end == 0 {
				hdlrRange = mp4Range{off + head, off + size}
			}
		case "mdhd":
			if mdhdRange.end == 0 {
				mdhdRange = mp4Range{off + head, off + size}
			}
		case "minf":
			if minfRange.end == 0 {
				minfRange = mp4Range{off + head, off + size}
			}
		}
		off += size
	}
	if hdlrRange.end <= hdlrRange.start || hdlrRange.end-hdlrRange.start > 4096 {
		return nil, false, errIndex
	}
	hdlr, e := r.read(hdlrRange.start, int(hdlrRange.end-hdlrRange.start))
	if e != nil {
		return nil, false, e
	}
	if len(hdlr) < 12 || string(hdlr[8:12]) != "vide" {
		return nil, false, errIndex
	}
	if mdhdRange.end <= mdhdRange.start || mdhdRange.end-mdhdRange.start > 1024 || minfRange.end <= minfRange.start {
		return nil, false, errIndex
	}
	var t mp4SampleTables
	t.mdhd, e = r.read(mdhdRange.start, int(mdhdRange.end-mdhdRange.start))
	if e != nil {
		return nil, false, e
	}
	if edtsRange.end > edtsRange.start {
		if edtsRange.end-edtsRange.start > 4096 {
			return nil, false, errIndex
		}
		edts, e := r.read(edtsRange.start, int(edtsRange.end-edtsRange.start))
		if e != nil {
			return nil, false, e
		}
		t.elst = child(edts, "elst")
	}
	var stblRange mp4Range
	for off, n := minfRange.start, 0; off < minfRange.end && n < 128; n++ {
		kind, size, head, e := r.mp4BoxHeader(off, minfRange.end)
		if e != nil {
			return nil, false, e
		}
		if kind == "stbl" && stblRange.end == 0 {
			stblRange = mp4Range{off + head, off + size}
			break
		}
		off += size
	}
	if stblRange.end <= stblRange.start {
		return nil, false, errIndex
	}
	for off, n := stblRange.start, 0; off < stblRange.end && n < 128; n++ {
		kind, size, head, e := r.mp4BoxHeader(off, stblRange.end)
		if e != nil {
			return nil, false, e
		}
		var dst *[]byte
		switch kind {
		case "stsz":
			dst = &t.stsz
		case "stco":
			dst = &t.stco
		case "co64":
			dst = &t.co64
		case "stsc":
			dst = &t.stsc
		case "stts":
			dst = &t.stts
		case "ctts":
			dst = &t.ctts
		case "stss":
			dst = &t.stss
		}
		if dst != nil && *dst == nil {
			if size-head > int64(r.left) {
				return nil, false, fmt.Errorf("%w: mp4 %s exceeds budget (%d > %d)", errIndex, kind, size-head, r.left)
			}
			b, e := r.read(off+head, int(size-head))
			if e != nil {
				return nil, false, e
			}
			*dst = b
		}
		off += size
	}
	return mp4TrackTables(t, r.size, movieScale)
}

// parseSidx turns a Segment Index Box into points at each referenced
// sub-segment: first_offset counts from the first byte after the sidx
// box (base), times accumulate sub-segment durations over the timescale.
func parseSidx(b []byte, base, fileSize int64) ([]IndexPoint, error) {
	if len(b) < 12 {
		return nil, errIndex
	}
	version := b[0]
	timescale := u32(b, 8)
	if timescale == 0 {
		return nil, errIndex
	}
	var ept, first uint64
	pos := 12
	if version == 0 {
		if len(b) < pos+12 {
			return nil, errIndex
		}
		ept = uint64(u32(b, pos))
		first = uint64(u32(b, pos+4))
		pos += 8
	} else if version == 1 {
		if len(b) < pos+20 {
			return nil, errIndex
		}
		ept = binary.BigEndian.Uint64(b[pos:])
		first = binary.BigEndian.Uint64(b[pos+8:])
		pos += 16
	} else {
		return nil, errIndex
	}
	count := int(binary.BigEndian.Uint16(b[pos+2:]))
	pos += 4
	if count == 0 || count > maxIndexEntries || pos+count*12 > len(b) {
		return nil, errIndex
	}
	off := base + int64(first)
	stamp := ept
	var pts []IndexPoint
	for i := 0; i < count; i++ {
		ref := b[pos+i*12:]
		size := u32(ref, 0) & 0x7fffffff
		dur := u32(ref, 4)
		if off < 0 || off >= fileSize {
			return nil, errIndex
		}
		seconds := float64(stamp) / float64(timescale)
		if seconds < float64((time.Duration(1<<63-1))/time.Second) {
			pts = append(pts, IndexPoint{Offset: off, Time: time.Duration(seconds * float64(time.Second))})
		}
		off += int64(size)
		stamp += uint64(dur)
	}
	return pts, nil
}
func u32(b []byte, off int) uint32 { return binary.BigEndian.Uint32(b[off : off+4]) }
func table(b []byte, width int) (int, error) {
	if len(b) < 8 {
		return 0, errIndex
	}
	n := uint64(u32(b, 4))
	if n > maxIndexEntries || n*uint64(width) > uint64(len(b)-8) {
		return 0, errIndex
	}
	return int(n), nil
}

// Edit lists shift composition time into the presentation timeline. Complex
// cuts/rate changes are left to the fallback rather than inventing offsets.
func mp4Scale(b []byte) uint32 {
	if len(b) < 16 {
		return 0
	}
	off := 12
	if b[0] == 1 {
		off = 20
	}
	if len(b) < off+4 {
		return 0
	}
	return u32(b, off)
}
func mp4EditOffset(trak []byte, scale, movieScale uint32) (float64, error) {
	offset, _, _, err := mp4EditOffsetFromElst(child(child(trak, "edts"), "elst"), scale, movieScale)
	return offset, err
}
func mp4EditOffsetFromElst(b []byte, scale, movieScale uint32) (float64, int64, bool, error) {
	if b == nil {
		return 0, 0, false, nil
	}
	if len(b) < 8 || b[0] > 1 {
		return 0, 0, false, errIndex
	}
	width := 12
	if b[0] == 1 {
		width = 20
	}
	n, e := table(b, width)
	if e != nil || n > 8 {
		return 0, 0, false, errIndex
	}
	var delay float64
	found := false
	var offset float64
	var mediaStart int64
	for i := 0; i < n; i++ {
		v := b[8+i*width:]
		var duration uint64
		var media int64
		rate := 8
		if b[0] == 1 {
			duration = binary.BigEndian.Uint64(v)
			media = int64(binary.BigEndian.Uint64(v[8:]))
			rate = 16
		} else {
			duration = uint64(u32(v, 0))
			media = int64(int32(u32(v, 4)))
		}
		if u32(v, rate) != 0x10000 {
			return 0, 0, false, errIndex
		}
		if media == -1 && !found {
			if movieScale == 0 {
				return 0, 0, false, errIndex
			}
			delay += float64(duration) * float64(scale) / float64(movieScale)
		} else if media >= 0 && !found {
			offset = delay - float64(media)
			mediaStart = media
			found = true
		} else {
			return 0, 0, false, errIndex
		}
	}
	return offset, mediaStart, found, nil
}

type mp4SampleTables struct {
	mdhd, elst                   []byte
	stsz, stco, co64, stsc, stts []byte
	ctts, stss                   []byte
}

func mp4Track(trak []byte, fileSize int64, movieScale uint32) ([]IndexPoint, bool, error) {
	mdia := child(trak, "mdia")
	hdlr := child(mdia, "hdlr")
	if len(hdlr) < 12 || string(hdlr[8:12]) != "vide" {
		return nil, false, errIndex
	}
	stbl := child(child(mdia, "minf"), "stbl")
	return mp4TrackTables(mp4SampleTables{
		mdhd: child(mdia, "mdhd"),
		elst: child(child(trak, "edts"), "elst"),
		stsz: child(stbl, "stsz"),
		stco: child(stbl, "stco"),
		co64: child(stbl, "co64"),
		stsc: child(stbl, "stsc"),
		stts: child(stbl, "stts"),
		ctts: child(stbl, "ctts"),
		stss: child(stbl, "stss"),
	}, fileSize, movieScale)
}

func mp4TrackTables(t mp4SampleTables, fileSize int64, movieScale uint32) ([]IndexPoint, bool, error) {
	mdhd := t.mdhd
	if len(mdhd) < 16 {
		return nil, false, errIndex
	}
	tsOff := 12
	if mdhd[0] == 1 {
		tsOff = 20
	}
	if len(mdhd) < tsOff+4 {
		return nil, false, errIndex
	}
	scale := u32(mdhd, tsOff)
	if scale == 0 {
		return nil, false, errIndex
	}
	edit, mediaStart, hasMediaEdit, e := mp4EditOffsetFromElst(t.elst, scale, movieScale)
	if e != nil {
		return nil, false, e
	}
	sz := t.stsz
	if len(sz) < 12 {
		return nil, false, errIndex
	}
	fixed, count := u32(sz, 4), u32(sz, 8)
	if count == 0 || count > maxIndexEntries {
		return nil, false, errIndex
	}
	if fixed == 0 && uint64(count)*4 > uint64(len(sz)-12) {
		return nil, false, errIndex
	}
	sizes := make([]uint32, count)
	for i := range sizes {
		sizes[i] = fixed
		if fixed == 0 {
			sizes[i] = u32(sz, 12+i*4)
		}
	}
	chunks := t.stco
	wide := false
	if (chunks == nil || (len(chunks) >= 8 && u32(chunks, 4) == 0)) && t.co64 != nil {
		chunks = t.co64
		wide = true
	}
	w := 4
	if wide {
		w = 8
	}
	nc, e := table(chunks, w)
	if e != nil {
		return nil, false, e
	}
	sc := t.stsc
	ns, e := table(sc, 12)
	if e != nil || ns == 0 {
		return nil, false, errIndex
	}
	if u32(sc, 8) != 1 {
		return nil, false, errIndex
	}
	for i := 0; i < ns; i++ {
		at := 8 + i*12
		if u32(sc, at+4) == 0 || u32(sc, at) > uint32(nc) || (i > 0 && u32(sc, at) <= u32(sc, at-12)) {
			return nil, false, errIndex
		}
	}
	timing := t.stts
	nt, e := table(timing, 8)
	if e != nil {
		return nil, false, e
	}
	times := make([]uint64, count)
	sample := 0
	var clock uint64
	for i := 0; i < nt; i++ {
		at := 8 + i*8
		n, delta := u32(timing, at), u32(timing, at+4)
		if n > count-uint32(sample) {
			return nil, false, errIndex
		}
		for j := uint32(0); j < n; j++ {
			times[sample] = clock
			clock += uint64(delta)
			sample++
		}
	}
	if sample != int(count) {
		return nil, false, errIndex
	}
	composition := t.ctts
	cto := make([]int64, count)
	if composition != nil {
		n, e := table(composition, 8)
		if e != nil || composition[0] > 1 {
			return nil, false, errIndex
		}
		sample = 0
		for i := 0; i < n; i++ {
			at := 8 + i*8
			run := u32(composition, at)
			v := int64(u32(composition, at+4))
			if composition[0] == 1 {
				v = int64(int32(v))
			}
			if run > count-uint32(sample) {
				return nil, false, errIndex
			}
			for j := uint32(0); j < run; j++ {
				cto[sample] = v
				sample++
			}
		}
		if sample != int(count) {
			return nil, false, errIndex
		}
	}
	sync := t.stss
	exactSTSS := sync != nil
	// When an edit list is present, libavformat shifts DTS/PTS by min_pts
	// when media_time < cto[0]. Only mark exactSTSS when media_time matches
	// sample 0 composition offset so table times match mov_fix_index.
	if t.elst != nil && (!hasMediaEdit || (len(cto) > 0 && mediaStart != cto[0])) {
		exactSTSS = false
	}
	keys := map[uint32]bool{}
	if sync != nil {
		n, e := table(sync, 4)
		if e != nil {
			return nil, false, e
		}
		for i := 0; i < n; i++ {
			k := u32(sync, 8+i*4)
			if k == 0 || k > count {
				return nil, false, errIndex
			}
			keys[k] = true
		}
	}
	var pts []IndexPoint
	sample = 0
	scRow := 0
	for chunk := 1; chunk <= nc; chunk++ {
		for scRow+1 < ns && int(u32(sc, 8+(scRow+1)*12)) <= chunk {
			scRow++
		}
		n := u32(sc, 8+scRow*12+4)
		if n > count-uint32(sample) {
			return nil, false, errIndex
		}
		var off uint64
		if wide {
			off = binary.BigEndian.Uint64(chunks[8+(chunk-1)*8:])
		} else {
			off = uint64(u32(chunks, 8+(chunk-1)*4))
		}
		for j := uint32(0); j < n; j++ {
			if off > uint64(fileSize) || uint64(sizes[sample]) > uint64(fileSize)-off {
				return nil, false, errIndex
			}
			stamp := float64(times[sample]) + float64(cto[sample]) + edit
			if sync == nil || keys[uint32(sample+1)] {
				if stamp < 0 {
					exactSTSS = false
				} else {
					seconds := stamp / float64(scale)
					if seconds < float64((time.Duration(1<<63-1))/time.Second) {
						pts = append(pts, IndexPoint{Offset: int64(off), Time: time.Duration(seconds * float64(time.Second)), SampleSize: sizes[sample]})
					} else {
						exactSTSS = false
					}
				}
			}
			off += uint64(sizes[sample])
			sample++
		}
	}
	if sample != int(count) {
		return nil, false, errIndex
	}
	return pts, exactSTSS && len(pts) > 0, nil
}

type ebmlElement struct {
	id         uint64
	start, end int64
}

func vint(b []byte, id bool) (uint64, int, error) {
	v, n := ebml.Vint(b, id)
	if n == 0 || (id && n > 4) {
		return 0, 0, errIndex
	}
	return v, n, nil
}
func (r *indexReader) element(off, end int64) (ebmlElement, error) {
	n := int(min(int64(12), end-off))
	b, e := r.read(off, n)
	if e != nil {
		return ebmlElement{}, e
	}
	return parseEBMLElement(b, off, end)
}

func parseEBMLElement(b []byte, off, end int64) (ebmlElement, error) {
	id, ni, e := vint(b, true)
	if e != nil {
		return ebmlElement{}, e
	}
	size, ns, e := vint(b[ni:], false)
	if e != nil {
		return ebmlElement{}, e
	}
	start := off + int64(ni+ns)
	if size == (uint64(1)<<uint(7*ns))-1 {
		size = uint64(end - start)
	}
	if size > uint64(end-start) {
		return ebmlElement{}, errIndex
	}
	return ebmlElement{id, start, start + int64(size)}, nil
}
func ebmlChildren(b []byte) ([]struct {
	id uint64
	b  []byte
}, error) {
	var out []struct {
		id uint64
		b  []byte
	}
	for len(b) > 0 {
		id, ni, e := vint(b, true)
		if e != nil {
			return nil, e
		}
		size, ns, e := vint(b[ni:], false)
		if e != nil || size > uint64(len(b)-ni-ns) {
			return nil, errIndex
		}
		out = append(out, struct {
			id uint64
			b  []byte
		}{id, b[ni+ns : ni+ns+int(size)]})
		b = b[ni+ns+int(size):]
		if len(out) > maxIndexEntries {
			return nil, errIndex
		}
	}
	return out, nil
}
func ebmlUint(b []byte) uint64 {
	if len(b) > 8 {
		return 0
	}
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	return v
}

// Matroska Cues reference cluster boundaries. Multiple keyframes in the same
// cluster share one byte anchor; keep its earliest cue, without fetching video
// clusters throughout a remote file. Between these anchors TimeMap interpolates.
// https://www.matroska.org/technical/cues.html
func (r *indexReader) matroska() ([]IndexPoint, error) {
	var seg ebmlElement
	for off, n := int64(0), 0; off < r.size && n < 32; n++ {
		e, err := r.element(off, r.size)
		if err != nil {
			return nil, err
		}
		if e.id == 0x18538067 {
			seg = e
			break
		}
		off = e.end
	}
	if seg.id == 0 {
		return nil, errIndex
	}
	scale := uint64(1000000)
	video := uint64(0)
	var cues []byte
	seenInfo, seenTracks := false, false
	targets := map[uint64]int64{}
	visited := map[int64]bool{}
	inspect := func(e ebmlElement) error {
		if e.id != 0x114d9b74 && e.id != 0x1549a966 && e.id != 0x1654ae6b && e.id != 0x1c53bb6b {
			return nil
		}
		b, err := r.read(e.start, int(e.end-e.start))
		if err != nil {
			return err
		}
		children, err := ebmlChildren(b)
		if err != nil {
			return err
		}
		switch e.id {
		case 0x1c53bb6b:
			cues = b
		case 0x1549a966:
			seenInfo = true
			for _, c := range children {
				if c.id == 0x2ad7b1 {
					scale = ebmlUint(c.b)
				}
			}
		case 0x1654ae6b:
			seenTracks = true
			for _, c := range children {
				if c.id != 0xae {
					continue
				}
				cs, _ := ebmlChildren(c.b)
				var num, typ uint64
				for _, v := range cs {
					if v.id == 0xd7 {
						num = ebmlUint(v.b)
					}
					if v.id == 0x83 {
						typ = ebmlUint(v.b)
					}
				}
				if typ == 1 && video == 0 {
					video = num
				}
			}
		case 0x114d9b74:
			for _, c := range children {
				if c.id != 0x4dbb {
					continue
				}
				cs, _ := ebmlChildren(c.b)
				var id, pos uint64
				for _, v := range cs {
					if v.id == 0x53ab {
						id = ebmlUint(v.b)
					}
					if v.id == 0x53ac {
						pos = ebmlUint(v.b)
					}
				}
				if pos < uint64(seg.end-seg.start) {
					targets[id] = seg.start + int64(pos)
				}
			}
		}
		return nil
	}
	// Read the opening metadata before taking any remote jumps. Leave the
	// first Cluster for the compatibility walk if the index cannot be
	// reached through SeekHead or the bounded EOF read.
	off := seg.start
	for n := 0; off < seg.end && n < 8192; n++ {
		e, err := r.element(off, seg.end)
		if err != nil {
			return nil, err
		}
		if e.id == 0x1f43b675 {
			break
		}
		visited[off] = true
		if err := inspect(e); err != nil {
			return nil, err
		}
		off = e.end
		if cues != nil && seenInfo && seenTracks {
			break
		}
	}

	// A leading SeekHead can point to a second SeekHead near EOF. Follow
	// it before reading the final metadata targets. Bound jumps and cycles.
	for n := 0; n < 4; n++ {
		const seekHead = 0x114d9b74
		at, ok := targets[seekHead]
		if !ok || visited[at] || targets[0x1c53bb6b] > 0 || cues != nil {
			break
		}
		visited[at] = true
		e, err := r.element(at, seg.end)
		if err != nil || e.id != seekHead {
			break
		}
		if err := inspect(e); err != nil {
			break
		}
	}
	for _, id := range []uint64{0x1549a966, 0x1654ae6b, 0x1c53bb6b} {
		at, ok := targets[id]
		if !ok || visited[at] {
			continue
		}
		// Read a referenced Cues table and its header in one batch when
		// the pointer is close to EOF.
		if id == 0x1c53bb6b && cues == nil && seg.end-at <= min(4<<20, int64(r.left)) {
			if tail, err := r.read(at, int(seg.end-at)); err == nil {
				if e, err := parseEBMLElement(tail, at, seg.end); err == nil && e.id == id {
					cues = tail[e.start-at : e.end-at]
					continue
				}
			}
		}
		e, err := r.element(at, seg.end)
		if err != nil || e.id != id {
			continue
		}
		if err := inspect(e); err != nil {
			continue
		}
		visited[at] = true
	}
	if cues == nil && seenInfo && video != 0 && scale != 0 {
		if points := r.matroskaTailCues(seg, off, scale, video); len(points) > 0 {
			return points, nil
		}
	}

	// Keep the bounded header walk for layouts whose Cues are outside
	// the tail window and lack a usable SeekHead.
	clusters := 0
	for n := 0; cues == nil && off < seg.end && n < 8192; n++ {
		e, err := r.element(off, seg.end)
		if err != nil {
			return nil, err
		}
		if e.id == 0x1f43b675 {
			clusters++
			if clusters > 64 {
				break
			}
		}
		if !visited[off] {
			if err := inspect(e); err != nil {
				return nil, err
			}
		}
		off = e.end
	}
	if cues == nil || scale == 0 {
		return nil, errIndex
	}
	return matroskaCuePoints(cues, seg, scale, video)
}

// Read a single bounded range before scanning cluster headers across the
// remote file. Only accept a Cues candidate followed by a complete sequence
// of top-level metadata elements, with video positions pointing into media
// before the Cues. A signature alone could occur in compressed video.
func (r *indexReader) matroskaTailCues(seg ebmlElement, firstCluster int64, scale, video uint64) []IndexPoint {
	const tailBytes = 2 << 20
	at := seg.end - tailBytes
	if at <= firstCluster {
		return nil // the bounded element walk handles compact files
	}
	tail, err := r.read(at, tailBytes)
	if err != nil {
		return nil
	}
	signature := []byte{0x1c, 0x53, 0xbb, 0x6b}
	search := tail
	for candidates := 0; candidates < 32; candidates++ {
		i := bytes.LastIndex(search, signature)
		if i < 0 || r.ctx.Err() != nil {
			break
		}
		// Keep the full range available to validate earlier candidates.
		e, err := parseEBMLElement(tail[i:], at+int64(i), seg.end)
		if err == nil && e.id == 0x1c53bb6b && matroskaMetadataSuffix(tail, at, e.end, seg.end) {
			media := ebmlElement{start: seg.start, end: at + int64(i)}
			points, err := matroskaCuePoints(tail[e.start-at:e.end-at], media, scale, video)
			if err == nil && len(points) > 0 && points[0].Offset >= firstCluster {
				return points
			}
		}
		// Restrict the next search, while leaving element parsing bounded
		// by the original segment end.
		search = tail[:i]
	}
	return nil
}

func matroskaMetadataSuffix(tail []byte, base, off, end int64) bool {
	for n := 0; off < end && n < 128; n++ {
		e, err := parseEBMLElement(tail[off-base:], off, end)
		if err != nil {
			return false
		}
		switch e.id {
		case 0x114d9b74, 0x1254c367, 0x1941a469, 0x1043a770, 0xec, 0xbf:
			off = e.end
		default:
			return false
		}
	}
	return off == end
}

func matroskaCuePoints(cues []byte, seg ebmlElement, scale, video uint64) ([]IndexPoint, error) {
	cs, err := ebmlChildren(cues)
	if err != nil {
		return nil, err
	}
	var pts []IndexPoint
	for _, c := range cs {
		if c.id != 0xbb {
			continue
		}
		fields, e := ebmlChildren(c.b)
		if e != nil {
			return nil, e
		}
		var stamp uint64
		hasTime := false
		for _, v := range fields {
			if v.id == 0xb3 {
				stamp = ebmlUint(v.b)
				hasTime = true
			}
		}
		if !hasTime {
			continue
		}
		for _, v := range fields {
			if v.id != 0xb7 {
				continue
			}
			ps, e := ebmlChildren(v.b)
			if e != nil {
				return nil, e
			}
			var track, pos uint64
			hasPos := false
			for _, p := range ps {
				if p.id == 0xf7 {
					track = ebmlUint(p.b)
				}
				if p.id == 0xf1 {
					pos = ebmlUint(p.b)
					hasPos = true
				}
			}
			if hasPos && (video == 0 || track == video) && pos < uint64(seg.end-seg.start) && stamp <= uint64(1<<63-1)/scale {
				pts = append(pts, IndexPoint{Offset: seg.start + int64(pos), Time: time.Duration(stamp * scale)})
			}
		}
	}
	return pts, nil
}
