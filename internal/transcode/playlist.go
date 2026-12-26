package transcode

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultSegmentDuration is the HLS segment length when a request leaves it
// unset.
const DefaultSegmentDuration = 4 * time.Second

// AudioFallbackSegmentDuration is 72 AAC frames at the fallback's 48 kHz
// output rate. Even a folded tail (less than a quarter segment) stays below
// 1.92s, leaving room for encoder priming within Vela's strict 2s limit.
const AudioFallbackSegmentDuration = 1536 * time.Millisecond

// InitSegment is the segment number ServeSegment uses for the fMP4
// initialization segment (init.mp4).
const InitSegment = -1

// InitSegmentName is the init segment's URI in media playlists.
const InitSegmentName = "init.mp4"

// MatroskaHeaderName matches Plex's segmented-Matroska initialization URI.
const MatroskaHeaderName = "header"

func initSegmentName(container string) string {
	if container == ContainerMatroska {
		return MatroskaHeaderName
	}
	return InitSegmentName
}

func hasInitSegment(container string) bool {
	return container == ContainerFMP4 || container == ContainerMatroska
}

// segmentCount is how many segments cover a span. A remainder shorter than
// a quarter segment is folded into the last segment: ffmpeg only cuts at
// hls_time boundaries, so it never produces such a sliver on its own.
func segmentCount(span, segDur time.Duration) int {
	if span <= 0 || segDur <= 0 {
		return 0
	}
	n := int(span / segDur)
	if rem := span % segDur; n == 0 || rem >= segDur/4 {
		n++
	}
	return n
}

// segmentLength is the playlist duration of segment i of n.
func segmentLength(i, n int, span, segDur time.Duration) time.Duration {
	if i < n-1 {
		return segDur
	}
	if rem := span - time.Duration(i)*segDur; rem > 0 {
		return rem
	}
	return segDur
}

// playlistBoundary writes the map at the start and any decoder reset before
// subsequent segments. Sessions can supply a different init URI at a reset.
type playlistBoundary func(*bytes.Buffer, int, bool)

func writePlaylistBoundary(b *bytes.Buffer, first, discont bool, init string) {
	if discont {
		b.WriteString("#EXT-X-DISCONTINUITY\n")
	}
	if init != "" && (first || discont) {
		fmt.Fprintf(b, "#EXT-X-MAP:URI=%q\n", init)
	}
}

func defaultPlaylistBoundary(container string, boundary []playlistBoundary) playlistBoundary {
	if len(boundary) != 0 {
		return boundary[0]
	}
	init := ""
	if hasInitSegment(container) {
		init = initSegmentName(container)
	}
	return func(b *bytes.Buffer, _ int, first bool) {
		writePlaylistBoundary(b, first, false, init)
	}
}

func mediaPlaylistWithIndependence(span, segDur time.Duration, container string, name func(n int) string, independent bool, boundary ...playlistBoundary) []byte {
	var b bytes.Buffer
	n := segmentCount(span, segDur)
	b.Grow(n * 48)
	version := 3
	if hasInitSegment(container) {
		version = 7
	}
	target := int(math.Ceil(segDur.Seconds()))
	if n > 0 {
		if last := int(math.Round(segmentLength(n-1, n, span, segDur).Seconds())); last > target {
			target = last
		}
	}
	b.WriteString("#EXTM3U\n")
	fmt.Fprintf(&b, "#EXT-X-VERSION:%d\n", version)
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", target)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	if independent {
		b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	}
	writeBoundary := defaultPlaylistBoundary(container, boundary)
	writeBoundary(&b, 0, true)
	for i := 0; i < n; i++ {
		if i > 0 {
			writeBoundary(&b, i, false)
		}
		d := segmentLength(i, n, span, segDur)
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", d.Seconds(), name(i))
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.Bytes()
}

// eventPlaylist lists the contiguous completed segments from 0, for sources
// with unknown duration. ended adds ENDLIST.
func eventPlaylist(done []int, segDur time.Duration, container string, ended bool, name func(n int) string, boundary ...playlistBoundary) []byte {
	var b bytes.Buffer
	b.Grow(len(done) * 48)
	version := 3
	if hasInitSegment(container) {
		version = 7
	}
	b.WriteString("#EXTM3U\n")
	fmt.Fprintf(&b, "#EXT-X-VERSION:%d\n", version)
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", int(math.Ceil(segDur.Seconds())))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:EVENT\n")
	writeBoundary := defaultPlaylistBoundary(container, boundary)
	writeBoundary(&b, 0, true)
	for i, n := range done {
		if n != i {
			break
		}
		if i > 0 {
			writeBoundary(&b, i, false)
		}
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", segDur.Seconds(), name(n))
	}
	if ended {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.Bytes()
}

// planPlaylist renders a Timeline as a media playlist: exact per-segment
// #EXTINF durations, the supplied target duration, and a
// #EXT-X-DISCONTINUITY (plus a fresh #EXT-X-MAP for fMP4) wherever boundary
// signals a decoder reset. With event set it renders an EVENT
// playlist of the full timeline without ENDLIST until ended, so clients
// that reload it pick up re-planned segments ahead of the playhead; with
// total==0 timelines only the first limit segments are listed.
func planPlaylist(tl *Timeline, target time.Duration, container string, name func(n int) string, boundary playlistBoundary, event, ended bool, limit int, independent bool) []byte {
	var b bytes.Buffer
	version := 3
	if hasInitSegment(container) {
		version = 7
	}
	b.WriteString("#EXTM3U\n")
	fmt.Fprintf(&b, "#EXT-X-VERSION:%d\n", version)
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", int(target.Seconds()))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	if event {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:EVENT\n")
	} else {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
		if independent {
			b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
		}
	}
	boundary(&b, 0, true)
	n := tl.Total()
	if event {
		if n == 0 {
			n = limit
		} else {
			n = min(n, limit)
		}
	}
	for i := 0; i < n; i++ {
		if i > 0 {
			boundary(&b, i, false)
		}
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", tl.Dur(i).Seconds(), name(i))
	}
	if !event || ended {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.Bytes()
}

// SegmentName is the default playlist URI of segment n: "00042.ts" or
// "00042.m4s" or "00042.mkv" (relative to index.m3u8).
func SegmentName(n int, container string) string {
	return segmentFile(n, segmentExt(container))
}

// ParseSegmentName parses a segment URI produced by SegmentName (or
// an init URI) back to its number; initialization files yield InitSegment.
func ParseSegmentName(name string) (int, bool) {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	if strings.HasPrefix(name, "g-") {
		_, rest, ok := splitMediaGeneration(name)
		if !ok {
			return 0, false
		}
		name = rest
	}
	if name == InitSegmentName || name == MatroskaHeaderName || fmp4InitVersion(name) > 0 {
		return InitSegment, true
	}
	base, ext, ok := strings.Cut(name, ".")
	if !ok || (ext != "ts" && ext != "m4s" && ext != "mkv") || base == "" {
		return 0, false
	}
	n, err := strconv.Atoi(base)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func fmp4InitVersion(name string) int {
	version, ok := strings.CutPrefix(name, "init-")
	if !ok {
		return 0
	}
	version, ok = strings.CutSuffix(version, ".mp4")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(version)
	if err != nil || n <= 0 || strconv.Itoa(n) != version {
		return 0
	}
	return n
}

// ffmpegPlaylist is what an ffmpeg run's own (EVENT) playlist says.
type ffmpegPlaylist struct {
	segments []int // completed segment numbers, in order
	entries  []ffmpegEntry
	ended    bool
}

// ffmpegEntry is one listed file with its #EXTINF duration.
type ffmpegEntry struct {
	name string // base name
	dur  time.Duration
}

// readFFmpegPlaylist parses ffmpeg's playlist. HLS temp_file entries are
// published after rename. The ssegment muxer can list a Matroska chunk
// before closing it; collectChunks checks its separate completion fence.
func readFFmpegPlaylist(path string, exited bool) (ffmpegPlaylist, error) {
	b, err := readMuxOutput(path)
	p := parseFFmpegPlaylist(b)
	if exited {
		// FFmpeg can finish successfully after Windows refuses to rename
		// its completed playlist over a reader-held destination. Only
		// after process exit can the temporary file be safely inspected.
		// Recover a complete EVENT playlist extending the published one;
		// never trust a partial write left by cancellation or a crash.
		if pending, readErr := readMuxOutput(path + ".tmp"); readErr == nil {
			q := parseFFmpegPlaylist(pending)
			valid := bytes.HasPrefix(pending, []byte("#EXTM3U")) &&
				strings.HasSuffix(strings.TrimSpace(string(pending)), "#EXT-X-ENDLIST") &&
				q.ended && len(q.entries) > 0 && len(q.entries) >= len(p.entries)
			for i, e := range q.entries {
				if e.dur <= 0 || (i > 0 && q.segments[i] <= q.segments[i-1]) ||
					(i < len(p.entries) && e != p.entries[i]) {
					valid = false
				}
			}
			if valid {
				return q, nil
			}
		}
	}
	if err != nil {
		return ffmpegPlaylist{}, err
	}
	return p, nil
}

// playlistCache is a run's last parsed ffmpeg playlist and the size and
// modification time of the file it came from. Only the run's watcher uses it.
type playlistCache struct {
	size int64
	mod  time.Time
	p    ffmpegPlaylist
	ok   bool
	off  bool // the playlist was replaced without growing: never cache it
}

// playlistEvent marks the HLS muxer's EVENT playlist (-hls_list_size 0
// -hls_playlist_type event). Ether always writes it with temp_file, so each
// version replaces the file whole and has one more entry than the last.
var playlistEvent = []byte("\n#EXT-X-PLAYLIST-TYPE:EVENT\n")

// readPlaylist returns the run's ffmpeg playlist. A run is polled for its
// whole life, paused or not, and re-parsing an unchanged EVENT playlist on
// every poll cost time proportional to how far the run had got. So an EVENT
// playlist is parsed again only when its size or modification time changes:
// it is replaced whole (temp_file) and grows with every version. Other
// playlists are read on every poll: a finite live window (-hls_list_size N)
// can keep its size from one version to the next, and the Matroska segment
// list has no EVENT marker. The first EVENT read seeds the cache; a later
// EVENT version that is read and did not grow turns the cache off for the
// run. An exited run always reads the final file.
func (r *run) readPlaylist(path string, exited bool) (ffmpegPlaylist, error) {
	if exited || r.playlist.off {
		r.playlist.ok, r.playlist.p = false, ffmpegPlaylist{}
		return readFFmpegPlaylist(path, exited)
	}
	if r.playlist.ok {
		if st, err := os.Stat(path); err == nil && st.Size() == r.playlist.size && st.ModTime().Equal(r.playlist.mod) {
			return r.playlist.p, nil
		}
	}
	prev := r.playlist
	r.playlist = playlistCache{}
	f, err := openMuxOutput(path)
	if err != nil {
		return ffmpegPlaylist{}, err
	}
	st, statErr := f.Stat()
	b, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return ffmpegPlaylist{}, err
	}
	p := parseFFmpegPlaylist(b)
	switch {
	case statErr != nil || int64(len(b)) != st.Size() || p.ended || !bytes.Contains(b, playlistEvent):
	case prev.ok && st.Size() <= prev.size:
		r.playlist.off = true
	default:
		r.playlist = playlistCache{size: st.Size(), mod: st.ModTime(), p: p, ok: true}
	}
	return p, nil
}

func parseFFmpegPlaylist(b []byte) ffmpegPlaylist {
	var p ffmpegPlaylist
	var dur time.Duration
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
		case line == "#EXT-X-ENDLIST":
			p.ended = true
		case strings.HasPrefix(line, "#EXTINF:"):
			v, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f >= 0 && f < 1e6 {
				dur = time.Duration(f * float64(time.Second))
			}
		case strings.HasPrefix(line, "#"):
		default:
			if n, ok := ParseSegmentName(line); ok && n >= 0 {
				p.segments = append(p.segments, n)
				name := line
				if i := strings.LastIndexAny(name, `/\`); i >= 0 {
					name = name[i+1:]
				}
				p.entries = append(p.entries, ffmpegEntry{name: name, dur: dur})
			}
			dur = 0
		}
	}
	return p
}
