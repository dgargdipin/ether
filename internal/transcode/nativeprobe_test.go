package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// The fixtures were muxed by ffmpeg and the .ffprobe.json files are the
// bundled ffprobe's output for them, so native probing is held to what the
// ffprobe path reported.
func TestProbeSourceMatchesRecordedFFprobe(t *testing.T) {
	var files []string
	for _, ext := range []string{"mkv", "mp4", "mov"} {
		more, _ := filepath.Glob("testdata/nativeprobe/*." + ext)
		files = append(files, more...)
	}
	if len(files) == 0 {
		t.Fatal("no fixtures")
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			raw, err := os.ReadFile(strings.TrimSuffix(f, filepath.Ext(f)) + ".ffprobe.json")
			if err != nil {
				t.Fatal(err)
			}
			want, err := ParseProbe(raw)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			want.Size = int64(len(data))
			got, err := ProbeSource(context.Background(), bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatalf("ProbeSource: %v", err)
			}
			if got.Container == "mp4" || got.Container == "mov" {
				// These small recorded files use 32-bit offsets; only the faststart
				// fixture places the movie header before media payload.
				optimized := filepath.Base(f) == "h264_aac_movtext_faststart.mp4"
				if got.Has64bitOffsets == nil || *got.Has64bitOffsets || got.OptimizedForStreaming == nil || *got.OptimizedForStreaming != optimized {
					t.Fatalf("native container flags: offsets=%v optimized=%v wantoptimized%v", got.Has64bitOffsets, got.OptimizedForStreaming, optimized)
				}
			}
			// The recorded ffprobe JSON has no container byte map.
			span := got.StartupMedia
			if span.Start <= 0 || span.End <= span.Start || span.End > int64(len(data)) {
				t.Fatalf("invalid native startup media bounds: %+v (file size %d)", span, len(data))
			}
			if got.Container == "mkv" && (span.End-span.Start < 4 ||
				binary.BigEndian.Uint32(data[span.Start:span.Start+4]) != mkvCluster) {
				t.Fatalf("native startup media does not begin at a Matroska Cluster: %+v", span)
			}
			got.StartupMedia = core.MediaByteSpan{}
			got.Has64bitOffsets, got.OptimizedForStreaming = nil, nil
			normalizeForNative(want, got)
			// libavformat derives MP4 durations and bitrates from edit
			// lists and the longest stream; tolerate rounding there.
			if d := want.Duration - got.Duration; d > -50*time.Millisecond && d < 50*time.Millisecond {
				want.Duration = got.Duration
				want.BitrateKbps = got.BitrateKbps
			}
			for i := range want.Streams {
				tolerance := 0.02
				if want.Streams[i].Type == "audio" {
					tolerance = 0.06 // encoder priming in the audio edit list
				}
				if i < len(got.Streams) && closeTo(want.Streams[i].BitrateKbps, got.Streams[i].BitrateKbps, tolerance) {
					want.Streams[i].BitrateKbps = got.Streams[i].BitrateKbps
				}
			}
			w, _ := json.MarshalIndent(want, "", " ")
			g, _ := json.MarshalIndent(got, "", " ")
			if string(w) != string(g) {
				t.Errorf("native probe differs from ffprobe\nffprobe: %s\nnative:  %s", w, g)
			}
		})
	}
}

func TestMP4ProbePublishesContainerFacts(t *testing.T) {
	check := func(name string, index int, tag, pix, timeBase string, nal int, rate float64, title string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("testdata", "nativeprobe", name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := ProbeSource(context.Background(), bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		if index >= len(got.Streams) {
			t.Fatalf("%s stream %d missing", name, index)
		}
		s := got.Streams[index]
		if s.CodecTag != tag || s.PixelFormat != pix || s.TimeBase != timeBase || s.Title != title {
			t.Fatalf("%s stream %d tag=%q pix=%q time=%q title=%q", name, index, s.CodecTag, s.PixelFormat, s.TimeBase, s.Title)
		}
		if nal == 0 {
			if s.NALLengthSize != nil {
				t.Fatalf("%s stream %d nal %v", name, index, *s.NALLengthSize)
			}
		} else if s.NALLengthSize == nil || *s.NALLengthSize != nal {
			t.Fatalf("%s stream %d nal %v", name, index, s.NALLengthSize)
		}
		if rate == 0 {
			if s.AverageFrameRate != nil || s.ReferenceFrameRate != nil {
				t.Fatalf("%s stream %d has a frame rate", name, index)
			}
		} else if s.AverageFrameRate == nil || s.ReferenceFrameRate == nil || *s.AverageFrameRate != rate || *s.ReferenceFrameRate != rate {
			t.Fatalf("%s stream %d rates %v %v", name, index, s.AverageFrameRate, s.ReferenceFrameRate)
		}
		if index == 0 {
			if s.ReferenceFrames == nil || *s.ReferenceFrames < 1 {
				t.Fatalf("%s video missing reference frames", name)
			}
		} else if s.ReferenceFrames != nil {
			t.Fatalf("%s stream %d invented ref frames %d", name, index, *s.ReferenceFrames)
		}
	}
	check("h264_aac_movtext_faststart.mp4", 0, "avc1", "yuv420p", "1/24000", 4, 24000.0/1001, "")
	check("h264_aac_movtext_faststart.mp4", 1, "mp4a", "", "1/48000", 0, 0, "")
	check("hevc_hdr10_eac3_ac3_moovtail.mp4", 0, "hvc1", "yuv420p10le", "1/12288", 0, 24, "")
	check("hevc_hdr10_eac3_ac3_moovtail.mp4", 2, "ac-3", "", "1/48000", 0, 0, "")
}

func TestMP4ProbeLeavesVariableTimingUnrated(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "nativeprobe", "h264_aac_movtext_faststart.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	stts := bytes.Index(data, []byte("stts"))
	if stts < 4 {
		t.Fatal("no stts")
	}
	stts -= 4
	old := int(binary.BigEndian.Uint32(data[stts:]))
	if old != 24 {
		t.Fatalf("video stts size %d", old)
	}
	next := make([]byte, 32)
	binary.BigEndian.PutUint32(next[0:], 32)
	copy(next[4:], "stts")
	binary.BigEndian.PutUint32(next[12:], 2)
	binary.BigEndian.PutUint32(next[16:], 6)
	binary.BigEndian.PutUint32(next[20:], 1001)
	binary.BigEndian.PutUint32(next[24:], 6)
	binary.BigEndian.PutUint32(next[28:], 2002)
	rewritten := append(append(append([]byte{}, data[:stts]...), next...), data[stts+old:]...)
	for _, at := range boxAncestors(data, stts+8) {
		if at == stts {
			continue
		}
		binary.BigEndian.PutUint32(rewritten[at:], binary.BigEndian.Uint32(rewritten[at:])+8)
	}
	got, err := ProbeSource(context.Background(), bytes.NewReader(rewritten), int64(len(rewritten)))
	if err != nil {
		t.Fatal(err)
	}
	video := got.Streams[0]
	if video.AverageFrameRate != nil || video.ReferenceFrameRate != nil {
		t.Fatalf("variable timing published rates %v %v", video.AverageFrameRate, video.ReferenceFrameRate)
	}
	if video.FrameRate != 22.132 {
		t.Fatalf("average clock = %v", video.FrameRate)
	}
	if video.CodecTag != "avc1" || video.NALLengthSize == nil || *video.NALLengthSize != 4 {
		t.Fatalf("container facts dropped: %+v", video)
	}
}

func TestMP4ProbeRejectsTruncatedBoxesAndParameterSets(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "nativeprobe", "h264_aac_movtext_faststart.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	reject := func(name string, b []byte) {
		t.Helper()
		_, err := ProbeSource(context.Background(), bytes.NewReader(b), int64(len(b)))
		if !errors.Is(err, ErrProbeIncomplete) {
			t.Errorf("%s: err = %v, want ErrProbeIncomplete", name, err)
		}
	}
	reject("short file", data[:20])
	cut := append([]byte(nil), data...)
	binary.BigEndian.PutUint32(cut[0:], 80)
	reject("short moov", cut)
	empty := append([]byte(nil), data...)
	stts := bytes.Index(empty, []byte("stts"))
	binary.BigEndian.PutUint32(empty[stts+8:], 0)
	reject("stts with no runs", empty)
	short := append([]byte(nil), data...)
	avc := bytes.Index(short, []byte("avcC"))
	binary.BigEndian.PutUint32(short[avc-4:], 14)
	reject("truncated avcC", short)
}

func boxAncestors(b []byte, point int) []int {
	var out []int
	var walk func(start, end int)
	walk = func(start, end int) {
		for off := start; off+8 <= end; {
			size := int(binary.BigEndian.Uint32(b[off:]))
			if size < 8 || off+size > len(b) {
				return
			}
			if off < point && point < off+size {
				out = append(out, off)
				walk(off+8, off+size)
				return
			}
			off += size
		}
	}
	walk(0, len(b))
	return out
}

// normalizeForNative removes the facts native probing deliberately leaves
// to later enrichment: frame-header audio bitrates and the DTS/TrueHD/E-AC-3
// profiles that need audio packets, plus ffprobe's "unknown" transfer.
func normalizeForNative(want, got *core.MediaInfo) {
	if got.FormatStartTime == nil {
		want.FormatStartTime = nil
	}
	// ffprobe does not report the Matroska TrackNumber the native probe reads.
	for i := range got.Streams {
		got.Streams[i].ContainerTrackID = 0
	}
	for i := range want.Streams {
		w := &want.Streams[i]
		// Native probing does not yet report these ffprobe dispositions. Keep
		// comparing each one whenever native probing starts supplying it.
		if i < len(got.Streams) {
			g := &got.Streams[i]
			if g.ChromaLocation == "" {
				w.ChromaLocation = ""
			}
			if g.VideoDelay == nil {
				w.VideoDelay = nil
			}
			if g.AverageFrameRate == nil {
				w.AverageFrameRate = nil
			}
			if g.ReferenceFrameRate == nil {
				w.ReferenceFrameRate = nil
			}
			if g.DisplayAspectRatio == "" {
				w.DisplayAspectRatio = ""
			}
			if g.PixelFormat == "" {
				w.PixelFormat = ""
			}
			if g.CodecTag == "" {
				w.CodecTag = ""
			}
			if g.CodecLongName == "" {
				w.CodecLongName = ""
			}
			if g.TimeBase == "" {
				w.TimeBase = ""
			}
			if g.FieldOrder == "" {
				w.FieldOrder = ""
			}
			if g.NALLengthSize == nil {
				w.NALLengthSize = nil
			}
			if g.ReferenceFrames == nil {
				w.ReferenceFrames = nil
			} else if w.ReferenceFrames == nil {
				// ffprobe 8.1.3 omits refs. SPS reference frames are checked
				// on the container-fact fixtures instead of this recording.
				g.ReferenceFrames = nil
			}
			if g.BitsPerRawSample == nil {
				w.BitsPerRawSample = nil
			}
			if g.ProbedLevel == nil {
				w.ProbedLevel = nil
			}
			if g.ProbedInterlaced == nil {
				w.ProbedInterlaced = nil
			}
			if g.DolbyVisionConfigurationPresent == nil {
				w.DolbyVisionConfigurationPresent = nil
			}
			if g.DolbyVisionBLCompatibilityIDPresent == nil {
				w.DolbyVisionBLCompatibilityIDPresent = nil
			}
			if g.ProbedDolbyVisionProfile == nil {
				w.ProbedDolbyVisionProfile = nil
			}
			if g.ProbedDolbyVisionLevel == nil {
				w.ProbedDolbyVisionLevel = nil
			}
			if got.Streams[i].DefaultDisposition == nil {
				w.DefaultDisposition = nil
			}
			if got.Streams[i].ForcedDisposition == nil {
				w.ForcedDisposition = nil
			}
			if got.Streams[i].HearingImpaired == nil {
				w.HearingImpaired = nil
			}
			if got.Streams[i].Original == nil {
				w.Original = nil
			}
			if got.Streams[i].VisualImpaired == nil {
				w.VisualImpaired = nil
			}
			if got.Streams[i].Commentary == nil {
				w.Commentary = nil
			}
			if got.Streams[i].Dub == nil {
				w.Dub = nil
			}
		}
		if w.ColorTransfer == "unknown" {
			w.ColorTransfer = ""
		}
		if i >= len(got.Streams) || w.Type != "audio" {
			continue
		}
		if got.Streams[i].BitrateKbps == 0 {
			w.BitrateKbps = 0
		}
		switch w.Codec {
		case "dts", "truehd", "eac3":
			if got.Streams[i].Profile == "" {
				w.Profile = ""
			}
		}
	}
}

func TestProbeSourceReadsColourFromSPSWithoutTrackColour(t *testing.T) {
	for file, want := range map[string]string{
		"hevc_hdr10_eac3_ac3_ass.mkv":   "smpte2084",
		"hevc_hlg_dts.mkv":              "arib-std-b67",
		"h264hi10_truehd_flac_opus.mkv": "", // VUI says unspecified; only the track Colour says bt709
	} {
		data, err := os.ReadFile(filepath.Join("testdata/nativeprobe", file))
		if err != nil {
			t.Fatal(err)
		}
		tracks := fixtureTracks(t, data)
		for _, tr := range tracks {
			if tr.kind != 1 {
				continue
			}
			tr.transfer = 0 // as if the muxer wrote no Colour element
			si, ok, err := tr.stream(0)
			if err != nil || !ok {
				t.Fatalf("%s: stream: %v %v", file, ok, err)
			}
			if si.ColorTransfer != want {
				t.Errorf("%s: SPS transfer = %q, want %q", file, si.ColorTransfer, want)
			}
		}
	}
}

func fixtureTracks(t *testing.T, data []byte) []mkvTrack {
	t.Helper()
	s := &nativeSource{ctx: context.Background(), src: bytes.NewReader(data), size: int64(len(data)), head: data, left: nativeReadBudget}
	_, _, end, err := s.header(0, s.size)
	if err != nil {
		t.Fatal(err)
	}
	_, segStart, segEnd, err := s.header(end, s.size)
	if err != nil {
		t.Fatal(err)
	}
	for off := segStart; off < segEnd; {
		id, start, stop, err := s.header(off, segEnd)
		if err != nil {
			t.Fatal(err)
		}
		if id == mkvTracks {
			tracks, err := mkvTracksOf(data[start:stop])
			if err != nil {
				t.Fatal(err)
			}
			return tracks
		}
		off = stop
	}
	t.Fatal("no Tracks")
	return nil
}

// --- synthetic Matroska -----------------------------------------------------

func ebmlID(id uint64) []byte {
	var b []byte
	for id > 0 {
		b = append([]byte{byte(id)}, b...)
		id >>= 8
	}
	return b
}

func el(id uint64, body ...[]byte) []byte {
	payload := bytes.Join(body, nil)
	size := make([]byte, 8)
	binary.BigEndian.PutUint64(size, uint64(len(payload)))
	size[0] = 0x01
	return append(append(ebmlID(id), size...), payload...)
}

func elUnknown(id uint64, body ...[]byte) []byte {
	return append(append(ebmlID(id), 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff), bytes.Join(body, nil)...)
}

func elU(id, v uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, v)
	return el(id, b)
}

func elF(id uint64, v float64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, math.Float64bits(v))
	return el(id, b)
}

func elS(id uint64, s string) []byte { return el(id, []byte(s)) }

func fixturePrivate(t *testing.T, file, codec string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata/nativeprobe", file))
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range fixtureTracks(t, data) {
		if tr.codecID == codec {
			return tr.private
		}
	}
	t.Fatalf("%s has no %s", file, codec)
	return nil
}

type metaCountingReader struct {
	r     *bytes.Reader
	reads atomic.Int32
	far   atomic.Int32 // reads beyond the head window
}

func (c *metaCountingReader) ReadMetadataAtContext(_ context.Context, p []byte, off int64) (int, error) {
	c.reads.Add(1)
	if off+int64(len(p)) > nativeHeadBytes {
		c.far.Add(1)
	}
	return c.r.ReadAt(p, off)
}

func (c *metaCountingReader) ReadAt(p []byte, off int64) (int, error) {
	return 0, errors.New("native probe must use metadata reads")
}

func TestProbeSourceFollowsSeekHeadPastAttachments(t *testing.T) {
	hvcc := fixturePrivate(t, "hevc_hdr10_eac3_ac3_ass.mkv", "V_MPEGH/ISO/HEVC")
	dovi := []byte{1, 0, 8 << 1, 6<<3 | 0x5, 0x10} // profile 8, level 6, rpu+bl, compat 1
	tracks := el(mkvTracks,
		el(mkvTrackEntry, elU(mkvTrackNumber, 1), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MPEGH/ISO/HEVC"),
			el(mkvCodecPrivate, hvcc), elU(mkvDefaultDur, 41708333),
			el(mkvVideo, elU(mkvPixelWidth, 3840), elU(mkvPixelHeight, 2160)),
			el(mkvAddMapping, elU(mkvAddIDType, 0x64766343), el(mkvAddIDExtra, dovi))),
		// A complex track takes no stream index in ffmpeg.
		el(mkvTrackEntry, elU(mkvTrackNumber, 2), elU(mkvTrackType, 3), elS(mkvCodecID, "V_COMPLEX")),
		// A metadata track takes an index but is not reported.
		el(mkvTrackEntry, elU(mkvTrackNumber, 3), elU(mkvTrackType, 0x21), elS(mkvCodecID, "D_WEBVTT/METADATA")),
		el(mkvTrackEntry, elU(mkvTrackNumber, 4), elU(mkvTrackType, 2), elS(mkvCodecID, "A_EAC3"),
			elU(mkvFlagDefault, 0), elS(mkvLanguageBCP, "fr-CA"),
			el(mkvAudio, elF(mkvSampling, 48000), elU(mkvChannels, 8))),
	)
	info := el(mkvInfo, elU(mkvTimecodeScl, 1000000), elF(mkvDuration, 5_400_000))
	attachments := el(0x1941a469, make([]byte, 600<<10)) // fonts before the media
	// Segment layout: SeekHead, Info, Attachments, Tracks, Cluster.
	sh := seekHeadFor(0, 0)
	tracksPos := uint64(len(sh) + len(info) + len(attachments))
	sh = seekHeadFor(tracksPos, uint64(len(sh)))
	body := bytes.Join([][]byte{sh, info, attachments, tracks, el(mkvCluster, make([]byte, 1024))}, nil)
	file := append(el(mkvEBML, elS(mkvDocType, "matroska")), elUnknown(mkvSegment, body)...)

	src := &metaCountingReader{r: bytes.NewReader(file)}
	got, err := ProbeSource(context.Background(), src, int64(len(file)))
	if err != nil {
		t.Fatalf("ProbeSource: %v", err)
	}
	if got.Duration != 90*time.Minute {
		t.Errorf("duration = %v", got.Duration)
	}
	if len(got.Streams) != 2 {
		t.Fatalf("streams = %+v", got.Streams)
	}
	v, a := got.Streams[0], got.Streams[1]
	if v.Index != 0 || v.Codec != "hevc" || v.Profile != "Main 10" || v.BitDepth != 10 || v.ColorTransfer != "smpte2084" || v.FrameRate != 23.976 {
		t.Errorf("video = %+v", v)
	}
	if !v.DolbyVision || v.DolbyVisionConfigurationPresent == nil || !*v.DolbyVisionConfigurationPresent || v.DolbyVisionProfile != 8 || v.DolbyVisionLevel != 6 || v.DolbyVisionCompatibilityID != 1 ||
		v.DolbyVisionBLPresent == nil || !*v.DolbyVisionBLPresent || v.DolbyVisionELPresent == nil || *v.DolbyVisionELPresent || v.DolbyVisionVersion != "1.0" {
		t.Errorf("dolby vision = %+v", v)
	}
	if a.Index != 2 || a.Codec != "eac3" || a.Channels != 8 || a.ChannelLayout != "7.1" || a.SampleRate != 48000 || a.Default || a.Language != "fre" {
		t.Errorf("audio = %+v", a)
	}
	if far := src.far.Load(); far != 2 {
		t.Errorf("reads past the head = %d, want 2 (Tracks header and body)", far)
	}
}

func seekHeadFor(tracksPos, infoPos uint64) []byte {
	return el(mkvSeekHead,
		el(mkvSeek, el(mkvSeekID, ebmlID(mkvTracks)), elU(mkvSeekPosition, tracksPos)),
		el(mkvSeek, el(mkvSeekID, ebmlID(mkvInfo)), elU(mkvSeekPosition, infoPos)))
}

func TestProbeSourceSkipsLargeUnneededMP4Boxes(t *testing.T) {
	data, err := os.ReadFile("testdata/nativeprobe/h264_aac_movtext_faststart.mp4")
	if err != nil {
		t.Fatal(err)
	}
	boxes, err := readBoxes(data, 0, len(data))
	if err != nil {
		t.Fatal(err)
	}
	padding := mkBox("free", make([]byte, nativeReadBudget))
	var padded []byte
	for _, box := range boxes {
		if box.typ == "moov" {
			tracks, err := readBoxes(data, box.start+box.hdr, box.end)
			if err != nil {
				t.Fatal(err)
			}
			payload := bytes.Clone(box.payload(data))
			// Inserting padding before mdat moves every chunk in this fixture.
			for _, track := range tracks {
				table, ok := path(data, track, "mdia", "minf", "stbl", "stco")
				if !ok {
					continue
				}
				base := box.start + box.hdr
				for offset := table.start + table.hdr + 8 - base; offset < table.end-base; offset += 4 {
					value := binary.BigEndian.Uint32(payload[offset:])
					binary.BigEndian.PutUint32(payload[offset:], value+uint32(len(padding)))
				}
			}
			padded = append(padded, mkBox("moov", padding, payload)...)
		} else {
			padded = append(padded, data[box.start:box.end]...)
		}
	}
	// A trailing box must not count as media delivery.
	padded = append(padded, mkBox("free", []byte("trailer"))...)
	started := time.Now()
	want, err := ProbeSource(t.Context(), bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if want.StartupMedia != (core.MediaByteSpan{Start: 3056, End: 30665}) {
		t.Fatalf("control startup media = %+v", want.StartupMedia)
	}
	got, err := ProbeHeader(t.Context(), bytes.NewReader(padded), int64(len(padded)), DefaultHeaderProbeBudget)
	if err != nil {
		t.Fatalf("probe of large moov: %v", err)
	}
	want.Size, want.BitrateKbps = got.Size, got.BitrateKbps
	want.StartupMedia.Start += int64(len(padding))
	want.StartupMedia.End += int64(len(padding))
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if !bytes.Equal(wantJSON, gotJSON) {
		t.Fatalf("large MP4 changed probe facts\nwant: %s\n got: %s", wantJSON, gotJSON)
	}
	t.Logf("container facts with %d bytes of padding took %s including the control probe", nativeReadBudget, time.Since(started))
}

func TestProbeSourceDefersToFFprobe(t *testing.T) {
	avcc := fixturePrivate(t, "h264_aac_srt_chapters.mkv", "V_MPEG4/ISO/AVC")
	video := func(extra ...[]byte) []byte {
		fields := [][]byte{elU(mkvTrackNumber, 1), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MPEG4/ISO/AVC"),
			el(mkvCodecPrivate, avcc), elU(mkvDefaultDur, 40000000),
			el(mkvVideo, elU(mkvPixelWidth, 128), elU(mkvPixelHeight, 72))}
		return el(mkvTrackEntry, append(fields, extra...)...)
	}
	file := func(info []byte, entries ...[]byte) []byte {
		return append(el(mkvEBML, elS(mkvDocType, "matroska")), el(mkvSegment, info, el(mkvTracks, entries...))...)
	}
	info := el(mkvInfo, elF(mkvDuration, 1000))
	for name, data := range map[string][]byte{
		"not matroska":     []byte("RIFF....AVI LIST"),
		"no duration":      file(el(mkvInfo, elU(mkvTimecodeScl, 1000000)), video()),
		"no frame rate":    file(info, el(mkvTrackEntry, elU(mkvTrackNumber, 1), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MPEG4/ISO/AVC"), el(mkvCodecPrivate, avcc), el(mkvVideo, elU(mkvPixelWidth, 128), elU(mkvPixelHeight, 72)))),
		"vfw video":        file(info, el(mkvTrackEntry, elU(mkvTrackNumber, 1), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MS/VFW/FOURCC"), elU(mkvDefaultDur, 40000000), el(mkvVideo, elU(mkvPixelWidth, 128), elU(mkvPixelHeight, 72)))),
		"encrypted":        file(info, video(el(mkvEncodings, el(mkvEncoding, elU(mkvEncType, 1))))),
		"truncated dovi":   file(info, video(el(mkvAddMapping, elU(mkvAddIDType, 0x64766343), el(mkvAddIDExtra, []byte{1})))),
		"acm audio":        file(info, video(), el(mkvTrackEntry, elU(mkvTrackNumber, 2), elU(mkvTrackType, 2), elS(mkvCodecID, "A_MS/ACM"))),
		"unknown subtitle": file(info, video(), el(mkvTrackEntry, elU(mkvTrackNumber, 2), elU(mkvTrackType, 0x11), elS(mkvCodecID, "S_KATE"))),
		"audio only":       file(info, el(mkvTrackEntry, elU(mkvTrackNumber, 1), elU(mkvTrackType, 2), elS(mkvCodecID, "A_AC3"), el(mkvAudio, elF(mkvSampling, 48000), elU(mkvChannels, 2)))),
	} {
		_, err := ProbeSource(context.Background(), bytes.NewReader(data), int64(len(data)))
		if !errors.Is(err, ErrProbeIncomplete) {
			t.Errorf("%s: err = %v, want ErrProbeIncomplete", name, err)
		}
	}
	// Fragmented MP4 keeps its sample tables in moof boxes.
	frag, err := os.ReadFile("testdata/nativeprobe/h264_aac_fragmented.defer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ProbeSource(context.Background(), bytes.NewReader(frag), int64(len(frag))); !errors.Is(err, ErrProbeIncomplete) {
		t.Errorf("fragmented mp4: err = %v, want ErrProbeIncomplete", err)
	}
	// The same file with a frame rate is accepted.
	ok := file(info, video())
	if _, err := ProbeSource(context.Background(), bytes.NewReader(ok), int64(len(ok))); err != nil {
		t.Fatalf("control: %v", err)
	}
}

type coldMKVTail struct {
	*bytes.Reader
	t       *testing.T
	coldOff int64
	timeout bool
}

func (r *coldMKVTail) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off >= r.coldOff && core.IsPlaybackProbe(ctx) {
		if _, ok := ctx.Deadline(); !ok {
			r.t.Error("optional tail read has no deadline")
		}
		r.timeout = true
		return 0, context.DeadlineExceeded
	}
	return r.ReadAt(p, off)
}

func TestProbeTrailerFillsTailChaptersAndTrackBitrates(t *testing.T) {
	avcc := fixturePrivate(t, "h264_aac_srt_chapters.mkv", "V_MPEG4/ISO/AVC")
	tracks := el(mkvTracks,
		el(mkvTrackEntry, elU(mkvTrackNumber, 1), elU(mkvTrackUID, 77), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MPEG4/ISO/AVC"),
			el(mkvCodecPrivate, avcc), elU(mkvDefaultDur, 40000000), el(mkvVideo, elU(mkvPixelWidth, 128), elU(mkvPixelHeight, 72))),
		el(mkvTrackEntry, elU(mkvTrackNumber, 2), elU(mkvTrackUID, 78), elU(mkvTrackType, 2), elS(mkvCodecID, "A_AC3"),
			el(mkvAudio, elF(mkvSampling, 48000), elU(mkvChannels, 6))))
	info := el(mkvInfo, elF(mkvDuration, 60000))
	cluster := el(mkvCluster, make([]byte, 300<<10))
	chapters := el(mkvChapters, el(mkvEdition,
		el(mkvChapterAtom, elU(mkvChapterUID, 5), elU(mkvChapterStart, 0), el(mkvChapDisplay, elS(mkvChapString, "Intro"))),
		el(mkvChapterAtom, elU(mkvChapterUID, 6), elU(mkvChapterStart, uint64(20*time.Second)), el(mkvChapDisplay, elS(mkvChapString, "Credits")))))
	tag := func(uid uint64, bps string) []byte {
		return el(mkvTag, el(mkvTargets, elU(mkvTagTrackUID, uid)), el(mkvSimpleTag, elS(mkvTagName, "BPS"), elS(mkvTagString, bps)))
	}
	tags := el(mkvTags, tag(77, "4800000"), tag(78, "640000"))
	pre := func(sh []byte) int { return len(sh) + len(info) + len(tracks) + len(cluster) }
	seek := func(chap, tg uint64) []byte {
		return el(mkvSeekHead,
			el(mkvSeek, el(mkvSeekID, ebmlID(mkvChapters)), elU(mkvSeekPosition, chap)),
			el(mkvSeek, el(mkvSeekID, ebmlID(mkvTags)), elU(mkvSeekPosition, tg)))
	}
	sh := seek(0, 0)
	sh = seek(uint64(pre(sh)), uint64(pre(sh)+len(chapters)))
	data := append(el(mkvEBML, elS(mkvDocType, "matroska")), el(mkvSegment, sh, info, tracks, cluster, chapters, tags)...)

	m, err := ProbeSource(context.Background(), bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Chapters) != 0 || m.ChaptersProbed {
		t.Fatalf("tail chapters read on the Play path: %+v", m.Chapters)
	}
	if !ProbeTrailer(context.Background(), bytes.NewReader(data), int64(len(data)), m) {
		t.Fatal("ProbeTrailer reported no change")
	}
	want := []core.Chapter{{ID: 5, Title: "Intro", End: 20 * time.Second}, {ID: 6, Title: "Credits", Start: 20 * time.Second, End: time.Minute}}
	if !m.ChaptersProbed || len(m.Chapters) != 2 || m.Chapters[0] != want[0] || m.Chapters[1] != want[1] {
		t.Errorf("chapters = %+v", m.Chapters)
	}
	if m.Streams[0].BitrateKbps != 4800 || m.Streams[1].BitrateKbps != 640 {
		t.Errorf("bitrates = %d/%d", m.Streams[0].BitrateKbps, m.Streams[1].BitrateKbps)
	}

	cold := &coldMKVTail{Reader: bytes.NewReader(data), t: t, coldOff: int64(len(data) - len(tags))}
	startup, err := ProbeSource(core.WithPlaybackProbe(t.Context()), cold, int64(len(data)))
	if err != nil || startup == nil || startup.Video() == nil || !cold.timeout {
		t.Fatalf("cold tail prevented usable startup headers: info=%+v err=%v", startup, err)
	}
	if startup.Streams[0].BitrateKbps != 0 || startup.ChaptersProbed {
		t.Fatalf("startup published unmeasured trailer facts: %+v", startup)
	}
	if !ProbeTrailer(t.Context(), cold, int64(len(data)), startup) ||
		startup.Streams[0].BitrateKbps != 4800 || startup.Streams[1].BitrateKbps != 640 || !startup.ChaptersProbed {
		t.Fatalf("trailer did not finish deferred facts: %+v", startup)
	}
}

func TestBitReaderRejectsTruncatedParameterSets(t *testing.T) {
	sps := []byte{0x42, 0x01, 0x01, 0x02, 0x20}
	if _, err := hevcSPS(sps); err == nil {
		t.Error("truncated HEVC SPS accepted")
	}
	if _, err := avcSPS([]byte{0x67, 0x64, 0x00}); err == nil {
		t.Error("truncated AVC SPS accepted")
	}
	if got := rbsp([]byte{0, 0, 3, 1, 0, 0, 3}); !bytes.Equal(got, []byte{0, 0, 1, 0, 0}) {
		t.Errorf("rbsp = % x", got)
	}
}

func closeTo(a, b int, frac float64) bool {
	d := math.Abs(float64(a - b))
	return d <= 1 || d <= frac*math.Max(float64(a), float64(b))
}

func TestMatroskaLanguageMatchesLibavformat(t *testing.T) {
	for _, c := range []struct {
		track mkvTrack
		want  string
	}{
		{mkvTrack{language: "eng", hasLanguage: true, bcp47: "en-US"}, "eng"},
		// mkvmerge writes both legacy Language="por" and LanguageBCP47="pt-BR":
		// keep the regional tag when its primary matches so pt-BR vs pt-PT works.
		{mkvTrack{language: "por", hasLanguage: true, bcp47: "pt-BR"}, "pt-br"},
		{mkvTrack{language: "por", hasLanguage: true, bcp47: "pt-PT"}, "pt-pt"},
		{mkvTrack{language: "chi", hasLanguage: true, bcp47: "zh-Hant-TW"}, "zh-tw"},
		{mkvTrack{language: "und", hasLanguage: true, bcp47: "pt-BR"}, "pt-br"},
		// Contradictory primary still yields to legacy Language (matching libavformat).
		{mkvTrack{language: "eng", hasLanguage: true, bcp47: "pt-BR"}, "eng"},
		// BCP47-only pt-BR keeps its region via langtag ("pt-br", not the
		// generic legacy "por"): regional preferences depend on it.
		{mkvTrack{language: "eng", bcp47: "pt-BR"}, "pt-br"},
		// Script is parsed, not read as region: zh-Hant-TW => zh-tw.
		{mkvTrack{bcp47: "zh-Hant-TW"}, "zh-tw"},
		// Primary "x" is not a language: garbage BCP47 keeps the legacy.
		{mkvTrack{language: "eng", hasLanguage: true, bcp47: "x-klingon"}, "eng"},
		{mkvTrack{language: "und", hasLanguage: true}, ""},
	} {
		c.track.kind, c.track.codecID, c.track.channels, c.track.sampling = 2, "A_AC3", 2, 48000
		si, ok, err := c.track.stream(1)
		if err != nil || !ok || si.Language != c.want {
			t.Errorf("%+v: language %q (ok %v, err %v), want %q", c.track, si.Language, ok, err, c.want)
		}
	}
	for in, want := range map[string]string{"pt-br": "por", "zh-tw": "chi", "eng": "eng", "": ""} {
		if got := mp4Language(in); got != want {
			t.Errorf("mp4Language(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProbeSourceDerivesMKVBitratesWithoutTags(t *testing.T) {
	avcc := fixturePrivate(t, "h264_aac_srt_chapters.mkv", "V_MPEG4/ISO/AVC")
	tracks := el(mkvTracks,
		el(mkvTrackEntry, elU(mkvTrackNumber, 1), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MPEG4/ISO/AVC"),
			el(mkvCodecPrivate, avcc), elU(mkvDefaultDur, 40000000), el(mkvVideo, elU(mkvPixelWidth, 128), elU(mkvPixelHeight, 72))),
		el(mkvTrackEntry, elU(mkvTrackNumber, 2), elU(mkvTrackType, 2), elS(mkvCodecID, "A_AC3"),
			el(mkvAudio, elF(mkvSampling, 48000), elU(mkvChannels, 6))))
	frame := bytes.Repeat([]byte{0}, 2560)
	copy(frame, []byte{0x0b, 0x77, 0x00, 0x00, 0x24})
	// Track 2, timecode 0, fixed-size lacing, one frame.
	block := append([]byte{0x82, 0x00, 0x00, 0x84, 0x00}, frame...)
	// The void keeps the container rate above the 640 kbps audio frame.
	cluster := el(mkvCluster, el(mkvSimpleBlock, block), el(0xec, bytes.Repeat([]byte{0}, 200<<10)))
	info := el(mkvInfo, elF(mkvDuration, 1000))
	data := append(el(mkvEBML, elS(mkvDocType, "matroska")), el(mkvSegment, info, tracks, cluster)...)
	m, err := ProbeSource(context.Background(), bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if m.Streams[1].BitrateKbps != 640 {
		t.Fatalf("audio bitrate = %d, want 640", m.Streams[1].BitrateKbps)
	}
	if m.Streams[0].BitrateKbps != m.BitrateKbps-640 {
		t.Fatalf("video bitrate = %d, container %d", m.Streams[0].BitrateKbps, m.BitrateKbps)
	}
}

func TestMatroskaUntaggedAudioDoesNotMatchEnglish(t *testing.T) {
	avcc := fixturePrivate(t, "h264_aac_srt_chapters.mkv", "V_MPEG4/ISO/AVC")
	tracks := el(mkvTracks,
		el(mkvTrackEntry, elU(mkvTrackNumber, 1), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MPEG4/ISO/AVC"),
			el(mkvCodecPrivate, avcc), elU(mkvDefaultDur, 40000000), el(mkvVideo, elU(mkvPixelWidth, 128), elU(mkvPixelHeight, 72))),
		el(mkvTrackEntry, elU(mkvTrackNumber, 9), elU(mkvTrackType, 2), elS(mkvCodecID, "A_AC3"), elU(mkvFlagDefault, 0)),
		el(mkvTrackEntry, elU(mkvTrackNumber, 2), elU(mkvTrackType, 2), elS(mkvCodecID, "A_AC3"), elS(mkvLanguage, "jpn")))
	data := append(el(mkvEBML, elS(mkvDocType, "matroska")), el(mkvSegment, el(mkvInfo, elF(mkvDuration, 1000)), tracks)...)
	m, err := ProbeHeader(t.Context(), bytes.NewReader(data), int64(len(data)), DefaultHeaderProbeBudget)
	if err != nil {
		t.Fatal(err)
	}
	if untagged := m.Streams[1]; untagged.Index != 1 || untagged.ContainerTrackID != 9 ||
		untagged.Language != "" || untagged.ImplicitLanguage != "eng" {
		t.Fatalf("untagged audio facts: %+v", untagged)
	}
	want := []string{"en"}
	if got := trackprefs.DefaultAudio(*m, want, ""); got != 2 {
		t.Fatalf("shared preferences selected position %d, want the default audio at position 2", got)
	}
}

func TestMKVBitrateBackfillWithInBandHEVC(t *testing.T) {
	hvcc := fixturePrivate(t, "hevc_hdr10_eac3_ac3_ass.mkv", "V_MPEGH/ISO/HEVC")
	sets := hevcParameterNALs(hvcc, 0)
	// Track 3 carries its HEVC parameter sets only inside the first block.
	hevcBlock := []byte{0x83, 0, 0, 0x80}
	for _, kind := range []byte{32, 33, 34} {
		hevcBlock = append(hevcBlock, 0, 0, 0, 1)
		hevcBlock = append(hevcBlock, sets[kind]...)
	}
	hvcc = bytes.Clone(hvcc[:23])
	hvcc[22] = 0
	trackData := append(
		el(mkvTrackEntry, elU(mkvTrackNumber, 3), elU(mkvTrackUID, 70), elU(mkvTrackType, 1),
			elS(mkvCodecID, "V_MPEGH/ISO/HEVC"), el(mkvCodecPrivate, hvcc), elU(mkvDefaultDur, 40000000),
			el(mkvVideo, elU(mkvPixelWidth, 128), elU(mkvPixelHeight, 72))),
		el(mkvTrackEntry, elU(mkvTrackNumber, 9), elU(mkvTrackUID, 80), elU(mkvTrackType, 2),
			elS(mkvCodecID, "A_AC3"), el(mkvAudio, elF(mkvSampling, 48000), elU(mkvChannels, 6)))...)
	ac3 := make([]byte, 1536)
	copy(ac3, []byte{0x0b, 0x77, 0, 0, 0x1c}) // 384 kbps at 48 kHz
	ac3Block := append([]byte{0x89, 0, 0, 0x80}, ac3...)
	cluster := el(mkvCluster, el(mkvSimpleBlock, hevcBlock), el(mkvSimpleBlock, ac3Block), el(0xec, make([]byte, 200<<10)))
	data := append(el(mkvEBML, elS(mkvDocType, "matroska")), el(mkvSegment,
		el(mkvInfo, elF(mkvDuration, 1000)), el(mkvTracks, trackData), cluster)...)
	info, err := ProbeSource(t.Context(), bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Streams[1].BitrateKbps; got != 384 || info.Streams[0].BitrateKbps != info.BitrateKbps-384 {
		t.Fatalf("syncframe rates = %d/%d kbps, total %d", info.Streams[0].BitrateKbps, got, info.BitrateKbps)
	}

	tracks, err := mkvTracksOf(trackData)
	if err != nil {
		t.Fatal(err)
	}
	info.Streams[0].BitrateKbps, info.Streams[1].BitrateKbps = 0, 0
	if !applyParsedBitrates(info, tracks, map[uint64]int{80: 640}) || info.Streams[0].BitrateKbps != 0 || info.Streams[1].BitrateKbps != 640 {
		t.Fatalf("audio-only BPS tag filled video/audio with %d/%d kbps", info.Streams[0].BitrateKbps, info.Streams[1].BitrateKbps)
	}
}
