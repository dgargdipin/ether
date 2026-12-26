package transcode

import (
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// HLS's fMP4 muxer buffers the whole cut in memory. The segment muxer
// keeps the same keyframe cut grid, but writes short MP4 fragments to disk
// inside each cut. Only its completed entries go to the HLS collector.
func relayCopyMuxArgs(s runSpec) []string {
	options := "movflags=+delay_moov+frag_custom+frag_keyframe+default_base_moof+skip_trailer:frag_duration=250000:flush_packets=1:avoid_negative_ts=make_non_negative"
	if s.keepsCopiedDV8() {
		options += ":strict=unofficial"
	}
	if s.copiesMP4DV8ToHLS() {
		options += ":write_tmcd=0"
	}
	if s.VideoTimescale != 0 {
		options += ":video_track_timescale=" + strconv.FormatUint(uint64(s.VideoTimescale), 10)
	}
	return []string{
		"-avoid_negative_ts", "disabled", "-max_muxing_queue_size", "4096",
		"-f", "segment", "-segment_format", "mp4", "-segment_format_options", options,
		"-individual_header_trailer", "0", "-reference_stream", "v:0",
		"-segment_time", secs(s.SegDur), "-segment_start_number", strconv.Itoa(s.StartSeg),
		"-segment_list_type", "m3u8", "-segment_list", filepath.Join(s.Dir, s.Playlist),
		filepath.Join(s.Dir, "%05d.m4s"),
	}
}

// The continuous MP4 writer puts its init at the front of the first cut.
// Lift it out before the normal HLS init/segment checks and publication.
func extractRelayCopyInit(path, initPath string) error {
	b, err := readMuxOutput(path)
	if err != nil {
		return err
	}
	boxes, err := readBoxes(b, 0, len(b))
	if err != nil {
		return err
	}
	for _, box := range boxes {
		if box.typ == "moov" && box.end < len(b) {
			if err := writeFileAtomic(initPath, b[:box.end]); err != nil {
				return err
			}
			return writeFileAtomic(path, b[box.end:])
		}
	}
	return fmt.Errorf("transcode: relay copy cut has no MP4 init and media")
}

// relayCopyClock belongs to one FFmpeg run and is reset on each new cut.
// It tracks the current GOP in the video track's presentation timebase.
type relayCopyClock struct {
	segment int
	readoff int64
	track   trackInit
	keyPTS  int64
	endDTS  int64
	haveKey bool
	longest int64
}

// RelayOpenCopyCut measures the supplied first unaired cut. FFmpeg can be
// several cuts ahead of the HLS collector, so the sequence number is part
// of the measurement and all timestamps come from that one file.
func (s *Session) RelayOpenCopyCut(n int) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.cur
	if r == nil || !r.spec.RelayCopyChunks || r.stopped || r.finished || n <= r.startSeg ||
		(r.edits != nil && (len(r.edits.delta) != 0 || r.edits.keepInit)) {
		return 0
	}
	c := &r.copyCut
	if c.track.TrackID == 0 {
		b, err := readMuxOutput(filepath.Join(r.spec.Dir, r.spec.InitName))
		if err != nil {
			return 0
		}
		tracks, err := parseInitTracks(b)
		if err != nil {
			return 0
		}
		for _, t := range tracks {
			if t.Handler == "vide" && t.Timescale != 0 {
				c.track = t
				break
			}
		}
		if c.track.TrackID == 0 {
			return 0
		}
	}
	if c.segment != n {
		*c = relayCopyClock{segment: n, track: c.track}
	}
	f, err := openMuxOutput(filepath.Join(r.spec.Dir, SegmentName(n, ContainerFMP4)))
	if err != nil {
		return 0
	}
	defer f.Close()
	c.scan(f)
	return ticksToDuration(c.longest, c.track.Timescale)
}

func (c *relayCopyClock) scan(f *os.File) {
	stat, err := f.Stat()
	if err != nil {
		return
	}
	var hdr [8]byte
	for c.readoff+8 <= stat.Size() {
		if _, err := f.ReadAt(hdr[:], c.readoff); err != nil {
			return
		}
		size := int64(binary.BigEndian.Uint32(hdr[:]))
		if size < 8 || size > stat.Size()-c.readoff {
			return // the writer has yet to finish this box
		}
		if string(hdr[4:]) == "moof" && size <= maxMoofSize {
			b := make([]byte, int(size))
			if _, err := f.ReadAt(b, c.readoff); err != nil {
				return
			}
			c.scanMoof(b)
		}
		c.readoff += size
	}
}

func (c *relayCopyClock) scanMoof(b []byte) {
	trafs, _ := readBoxes(b, 8, len(b))
	for _, traf := range trafs {
		if traf.typ != "traf" {
			continue
		}
		tfhd, ok := child(b, traf, "tfhd")
		if !ok {
			continue
		}
		header := tfhd.payload(b)
		if len(header) < 8 || binary.BigEndian.Uint32(header[4:]) != c.track.TrackID {
			continue
		}
		tfdt, ok := child(b, traf, "tfdt")
		if !ok {
			return
		}
		clock := tfdt.payload(b)
		if len(clock) < 8 || (clock[0] == 1 && len(clock) < 12) {
			return
		}
		dts := int64(binary.BigEndian.Uint32(clock[4:]))
		if clock[0] == 1 {
			dts = int64(binary.BigEndian.Uint64(clock[4:]))
		}
		if dts < 0 {
			return
		}
		dur, flags := relaySampleDefaults(header, c.track.DefaultDuration)
		boxes, _ := readBoxes(b, traf.start+traf.hdr, traf.end)
		for _, box := range boxes {
			if box.typ == "trun" {
				dts = c.scanSamples(box.payload(b), dts, dur, flags)
			}
		}
		return
	}
}

func relaySampleDefaults(p []byte, duration uint32) (uint32, uint32) {
	flags := binary.BigEndian.Uint32(p) & 0xffffff
	pos := 8
	if flags&1 != 0 {
		pos += 8 // base data offset
	}
	if flags&2 != 0 {
		pos += 4 // sample description index
	}
	if flags&8 != 0 && len(p) >= pos+4 {
		duration = binary.BigEndian.Uint32(p[pos:])
		pos += 4
	}
	if flags&16 != 0 {
		pos += 4 // default size
	}
	if flags&32 != 0 && len(p) >= pos+4 {
		return duration, binary.BigEndian.Uint32(p[pos:])
	}
	// A missing flag supplies no evidence that a sample is a keyframe.
	return duration, 0x10000
}

func (c *relayCopyClock) scanSamples(p []byte, dts int64, defaultDur, defaultFlags uint32) int64 {
	_, count, ok := trunFirstOffset(p) // validates the layout of all samples
	if !ok || count == 0 || count > 1_000_000 {
		return dts
	}
	flags := binary.BigEndian.Uint32(p) & 0xffffff
	pos := 8
	if flags&1 != 0 {
		pos += 4 // data offset
	}
	firstFlags := defaultFlags
	if flags&4 != 0 {
		firstFlags = binary.BigEndian.Uint32(p[pos:])
		pos += 4
	}
	if delta := dts - c.endDTS; c.endDTS > 0 && (delta < -int64(c.track.Timescale) || delta > int64(c.track.Timescale)) {
		c.haveKey = false // a timestamp discontinuity cannot lengthen a GOP
	}
	for i := uint32(0); i < count; i++ {
		dur, sampleFlags := defaultDur, defaultFlags
		if i == 0 {
			sampleFlags = firstFlags
		}
		if flags&0x100 != 0 {
			dur = binary.BigEndian.Uint32(p[pos:])
			pos += 4
		}
		if flags&0x200 != 0 {
			pos += 4 // sample size
		}
		if flags&0x400 != 0 {
			sampleFlags = binary.BigEndian.Uint32(p[pos:])
			pos += 4
		}
		pts := dts
		if flags&0x800 != 0 {
			offset := binary.BigEndian.Uint32(p[pos:])
			pos += 4
			if p[0] == 1 {
				pts += int64(int32(offset))
			} else {
				pts += int64(offset)
			}
		}
		if c.haveKey {
			c.longest = max(c.longest, pts-c.keyPTS)
		}
		if sampleFlags&0x10000 == 0 {
			c.keyPTS, c.haveKey = pts, true
		}
		dts += int64(dur)
	}
	c.endDTS = dts
	return dts
}

// ServeRelayCopyCut streams one copy run from the first unaired cut. The
// replacement can decode the opening keyframe and buffered fragments now,
// then follow the same files and clock until that input epoch ends.
func (s *Session) ServeRelayCopyCut(w http.ResponseWriter, req *http.Request, n int) {
	s.mu.Lock()
	r := s.cur
	s.mu.Unlock()
	if r == nil || !r.spec.RelayCopyChunks || n <= r.startSeg {
		http.NotFound(w, req)
		return
	}
	init, err := readMuxOutput(filepath.Join(r.spec.Dir, r.spec.InitName))
	if err != nil {
		http.NotFound(w, req)
		return
	}
	open := func(n int) (*os.File, error) {
		return openMuxOutput(filepath.Join(r.spec.Dir, SegmentName(n, ContainerFMP4)))
	}
	f, err := open(n)
	if err != nil {
		http.NotFound(w, req)
		return
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", "video/mp4")
	if _, err := w.Write(init); err != nil {
		return
	}
	flush := http.NewResponseController(w)
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for req.Context().Err() == nil {
		if _, err := io.Copy(w, f); err != nil {
			return
		}
		_ = flush.Flush()
		s.mu.Lock()
		current := s.cur == r && !r.stopped && !s.closed
		finished := r.finished
		if current {
			s.touchLocked()
		}
		s.mu.Unlock()
		if !current {
			return
		}
		next, err := open(n + 1)
		if next != nil || finished {
			// The writer may have flushed the tail since the previous read.
			_, copyErr := io.Copy(w, f)
			if next == nil {
				return
			}
			_ = f.Close()
			s.mu.Lock()
			if s.cur == r && !s.closed {
				s.lastReq = max(s.lastReq, n)
				s.pruneLocked()
			}
			s.mu.Unlock()
			f, n = next, n+1
			if copyErr != nil {
				return
			}
			continue
		}
		if !os.IsNotExist(err) {
			return
		}
		select {
		case <-req.Context().Done():
		case <-tick.C:
		}
	}
}
