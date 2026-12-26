package stream

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	maxMP4BoxBytes      = 32 << 20 // 32 MiB cap per ISO-BMFF box
	defaultWindowSize   = 12       // rolling HLS live window (segments)
	blockReloadMax      = 8 * time.Second
	initialPlaylistMax  = 10 * time.Second
	initialSegmentCount = 3
)

type mp4Box struct {
	typ  string
	data []byte // full box bytes including header
	hdr  int    // header length (8 or 16)
}

func (b mp4Box) payload() []byte {
	if b.hdr >= len(b.data) {
		return nil
	}
	return b.data[b.hdr:]
}

// readMP4Box reads one complete top-level ISO-BMFF box from r.
func readMP4Box(r io.Reader) (mp4Box, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return mp4Box{}, err
	}
	size32 := binary.BigEndian.Uint32(hdr[0:4])
	typ := string(hdr[4:8])

	var size uint64
	hdrLen := 8
	var ext [8]byte
	switch size32 {
	case 0:
		return mp4Box{}, fmt.Errorf("bdj/stream: unbounded mp4 box %q unsupported on stream", typ)
	case 1:
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return mp4Box{}, err
		}
		size = binary.BigEndian.Uint64(ext[:])
		hdrLen = 16
	default:
		size = uint64(size32)
	}
	if size < uint64(hdrLen) || size > maxMP4BoxBytes {
		return mp4Box{}, fmt.Errorf("bdj/stream: invalid mp4 box %q size %d", typ, size)
	}
	buf := make([]byte, int(size))
	copy(buf[0:8], hdr[:])
	if hdrLen == 16 {
		copy(buf[8:16], ext[:])
	}
	if int(size) > hdrLen {
		if _, err := io.ReadFull(r, buf[hdrLen:]); err != nil {
			return mp4Box{}, err
		}
	}
	return mp4Box{typ: typ, data: buf, hdr: hdrLen}, nil
}

type boxSlice struct {
	typ        string
	start, end int
	hdr        int
}

func scanBoxes(b []byte) []boxSlice {
	var out []boxSlice
	off := 0
	for off+8 <= len(b) {
		sz := int64(binary.BigEndian.Uint32(b[off : off+4]))
		typ := string(b[off+4 : off+8])
		hdr := 8
		if sz == 1 {
			if off+16 > len(b) {
				break
			}
			sz = int64(binary.BigEndian.Uint64(b[off+8 : off+16]))
			hdr = 16
		} else if sz == 0 {
			sz = int64(len(b) - off)
		}
		if sz < int64(hdr) || sz > int64(len(b)-off) {
			break
		}
		out = append(out, boxSlice{typ: typ, start: off, end: off + int(sz), hdr: hdr})
		off += int(sz)
	}
	return out
}

func findChildBox(b []byte, typ string) (boxSlice, bool) {
	for _, bx := range scanBoxes(b) {
		if bx.typ == typ {
			return bx, true
		}
	}
	return boxSlice{}, false
}

type initMeta struct {
	videoTrackID    uint32
	videoTimescale  uint32
	defaultSampleDu uint32
}

// parseMoovMeta extracts the video track's ID, timescale, and trex default
// sample duration from a moov box payload so moof fragments can compute exact
// frame counts and durations.
func parseMoovMeta(moovPayload []byte) initMeta {
	var m initMeta
	for _, bx := range scanBoxes(moovPayload) {
		if bx.typ == "trak" {
			trak := moovPayload[bx.start+bx.hdr : bx.end]
			tkhd, okT := findChildBox(trak, "tkhd")
			mdia, okM := findChildBox(trak, "mdia")
			if !okT || !okM {
				continue
			}
			mdiaBody := trak[mdia.start+mdia.hdr : mdia.end]
			hdlr, okH := findChildBox(mdiaBody, "hdlr")
			mdhd, okD := findChildBox(mdiaBody, "mdhd")
			if !okH || !okD {
				continue
			}
			hdlrBody := mdiaBody[hdlr.start+hdlr.hdr : hdlr.end]
			if len(hdlrBody) < 12 || string(hdlrBody[8:12]) != "vide" {
				continue
			}
			tkhdBody := trak[tkhd.start+tkhd.hdr : tkhd.end]
			if len(tkhdBody) >= 20 {
				if tkhdBody[0] == 1 && len(tkhdBody) >= 24 {
					m.videoTrackID = binary.BigEndian.Uint32(tkhdBody[20:24])
				} else if tkhdBody[0] == 0 {
					m.videoTrackID = binary.BigEndian.Uint32(tkhdBody[12:16])
				}
			}
			mdhdBody := mdiaBody[mdhd.start+mdhd.hdr : mdhd.end]
			if len(mdhdBody) >= 16 {
				if mdhdBody[0] == 1 && len(mdhdBody) >= 24 {
					m.videoTimescale = binary.BigEndian.Uint32(mdhdBody[20:24])
				} else if mdhdBody[0] == 0 {
					m.videoTimescale = binary.BigEndian.Uint32(mdhdBody[12:16])
				}
			}
		} else if bx.typ == "mvex" {
			mvex := moovPayload[bx.start+bx.hdr : bx.end]
			for _, sub := range scanBoxes(mvex) {
				if sub.typ != "trex" {
					continue
				}
				body := mvex[sub.start+sub.hdr : sub.end]
				if len(body) >= 16 {
					tid := binary.BigEndian.Uint32(body[4:8])
					if m.videoTrackID == 0 || tid == m.videoTrackID {
						m.defaultSampleDu = binary.BigEndian.Uint32(body[12:16])
					}
				}
			}
		}
	}
	return m
}

// parseMoofVideo inspects a moof box payload and returns the video track's
// sample (frame) count and duration.
func parseMoofVideo(moofPayload []byte, meta initMeta) (frames int, dur time.Duration) {
	for _, bx := range scanBoxes(moofPayload) {
		if bx.typ != "traf" {
			continue
		}
		traf := moofPayload[bx.start+bx.hdr : bx.end]
		tfhd, okTFHD := findChildBox(traf, "tfhd")
		if !okTFHD {
			continue
		}
		tfhdBody := traf[tfhd.start+tfhd.hdr : tfhd.end]
		if len(tfhdBody) < 8 {
			continue
		}
		tfFlags := uint32(tfhdBody[1])<<16 | uint32(tfhdBody[2])<<8 | uint32(tfhdBody[3])
		tid := binary.BigEndian.Uint32(tfhdBody[4:8])
		if meta.videoTrackID != 0 && tid != meta.videoTrackID {
			continue
		}
		defaultDur := meta.defaultSampleDu
		off := 8
		if tfFlags&0x000001 != 0 { // base-data-offset-present
			off += 8
		}
		if tfFlags&0x000002 != 0 { // sample-description-index-present
			off += 4
		}
		if tfFlags&0x000008 != 0 && off+4 <= len(tfhdBody) { // default-sample-duration-present
			defaultDur = binary.BigEndian.Uint32(tfhdBody[off : off+4])
		}

		var totalTicks uint64
		for _, sub := range scanBoxes(traf) {
			if sub.typ != "trun" {
				continue
			}
			trun := traf[sub.start+sub.hdr : sub.end]
			if len(trun) < 8 {
				continue
			}
			flags := uint32(trun[1])<<16 | uint32(trun[2])<<8 | uint32(trun[3])
			count := int(binary.BigEndian.Uint32(trun[4:8]))
			frames += count
			pos := 8
			if flags&0x000001 != 0 { // data-offset-present
				pos += 4
			}
			if flags&0x000004 != 0 { // first-sample-flags-present
				pos += 4
			}
			hasDur := flags&0x000100 != 0
			hasSize := flags&0x000200 != 0
			hasFlags := flags&0x000400 != 0
			hasCTO := flags&0x000800 != 0
			entrySize := 0
			if hasDur {
				entrySize += 4
			}
			if hasSize {
				entrySize += 4
			}
			if hasFlags {
				entrySize += 4
			}
			if hasCTO {
				entrySize += 4
			}
			if !hasDur {
				totalTicks += uint64(count) * uint64(defaultDur)
				continue
			}
			for i := 0; i < count && pos+4 <= len(trun); i++ {
				totalTicks += uint64(binary.BigEndian.Uint32(trun[pos : pos+4]))
				pos += entrySize
			}
		}
		if meta.videoTimescale > 0 && totalTicks > 0 {
			dur = time.Duration(float64(totalTicks) / float64(meta.videoTimescale) * float64(time.Second))
		}
		return frames, dur
	}
	return 0, 0
}

// trimLeadingVideoGap removes the start gap FFmpeg's fragmented MP4 muxer
// folds into the first video sample of a new encoder run. With empty_moov
// there is no edit list, so when video starts after time zero (AAC encoder
// priming, or a disc clip whose audio leads its video) the muxer keeps tfdt at
// zero and stretches sample one to cover the gap. That turns the first part
// after every discontinuity into an oversize part (0.431s for a 0.250s part
// target on Zootopia 2). Restoring the sample to the stream's frame cadence
// and moving tfdt forward by the same amount presents the first frame at its
// real time and keeps the part within PART-TARGET. It rewrites frag in place
// and returns the fragment's new video duration.
func trimLeadingVideoGap(frag []byte, meta initMeta) (time.Duration, bool) {
	if meta.videoTimescale == 0 {
		return 0, false
	}
	moofBox, ok := findChildBox(frag, "moof")
	if !ok {
		return 0, false
	}
	moof := frag[moofBox.start+moofBox.hdr : moofBox.end]
	for _, bx := range scanBoxes(moof) {
		if bx.typ != "traf" {
			continue
		}
		traf := moof[bx.start+bx.hdr : bx.end]
		tfhdBox, okH := findChildBox(traf, "tfhd")
		tfdtBox, okD := findChildBox(traf, "tfdt")
		trunBox, okR := findChildBox(traf, "trun")
		if !okH || !okD || !okR {
			continue
		}
		tfhd := traf[tfhdBox.start+tfhdBox.hdr : tfhdBox.end]
		if len(tfhd) < 8 {
			continue
		}
		if tid := binary.BigEndian.Uint32(tfhd[4:8]); meta.videoTrackID != 0 && tid != meta.videoTrackID {
			continue
		}
		tfdt := traf[tfdtBox.start+tfdtBox.hdr : tfdtBox.end]
		trun := traf[trunBox.start+trunBox.hdr : trunBox.end]
		if len(trun) < 8 {
			return 0, false
		}
		flags := uint32(trun[1])<<16 | uint32(trun[2])<<8 | uint32(trun[3])
		count := int(binary.BigEndian.Uint32(trun[4:8]))
		if flags&0x000100 == 0 || count < 1 {
			return 0, false
		}
		pos := 8
		if flags&0x000001 != 0 {
			pos += 4
		}
		if flags&0x000004 != 0 {
			pos += 4
		}
		entry := 0
		for _, bit := range []uint32{0x000100, 0x000200, 0x000400, 0x000800} {
			if flags&bit != 0 {
				entry += 4
			}
		}
		if pos+4 > len(trun) {
			return 0, false
		}
		first := binary.BigEndian.Uint32(trun[pos : pos+4])
		var cadence uint32
		if count >= 2 && pos+entry+4 <= len(trun) {
			cadence = binary.BigEndian.Uint32(trun[pos+entry : pos+entry+4])
		} else {
			cadence = tfhdDefaultSampleDuration(tfhd)
		}
		if cadence == 0 || first <= cadence {
			return 0, false
		}
		gap := uint64(first - cadence)
		switch {
		case len(tfdt) >= 12 && tfdt[0] == 1:
			binary.BigEndian.PutUint64(tfdt[4:12], binary.BigEndian.Uint64(tfdt[4:12])+gap)
		case len(tfdt) >= 8 && tfdt[0] == 0:
			base := uint64(binary.BigEndian.Uint32(tfdt[4:8])) + gap
			if base > math.MaxUint32 {
				return 0, false
			}
			binary.BigEndian.PutUint32(tfdt[4:8], uint32(base))
		default:
			return 0, false
		}
		binary.BigEndian.PutUint32(trun[pos:pos+4], cadence)
		_, dur := parseMoofVideo(moof, meta)
		return dur, dur > 0
	}
	return 0, false
}

func tfhdDefaultSampleDuration(tfhd []byte) uint32 {
	flags := uint32(tfhd[1])<<16 | uint32(tfhd[2])<<8 | uint32(tfhd[3])
	if flags&0x000008 == 0 {
		return 0
	}
	off := 8
	if flags&0x000001 != 0 {
		off += 8
	}
	if flags&0x000002 != 0 {
		off += 4
	}
	if off+4 > len(tfhd) {
		return 0
	}
	return binary.BigEndian.Uint32(tfhd[off : off+4])
}

type hlsPart struct {
	MSN         uint64
	Index       int
	Duration    time.Duration
	Independent bool
	Data        []byte
	PublishedAt time.Time
}

type hlsSegment struct {
	MSN           uint64
	InitVersion   int
	Discontinuity bool
	Duration      time.Duration
	StartSeconds  float64
	Parts         []hlsPart
	Data          []byte
	PublishedAt   time.Time
}

// liveHLSBuffer holds the rolling fMP4 init segment, LL-HLS partial segments,
// and full HLS segments in memory and serves them via http.Handler with
// RFC 8216bis blocking playlist reload and preload hints.
type liveHLSBuffer struct {
	log             *slog.Logger
	mu              sync.Mutex
	partsPerSegment int
	partTarget      time.Duration
	windowSize      int

	// Playlist timing is fixed for the life of the stream. AVPlayer fails with
	// CoreMedia -12642 when TARGETDURATION, PART-TARGET, PART-HOLD-BACK or
	// HOLD-BACK change across reloads, so they derive from configuration only,
	// never from the media that happens to be in the window.
	targetDuration int
	partHoldBack   float64
	holdBack       float64

	inits        map[int][]byte // initVersion -> ftyp+moov
	curInitVer   int
	initMeta     initMeta // video track of the current init
	freshInit    bool     // no fragment published since the current init
	pendingDisco bool

	segments      []hlsSegment // completed segments in rolling window
	currentParts  []hlsPart    // parts accumulated for the in-progress segment
	nextMSN       uint64       // MSN of the in-progress segment (starts at 1)
	discontSeq    uint64
	totalDuration float64
	lastEdgeAt    time.Time
	initialReady  bool
	closed        bool

	notifyCh chan struct{}
}

func newLiveHLSBuffer(partTarget time.Duration, partsPerSegment, windowSize int) *liveHLSBuffer {
	if partTarget <= 0 {
		partTarget = 250 * time.Millisecond
	}
	if partsPerSegment <= 0 {
		partsPerSegment = 2
	}
	if windowSize <= 0 {
		windowSize = defaultWindowSize
	}
	// RFC 8216bis 4.4.3.8 requires HOLD-BACK >= 3 x TARGETDURATION, and Apple's
	// HLS authoring spec requires PART-HOLD-BACK >= 3 x PART-TARGET. AVPlayer
	// rejects the playlist outright when either is smaller.
	targetDuration := max(int(math.Ceil(partTarget.Seconds()*float64(partsPerSegment))), 1)
	return &liveHLSBuffer{
		partsPerSegment: partsPerSegment,
		partTarget:      partTarget,
		windowSize:      windowSize,
		targetDuration:  targetDuration,
		partHoldBack:    3 * partTarget.Seconds(),
		holdBack:        3 * float64(targetDuration),
		inits:           make(map[int][]byte),
		nextMSN:         1,
		notifyCh:        make(chan struct{}),
	}
}

func (b *liveHLSBuffer) broadcastLocked() {
	close(b.notifyCh)
	b.notifyCh = make(chan struct{})
}

// SetInit registers a new fMP4 init segment (ftyp+moov). If an earlier stream
// already published segments, the next segment automatically carries an
// EXT-X-DISCONTINUITY tag and new EXT-X-MAP.
func (b *liveHLSBuffer) SetInit(initData []byte) int {
	b.mu.Lock()
	defer b.mu.Unlock()

	hadMedia := b.curInitVer > 0 && (len(b.segments) > 0 || len(b.currentParts) > 0)
	if len(b.currentParts) > 0 {
		// Finalize any partial segment cleanly before switching init/discontinuity.
		b.finalizeCurrentSegmentLocked(time.Now())
	}
	b.curInitVer++
	cp := make([]byte, len(initData))
	copy(cp, initData)
	b.inits[b.curInitVer] = cp
	b.initMeta = initMeta{}
	for _, bx := range scanBoxes(cp) {
		if bx.typ == "moov" {
			b.initMeta = parseMoovMeta(cp[bx.start+bx.hdr : bx.end])
			break
		}
	}
	b.freshInit = true
	if hadMedia {
		b.pendingDisco = true
	}
	// Prune old inits not referenced by any segment in the rolling window.
	b.pruneOldInitsLocked()
	b.broadcastLocked()
	return b.curInitVer
}

// PublishFragment appends one independent fMP4 fragment (moof+mdat) as the
// next LL-HLS partial segment, sealing a full HLS segment every
// partsPerSegment fragments, or earlier when the next part would push the
// segment past the fixed TARGETDURATION.
func (b *liveHLSBuffer) PublishFragment(data []byte, dur time.Duration, now time.Time) (msn uint64, partIdx int, segSealed bool) {
	if dur <= 0 {
		dur = b.partTarget
	}
	if now.IsZero() {
		now = time.Now()
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	cp := make([]byte, len(data))
	copy(cp, data)
	if b.freshInit && dur > b.partTarget {
		if trimmed, ok := trimLeadingVideoGap(cp, b.initMeta); ok {
			dur = trimmed
		}
	}
	b.freshInit = false

	if len(b.currentParts) > 0 {
		var segDur time.Duration
		for _, p := range b.currentParts {
			segDur += p.Duration
		}
		if (segDur + dur).Seconds() > float64(b.targetDuration) {
			b.finalizeCurrentSegmentLocked(now)
			segSealed = true
		}
	}

	msn = b.nextMSN
	partIdx = len(b.currentParts)

	b.currentParts = append(b.currentParts, hlsPart{
		MSN:         msn,
		Index:       partIdx,
		Duration:    dur,
		Independent: true,
		Data:        cp,
		PublishedAt: now,
	})
	b.lastEdgeAt = now

	if len(b.currentParts) >= b.partsPerSegment {
		b.finalizeCurrentSegmentLocked(now)
		segSealed = true
	}
	b.broadcastLocked()
	return msn, partIdx, segSealed
}

func (b *liveHLSBuffer) finalizeCurrentSegmentLocked(now time.Time) {
	if len(b.currentParts) == 0 {
		return
	}
	var totalDur time.Duration
	totalBytes := 0
	for _, p := range b.currentParts {
		totalDur += p.Duration
		totalBytes += len(p.Data)
	}
	combined := make([]byte, 0, totalBytes)
	for _, p := range b.currentParts {
		combined = append(combined, p.Data...)
	}
	seg := hlsSegment{
		MSN:           b.nextMSN,
		InitVersion:   b.curInitVer,
		Discontinuity: b.pendingDisco,
		Duration:      totalDur,
		StartSeconds:  b.totalDuration,
		Parts:         b.currentParts,
		Data:          combined,
		PublishedAt:   now,
	}
	b.pendingDisco = false
	b.totalDuration += totalDur.Seconds()
	b.segments = append(b.segments, seg)
	b.currentParts = nil
	b.nextMSN++

	for len(b.segments) > b.windowSize {
		if b.segments[0].Discontinuity {
			b.discontSeq++
		}
		b.segments = b.segments[1:]
	}
	b.pruneOldInitsLocked()
}

func (b *liveHLSBuffer) pruneOldInitsLocked() {
	keep := map[int]bool{b.curInitVer: true}
	for _, s := range b.segments {
		keep[s.InitVersion] = true
	}
	for ver := range b.inits {
		if !keep[ver] {
			delete(b.inits, ver)
		}
	}
}

func (b *liveHLSBuffer) Close() {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		b.broadcastLocked()
	}
	b.mu.Unlock()
}

func (b *liveHLSBuffer) liveSnapshot() (msn uint64, windowStart, liveEdge float64, edgeAt time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.segments) > 0 {
		msn = b.segments[0].MSN
		windowStart = b.segments[0].StartSeconds
	} else {
		msn = b.nextMSN
	}
	liveEdge = b.totalDuration
	for _, p := range b.currentParts {
		liveEdge += p.Duration.Seconds()
	}
	edgeAt = b.lastEdgeAt
	if edgeAt.IsZero() {
		edgeAt = time.Now()
	}
	return msn, windowStart, liveEdge, edgeAt
}

func (b *liveHLSBuffer) playlistReadyLocked() bool {
	if b.initialReady {
		return true
	}
	if b.curInitVer == 0 || len(b.segments) < initialSegmentCount {
		return false
	}
	var mediaDuration time.Duration
	for _, seg := range b.segments {
		mediaDuration += seg.Duration
	}
	b.initialReady = mediaDuration.Seconds() >= float64(initialSegmentCount*b.targetDuration)
	return b.initialReady
}

// WaitReady blocks until the initial playlist contains enough completed media
// for AVPlayer to attach without treating subsequent growth as a discontinuity.
func (b *liveHLSBuffer) WaitReady(ctx context.Context) error {
	for {
		b.mu.Lock()
		ready := b.playlistReadyLocked()
		closed := b.closed
		ch := b.notifyCh
		b.mu.Unlock()
		if ready {
			return nil
		}
		if closed {
			return errors.New("bdj/stream: stream closed before first segment")
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (b *liveHLSBuffer) hasPartOrBeyondLocked(wantMSN uint64, wantPart int) bool {
	if b.nextMSN > wantMSN {
		return true
	}
	if b.nextMSN == wantMSN && len(b.currentParts) > wantPart {
		return true
	}
	return false
}

func (b *liveHLSBuffer) waitForTarget(ctx context.Context, wantMSN uint64, wantPart int) error {
	timer := time.NewTimer(blockReloadMax)
	defer timer.Stop()
	for {
		b.mu.Lock()
		ok := b.hasPartOrBeyondLocked(wantMSN, wantPart)
		closed := b.closed
		ch := b.notifyCh
		b.mu.Unlock()
		if ok || closed {
			return nil
		}
		select {
		case <-ch:
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (b *liveHLSBuffer) renderPlaylist() (body string, nextMSN uint64, parts int, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !b.playlistReadyLocked() {
		return "", 0, 0, false
	}

	mediaSeq := b.nextMSN
	if len(b.segments) > 0 {
		mediaSeq = b.segments[0].MSN
	}

	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	sb.WriteString("#EXT-X-VERSION:7\n")
	fmt.Fprintf(&sb, "#EXT-X-TARGETDURATION:%d\n", b.targetDuration)
	if b.partsPerSegment > 1 {
		fmt.Fprintf(&sb, "#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK=%.3f,HOLD-BACK=%.3f\n", b.partHoldBack, b.holdBack)
		fmt.Fprintf(&sb, "#EXT-X-PART-INF:PART-TARGET=%.3f\n", b.partTarget.Seconds())
	} else {
		fmt.Fprintf(&sb, "#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,HOLD-BACK=%.3f\n", b.holdBack)
	}
	fmt.Fprintf(&sb, "#EXT-X-MEDIA-SEQUENCE:%d\n", mediaSeq)
	fmt.Fprintf(&sb, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", b.discontSeq)
	sb.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	// Emit completed segments (with partial tags on the tail 2 segments per LL-HLS spec).
	activeInit := 0
	tailStart := len(b.segments) - 2
	if tailStart < 0 {
		tailStart = 0
	}
	for i, seg := range b.segments {
		if seg.Discontinuity {
			sb.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if seg.InitVersion != activeInit {
			fmt.Fprintf(&sb, "#EXT-X-MAP:URI=\"init-%d.mp4\"\n", seg.InitVersion)
			activeInit = seg.InitVersion
		}
		if b.partsPerSegment > 1 && i >= tailStart {
			for _, p := range seg.Parts {
				fmt.Fprintf(&sb, "#EXT-X-PART:DURATION=%.3f,URI=\"part-%06d-%d.m4s\",INDEPENDENT=YES\n",
					p.Duration.Seconds(), p.MSN, p.Index)
			}
		}
		fmt.Fprintf(&sb, "#EXTINF:%.3f,\n", seg.Duration.Seconds())
		fmt.Fprintf(&sb, "seg-%06d.m4s\n", seg.MSN)
	}

	// Emit in-progress partial segments and preload hint for LL-HLS.
	if b.partsPerSegment > 1 && !b.closed {
		if b.pendingDisco && len(b.segments) > 0 {
			sb.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if b.curInitVer != activeInit {
			fmt.Fprintf(&sb, "#EXT-X-MAP:URI=\"init-%d.mp4\"\n", b.curInitVer)
		}
		for _, p := range b.currentParts {
			fmt.Fprintf(&sb, "#EXT-X-PART:DURATION=%.3f,URI=\"part-%06d-%d.m4s\",INDEPENDENT=YES\n",
				p.Duration.Seconds(), p.MSN, p.Index)
		}
		fmt.Fprintf(&sb, "#EXT-X-PRELOAD-HINT:TYPE=PART,URI=\"part-%06d-%d.m4s\"\n",
			b.nextMSN, len(b.currentParts))
	}

	if b.closed {
		sb.WriteString("#EXT-X-ENDLIST\n")
	}
	return sb.String(), b.nextMSN, len(b.currentParts), true
}

// ServeHTTP serves index.m3u8 (with LL-HLS blocking reload), init-<v>.mp4,
// seg-<msn>.m4s, and part-<msn>-<idx>.m4s (with preload blocking).
func (b *liveHLSBuffer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	switch {
	case name == "" || name == "index.m3u8":
		b.servePlaylist(w, r)
	case strings.HasPrefix(name, "init-") && strings.HasSuffix(name, ".mp4"):
		b.serveInit(w, r, name)
	case name == "init.mp4":
		b.serveCurrentInit(w, r)
	case strings.HasPrefix(name, "seg-") && strings.HasSuffix(name, ".m4s"):
		b.serveSegment(w, r, name)
	case strings.HasPrefix(name, "part-") && strings.HasSuffix(name, ".m4s"):
		b.servePart(w, r, name)
	default:
		http.NotFound(w, r)
	}
}

func (b *liveHLSBuffer) servePlaylist(w http.ResponseWriter, r *http.Request) {
	waitCtx, cancel := context.WithTimeout(r.Context(), initialPlaylistMax)
	defer cancel()
	if err := b.WaitReady(waitCtx); err != nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "stream warming up", http.StatusServiceUnavailable)
		return
	}

	q := r.URL.Query()
	wantMSN, msnErr := strconv.ParseUint(q.Get("_HLS_msn"), 10, 64)
	wantPart := -1
	if part, err := strconv.Atoi(q.Get("_HLS_part")); err == nil && part >= 0 {
		wantPart = part
	}
	if msnErr == nil {
		// An MSN without a part waits for a complete segment.
		part := wantPart
		if part == -1 {
			part = b.partsPerSegment
		}
		_ = b.waitForTarget(waitCtx, wantMSN, part)
	}

	body, nextMSN, parts, ok := b.renderPlaylist()
	if !ok {
		http.Error(w, "stream unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, body)
		if b.log != nil {
			b.log.DebugContext(r.Context(), "BD-J menu playlist served", "next_msn", nextMSN, "available_parts", parts, "requested_msn", wantMSN, "requested_part", wantPart)
		}
	}
}

func (b *liveHLSBuffer) serveInit(w http.ResponseWriter, r *http.Request, name string) {
	numStr := strings.TrimSuffix(strings.TrimPrefix(name, "init-"), ".mp4")
	ver, err := strconv.Atoi(numStr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b.mu.Lock()
	data := b.inits[ver]
	b.mu.Unlock()
	if len(data) == 0 {
		http.NotFound(w, r)
		return
	}
	writeBinary(w, r, "video/mp4", "private, max-age=60", data, false)
}

func (b *liveHLSBuffer) serveCurrentInit(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	data := b.inits[b.curInitVer]
	b.mu.Unlock()
	if len(data) == 0 {
		http.NotFound(w, r)
		return
	}
	writeBinary(w, r, "video/mp4", "no-store", data, false)
}

func (b *liveHLSBuffer) serveSegment(w http.ResponseWriter, r *http.Request, name string) {
	numStr := strings.TrimSuffix(strings.TrimPrefix(name, "seg-"), ".m4s")
	msn, err := strconv.ParseUint(numStr, 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b.mu.Lock()
	var data []byte
	for _, seg := range b.segments {
		if seg.MSN == msn {
			data = seg.Data
			break
		}
	}
	b.mu.Unlock()
	if len(data) == 0 {
		http.NotFound(w, r)
		return
	}
	writeBinary(w, r, "video/iso.segment", "private, max-age=60", data, false)
}

func (b *liveHLSBuffer) servePart(w http.ResponseWriter, r *http.Request, name string) {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(name, "part-"), ".m4s")
	msnStr, idxStr, ok := strings.Cut(trimmed, "-")
	if !ok {
		http.NotFound(w, r)
		return
	}
	msn, err1 := strconv.ParseUint(msnStr, 10, 64)
	idx, err2 := strconv.Atoi(idxStr)
	if err1 != nil || err2 != nil || idx < 0 {
		http.NotFound(w, r)
		return
	}

	// Support LL-HLS preload hint: if the client requests the next in-flight
	// part, wait until it lands (bounded by blockReloadMax).
	b.mu.Lock()
	nextMSN := b.nextMSN
	isFuture := msn > nextMSN || (msn == nextMSN && idx >= len(b.currentParts))
	b.mu.Unlock()
	if isFuture && msn <= nextMSN+1 {
		_ = b.waitForTarget(r.Context(), msn, idx)
	}

	b.mu.Lock()
	var data []byte
	for _, seg := range b.segments {
		if seg.MSN == msn {
			for _, p := range seg.Parts {
				if p.Index == idx {
					data = p.Data
					break
				}
			}
			break
		}
	}
	if len(data) == 0 && b.nextMSN == msn {
		for _, p := range b.currentParts {
			if p.Index == idx {
				data = p.Data
				break
			}
		}
	}
	b.mu.Unlock()
	if len(data) == 0 {
		http.NotFound(w, r)
		return
	}
	writeBinary(w, r, "video/iso.segment", "private, max-age=60", data, isFuture)
}

func writeBinary(w http.ResponseWriter, r *http.Request, contentType, cacheControl string, data []byte, paced bool) {
	core.SetMediaPaced(w, paced)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}
