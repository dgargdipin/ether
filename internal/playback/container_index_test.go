package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func box(k string, bs ...[]byte) []byte {
	b := bytes.Join(bs, nil)
	h := make([]byte, 8)
	binary.BigEndian.PutUint32(h, uint32(len(b)+8))
	copy(h[4:], k)
	return append(h, b...)
}
func words(vs ...uint32) []byte {
	b := make([]byte, len(vs)*4)
	for i, v := range vs {
		binary.BigEndian.PutUint32(b[i*4:], v)
	}
	return b
}
func indexedMP4(wide bool) []byte {
	ftyp := box("ftyp", []byte("isom0000"))
	mdat := box("mdat", make([]byte, 256))
	offsets := box("stco", words(0, 3, 24, 54, 124))
	if wide {
		offsets = box("co64", words(0, 3, 0, 24, 0, 54, 0, 124))
	}
	stbl := box("stbl", box("stsz", words(0, 0, 5, 10, 20, 30, 40, 50)), offsets, box("stsc", words(0, 2, 1, 2, 1, 3, 1, 1)), box("stts", words(0, 1, 5, 1000)), box("ctts", words(0, 3, 2, 0, 1, 100, 2, 0)), box("stss", words(0, 3, 1, 3, 5)))
	return bytes.Join([][]byte{ftyp, mdat, box("moov", box("trak", box("mdia", box("hdlr", append(words(0, 0), []byte("vide")...)), box("mdhd", words(0, 0, 0, 1000)), box("minf", stbl))))}, nil)
}
func TestMP4SyncSampleIndexSkipsPayload(t *testing.T) {
	for _, wide := range []bool{false, true} {
		b := indexedMP4(wide)
		r := &recordIndexReader{Reader: bytes.NewReader(b)}
		p := containerIndex(context.Background(), r, int64(len(b)))
		want := []IndexPoint{{24, 0, 10}, {54, 2100 * time.Millisecond, 30}, {124, 4 * time.Second, 50}}
		if len(p) != len(want) {
			t.Fatalf("wide=%v: %+v", wide, p)
		}
		for i := range want {
			if p[i] != want[i] {
				t.Fatalf("wide=%v point %d: %+v", wide, i, p[i])
			}
		}
		for _, read := range r.reads {
			if read[0] >= 24 && read[0] < 280 {
				t.Fatalf("read media payload: %v", read)
			}
		}
		tm := TimeMap{Size: int64(len(b)), Duration: 5 * time.Second, Points: p}
		if tm.TimeAt(54) != 2100*time.Millisecond {
			t.Fatal("index not used for variable bitrate mapping")
		}
	}
}

type recordIndexReader struct {
	*bytes.Reader
	reads [][2]int64
}

func (r *recordIndexReader) ReadAt(b []byte, o int64) (int, error) {
	r.reads = append(r.reads, [2]int64{o, int64(len(b))})
	return r.Reader.ReadAt(b, o)
}
func elementBytes(id uint32, bs ...[]byte) []byte {
	b := bytes.Join(bs, nil)
	ids := words(id)
	for len(ids) > 1 && ids[0] == 0 {
		ids = ids[1:]
	}
	var size []byte
	if len(b) < 127 {
		size = []byte{byte(len(b)) | 0x80}
	} else {
		size = []byte{byte(len(b)>>8) | 0x40, byte(len(b))}
	}
	return bytes.Join([][]byte{ids, size, b}, nil)
}
func cue(stamp, pos uint32, track byte) []byte {
	return elementBytes(0xbb, elementBytes(0xb3, words(stamp)), elementBytes(0xb7, elementBytes(0xf7, []byte{track}), elementBytes(0xf1, words(pos))))
}
func indexedMKV() ([]byte, []IndexPoint) {
	info := elementBytes(0x1549a966, elementBytes(0x2ad7b1, words(1000000)))
	tracks := elementBytes(0x1654ae6b, elementBytes(0xae, elementBytes(0xd7, []byte{1}), elementBytes(0x83, []byte{2})), elementBytes(0xae, elementBytes(0xd7, []byte{2}), elementBytes(0x83, []byte{1})))
	seek := func(id, pos uint32) []byte {
		return elementBytes(0x4dbb, elementBytes(0x53ab, words(id)), elementBytes(0x53ac, words(pos)))
	}
	head := elementBytes(0x114d9b74, seek(0x1549a966, 0), seek(0x1654ae6b, 0), seek(0x1c53bb6b, 0))
	cluster := elementBytes(0x1f43b675, make([]byte, 200))
	p1 := uint32(len(head) + len(info) + len(tracks))
	p2 := p1 + uint32(len(cluster))
	cues := elementBytes(0x1c53bb6b, cue(0, p1, 2), cue(1000, p2, 1), cue(3000, p2, 2))
	head = elementBytes(0x114d9b74, seek(0x1549a966, uint32(len(head))), seek(0x1654ae6b, uint32(len(head)+len(info))), seek(0x1c53bb6b, p2+uint32(len(cluster))))
	payload := bytes.Join([][]byte{head, info, tracks, cluster, cluster, cues}, nil)
	header := elementBytes(0x1a45dfa3)
	b := append(header, elementBytes(0x18538067, payload)...)
	base := len(b) - len(payload)
	return b, []IndexPoint{{int64(base) + int64(p1), 0, 0}, {int64(base) + int64(p2), 3 * time.Second, 0}}
}
func TestMatroskaTailCuesSelectVideoTrack(t *testing.T) {
	b, want := indexedMKV()
	p := containerIndex(context.Background(), bytes.NewReader(b), int64(len(b)))
	if len(p) != len(want) {
		t.Fatalf("cues: %+v want %+v", p, want)
	}
	for i := range want {
		if p[i] != want[i] {
			t.Fatalf("point %d: %+v want %+v", i, p[i], want[i])
		}
	}
}
func TestContainerIndexMalformedAndCancelled(t *testing.T) {
	m, _ := indexedMKV()
	for _, b := range [][]byte{indexedMP4(false), m} {
		for n := 0; n < len(b); n++ {
			_ = containerIndex(context.Background(), bytes.NewReader(b[:n]), int64(n))
		}
	}
	b := indexedMP4(false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &recordIndexReader{Reader: bytes.NewReader(b)}
	if len(containerIndex(ctx, r, int64(len(b)))) != 0 || len(r.reads) != 0 {
		t.Fatal("cancelled indexing performed IO")
	}
	// Reject oversized metadata before allocating/reading the advertised atom.
	h := words(indexBudget + 16)
	h = append(h, []byte("moov")...)
	if p := containerIndex(context.Background(), bytes.NewReader(h), indexBudget+16); len(p) != 0 {
		t.Fatal(p)
	}
}
func FuzzContainerIndex(f *testing.F) {
	m, _ := indexedMKV()
	f.Add(indexedMP4(false))
	f.Add(m)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > indexBudget {
			return
		}
		p := containerIndex(context.Background(), bytes.NewReader(b), int64(len(b)))
		for _, v := range p {
			if v.Offset < 0 || v.Offset >= int64(len(b)) {
				t.Fatal(v)
			}
		}
	})
}

var _ io.ReaderAt = (*recordIndexReader)(nil)

// indexedMKVNoSeekHead is indexedMKV without a SeekHead: the Cues sit
// after the clusters and must be found by walking segment elements.
func indexedMKVNoSeekHead() ([]byte, []IndexPoint) {
	info := elementBytes(0x1549a966, elementBytes(0x2ad7b1, words(1000000)))
	tracks := elementBytes(0x1654ae6b, elementBytes(0xae, elementBytes(0xd7, []byte{2}), elementBytes(0x83, []byte{1})))
	cluster := elementBytes(0x1f43b675, make([]byte, 200))
	p1 := uint32(len(info) + len(tracks))
	p2 := p1 + uint32(len(cluster))
	cues := elementBytes(0x1c53bb6b, cue(0, p1, 2), cue(3000, p2, 2))
	payload := bytes.Join([][]byte{info, tracks, cluster, cluster, cues}, nil)
	header := elementBytes(0x1a45dfa3)
	b := append(header, elementBytes(0x18538067, payload)...)
	base := len(b) - len(payload)
	return b, []IndexPoint{{int64(base) + int64(p1), 0, 0}, {int64(base) + int64(p2), 3 * time.Second, 0}}
}

func TestMatroskaTailCuesWithoutSeekHead(t *testing.T) {
	b, want := indexedMKVNoSeekHead()
	r := &recordIndexReader{Reader: bytes.NewReader(b)}
	p := containerIndex(context.Background(), r, int64(len(b)))
	if len(p) != len(want) {
		t.Fatalf("cues: %+v want %+v", p, want)
	}
	for i := range want {
		if p[i] != want[i] {
			t.Fatalf("point %d: %+v want %+v", i, p[i], want[i])
		}
	}
	// Cluster payloads are skipped, never read.
	for _, read := range r.reads {
		if read[1] > 64 && read[0] > 40 {
			// Only small element headers and the small metadata/cues
			// elements may be read; a 200-byte cluster read would show here.
			if read[1] >= 200 {
				t.Fatalf("read cluster payload: %v", read)
			}
		}
	}
}

func TestMatroskaTailIndexBeyondClusterWalk(t *testing.T) {
	info := elementBytes(0x1549a966, elementBytes(0x2ad7b1, words(1000000)))
	tracks := elementBytes(0x1654ae6b, elementBytes(0xae, elementBytes(0xd7, []byte{2}), elementBytes(0x83, []byte{1})))
	cluster := elementBytes(0x1f43b675, make([]byte, 12<<10))
	clusters := bytes.Repeat(cluster, 200)
	first := uint32(len(info) + len(tracks))
	last := first + uint32(len(clusters)-len(cluster))
	cues := elementBytes(0x1c53bb6b, cue(0, first, 2), cue(597000, last, 2))
	void := elementBytes(0xec, make([]byte, 128))
	ebml := elementBytes(0x1a45dfa3)
	segment := []byte{0x18, 0x53, 0x80, 0x67, 0xff} // unknown size
	file := bytes.Join([][]byte{ebml, segment, info, tracks, clusters, cues, void}, nil)
	r := &recordIndexReader{Reader: bytes.NewReader(file)}

	pts, source, err := containerIndexWithSourceErr(t.Context(), r, int64(len(file)))
	base := int64(len(ebml) + len(segment))
	if err != nil || source != core.KeyframeIndexMKVCues || len(pts) != 2 ||
		pts[0].Offset != base+int64(first) || pts[1].Offset != base+int64(last) ||
		pts[1].Time != 597*time.Second {
		t.Fatalf("tail index = (%+v, %q, %v)", pts, source, err)
	}
	const tailBytes = 2 << 20
	var tailReads int
	for _, read := range r.reads {
		if read == [2]int64{int64(len(file) - tailBytes), tailBytes} {
			tailReads++
		} else if read[0] >= base+int64(first) {
			t.Fatalf("walked remote clusters instead of using the tail: %v", read)
		}
	}
	if tailReads != 1 {
		t.Fatalf("read the tail %d times", tailReads)
	}
}

// Fragmented MP4: empty sample tables in moov, timing in sidx.
func TestFragmentedMP4SidxIndex(t *testing.T) {
	ftyp := box("ftyp", []byte("iso60000"))
	moov := box("moov", box("mvhd", words(0, 0, 0, 1000)))
	// sidx v0: timescale 1000, EPT 0, first_offset 0, 3 refs of 100 bytes
	// and 2s each (subsegment sizes include their moof+mdat).
	sidx := box("sidx", words(0, 1, 1000, 0, 0, 0x00000003, 100, 2000, 0, 100, 2000, 0, 100, 2000, 0))
	media := make([]byte, 300)
	b := bytes.Join([][]byte{ftyp, moov, sidx, media}, nil)
	base := int64(len(ftyp) + len(moov) + len(sidx))
	p := containerIndex(context.Background(), bytes.NewReader(b), int64(len(b)))
	want := []IndexPoint{{base, 0, 0}, {base + 100, 2 * time.Second, 0}, {base + 200, 4 * time.Second, 0}}
	if len(p) != len(want) {
		t.Fatalf("sidx points: %+v want %+v", p, want)
	}
	for i := range want {
		if p[i] != want[i] {
			t.Fatalf("point %d: %+v want %+v", i, p[i], want[i])
		}
	}
}

func TestMP4EditListShiftsPresentationTime(t *testing.T) {
	trak := box("edts", box("elst", words(0, 1, 10000, 400, 65536)))
	off, err := mp4EditOffset(trak, 1000, 1000)
	if err != nil || off != -400 {
		t.Fatalf("edit offset=%v err=%v", off, err)
	}
	trak = box("edts", box("elst", words(0, 2, 2000, 0xffffffff, 65536, 10000, 400, 65536)))
	off, err = mp4EditOffset(trak, 1000, 1000)
	if err != nil || off != 1600 {
		t.Fatalf("empty edit offset=%v err=%v", off, err)
	}
}

func TestMatroskaSeekHeadJumpsPastManyClustersWithoutScanningPayload(t *testing.T) {
	info := elementBytes(0x1549a966, elementBytes(0x2ad7b1, words(1000000)))
	tracks := elementBytes(0x1654ae6b, elementBytes(0xae, elementBytes(0xd7, []byte{1}), elementBytes(0x83, []byte{1})))
	var clusters [][]byte
	for i := 0; i < 200; i++ {
		clusters = append(clusters, elementBytes(0x1f43b675, elementBytes(0xe7, words(uint32(i*1000))), make([]byte, 64)))
	}
	clusterBytes := bytes.Join(clusters, nil)
	cuesOffset := uint32(len(info) + len(tracks) + len(clusterBytes) + 40)
	seekHead := elementBytes(0x114d9b74, elementBytes(0x4dbb, elementBytes(0x53ab, []byte{0x1c, 0x53, 0xbb, 0x6b}), elementBytes(0x53ac, words(cuesOffset))))
	cuesOffset = uint32(len(seekHead) + len(info) + len(tracks) + len(clusterBytes))
	seekHead = elementBytes(0x114d9b74, elementBytes(0x4dbb, elementBytes(0x53ab, []byte{0x1c, 0x53, 0xbb, 0x6b}), elementBytes(0x53ac, words(cuesOffset))))
	cues := elementBytes(0x1c53bb6b,
		cue(0, uint32(len(seekHead)+len(info)+len(tracks)), 1),
		cue(5000, uint32(len(seekHead)+len(info)+len(tracks)+500), 1),
	)
	segBody := bytes.Join([][]byte{seekHead, info, tracks, clusterBytes, cues}, nil)
	segHdr := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	ebml := elementBytes(0x1a45dfa3, elementBytes(0x4282, []byte("matroska")))
	file := bytes.Join([][]byte{ebml, segHdr, segBody}, nil)

	r := &recordIndexReader{Reader: bytes.NewReader(file)}
	pts := containerIndex(context.Background(), r, int64(len(file)))
	if len(pts) != 2 {
		t.Fatalf("expected 2 cue points, got %+v", pts)
	}
	if len(r.reads) > 12 {
		t.Fatalf("expected SeekHead jump to Cues in <=12 reads, got %d reads", len(r.reads))
	}
	cueOffset := int64(len(ebml)+len(segHdr)) + int64(cuesOffset)
	var tailReads [][2]int64
	for _, read := range r.reads {
		if read[0] >= cueOffset {
			tailReads = append(tailReads, read)
		}
	}
	if len(tailReads) != 1 || tailReads[0] != [2]int64{cueOffset, int64(len(cues))} {
		t.Fatalf("expected one Cues read containing the header and body, got %v", tailReads)
	}
}

func TestMP4LargeMoovSkipsAudioTracks(t *testing.T) {
	ftyp := box("ftyp", []byte("isom0000"))
	mdat := box("mdat", make([]byte, 256))
	// Simulate a feature-length 4K remux whose audio track (e.g. TrueHD) pushes
	// the total moov box past indexBudget (8 MiB), while the video sync tables
	// themselves are small.
	audioStbl := box("stbl", box("stsz", make([]byte, indexBudget+64<<10)))
	audioTrak := box("trak", box("mdia",
		box("hdlr", append(words(0, 0), []byte("soun")...)),
		box("mdhd", words(0, 0, 0, 48000)),
		box("minf", audioStbl),
	))
	videoStbl := box("stbl",
		box("stsz", words(0, 0, 5, 10, 20, 30, 40, 50)),
		box("co64", words(0, 3, 0, 24, 0, 54, 0, 124)),
		box("stsc", words(0, 2, 1, 2, 1, 3, 1, 1)),
		box("stts", words(0, 1, 5, 1000)),
		box("ctts", words(0, 3, 2, 0, 1, 100, 2, 0)),
		box("stss", words(0, 3, 1, 3, 5)),
	)
	videoTrak := box("trak", box("mdia",
		box("hdlr", append(words(0, 0), []byte("vide")...)),
		box("mdhd", words(0, 0, 0, 1000)),
		box("minf", videoStbl),
	))
	moov := box("moov", box("mvhd", words(0, 0, 0, 1000)), audioTrak, videoTrak)
	if len(moov) <= indexBudget {
		t.Fatalf("expected moov > indexBudget, got %d", len(moov))
	}
	b := bytes.Join([][]byte{ftyp, mdat, moov}, nil)
	r := &recordIndexReader{Reader: bytes.NewReader(b)}
	p, source := containerIndexWithSource(context.Background(), r, int64(len(b)))
	if source != core.KeyframeIndexMP4STSS {
		t.Fatalf("source = %q, want %q", source, core.KeyframeIndexMP4STSS)
	}
	want := []IndexPoint{{24, 0, 10}, {54, 2100 * time.Millisecond, 30}, {124, 4 * time.Second, 50}}
	if len(p) != len(want) {
		t.Fatalf("points = %+v, want %+v", p, want)
	}
	for i := range want {
		if p[i] != want[i] {
			t.Fatalf("point %d = %+v, want %+v", i, p[i], want[i])
		}
	}
	var totalRead int64
	for _, rd := range r.reads {
		totalRead += rd[1]
		if rd[0] >= 24 && rd[0] < 280 {
			t.Fatalf("read mdat payload: %v", rd)
		}
	}
	if totalRead >= 64<<10 {
		t.Fatalf("read %d bytes from oversized moov; audio stbl was not skipped", totalRead)
	}
}

func TestContainerIndexProvenance(t *testing.T) {
	t.Run("non-fragmented MP4 stss", func(t *testing.T) {
		b := indexedMP4(false)
		pts, src := containerIndexWithSource(context.Background(), bytes.NewReader(b), int64(len(b)))
		if len(pts) == 0 || src != core.KeyframeIndexMP4STSS {
			t.Fatalf("got (%d pts, %q), want (>0, %q)", len(pts), src, core.KeyframeIndexMP4STSS)
		}
	})

	t.Run("fragmented MP4 sidx", func(t *testing.T) {
		ftyp := box("ftyp", []byte("iso60000"))
		moov := box("moov", box("mvhd", words(0, 0, 0, 1000)))
		sidx := box("sidx", words(0, 1, 1000, 0, 0, 0x00000002, 100, 2000, 0, 100, 2000, 0))
		b := bytes.Join([][]byte{ftyp, moov, sidx, make([]byte, 200)}, nil)
		pts, src := containerIndexWithSource(context.Background(), bytes.NewReader(b), int64(len(b)))
		if len(pts) != 2 || src != core.KeyframeIndexMP4SIDX {
			t.Fatalf("got (%d pts, %q), want (2, %q)", len(pts), src, core.KeyframeIndexMP4SIDX)
		}
	})

	t.Run("hybrid MP4 with mvex and stss does not claim MP4STSS", func(t *testing.T) {
		ftyp := box("ftyp", []byte("iso60000"))
		mdat := box("mdat", make([]byte, 256))
		stbl := box("stbl",
			box("stsz", words(0, 0, 3, 10, 20, 30)),
			box("stco", words(0, 3, 24, 44, 74)),
			box("stsc", words(0, 1, 1, 1, 1)),
			box("stts", words(0, 1, 3, 1000)),
			box("stss", words(0, 2, 1, 3)),
		)
		trak := box("trak", box("mdia",
			box("hdlr", append(words(0, 0), []byte("vide")...)),
			box("mdhd", words(0, 0, 0, 1000)),
			box("minf", stbl),
		))
		moov := box("moov", box("mvhd", words(0, 0, 0, 1000)), box("mvex"), trak)
		b := bytes.Join([][]byte{ftyp, mdat, moov}, nil)
		pts, src := containerIndexWithSource(context.Background(), bytes.NewReader(b), int64(len(b)))
		if len(pts) != 2 || src != "" {
			t.Fatalf("got (%d pts, %q), want (2, empty provenance)", len(pts), src)
		}
	})

	t.Run("MP4 without stss box does not claim MP4STSS", func(t *testing.T) {
		ftyp := box("ftyp", []byte("isom0000"))
		mdat := box("mdat", make([]byte, 256))
		stbl := box("stbl",
			box("stsz", words(0, 0, 3, 10, 20, 30)),
			box("stco", words(0, 3, 24, 44, 74)),
			box("stsc", words(0, 1, 1, 1, 1)),
			box("stts", words(0, 1, 3, 1000)),
		)
		trak := box("trak", box("mdia",
			box("hdlr", append(words(0, 0), []byte("vide")...)),
			box("mdhd", words(0, 0, 0, 1000)),
			box("minf", stbl),
		))
		moov := box("moov", box("mvhd", words(0, 0, 0, 1000)), trak)
		b := bytes.Join([][]byte{ftyp, mdat, moov}, nil)
		pts, src := containerIndexWithSource(context.Background(), bytes.NewReader(b), int64(len(b)))
		if len(pts) != 3 || src != "" {
			t.Fatalf("got (%d pts, %q), want (3, empty provenance)", len(pts), src)
		}
	})

	t.Run("Matroska Cues tagged as mkv_cues", func(t *testing.T) {
		b, _ := indexedMKV()
		pts, src := containerIndexWithSource(context.Background(), bytes.NewReader(b), int64(len(b)))
		if len(pts) == 0 || src != core.KeyframeIndexMKVCues {
			t.Fatalf("got (%d pts, %q), want (>0, %q)", len(pts), src, core.KeyframeIndexMKVCues)
		}
	})
}

func TestMP4LargeMoovFeatureLengthVideoStbl(t *testing.T) {
	const samples = 225000 // ~2h36m at 24fps (e.g. Dune 2021 4K remux)
	const gop = 24
	ftyp := box("ftyp", []byte("isom0000"))
	mdatPayloadStart := int64(len(ftyp) + 8)
	// Build video stbl totaling > maxInlineMoov (8 MiB):
	// stsz (~0.9 MiB) + co64 (~1.8 MiB) + ctts (~1.8 MiB) + stsc (~2.7 MiB) + stts (~1.8 MiB) + stss (~37 KiB) > 9 MiB.
	stsz := make([]byte, 12+samples*4)
	binary.BigEndian.PutUint32(stsz[8:], samples)
	for i := 0; i < samples; i++ {
		binary.BigEndian.PutUint32(stsz[12+i*4:], 1)
	}
	co64 := make([]byte, 8+samples*8)
	binary.BigEndian.PutUint32(co64[4:], samples)
	for i := 0; i < samples; i++ {
		// Distinct monotonically increasing offsets for sync samples, within mdat.
		off := uint64(mdatPayloadStart) + uint64(i%3500)
		if i%gop == 0 {
			off = uint64(mdatPayloadStart) + uint64(i/gop)%4000
		}
		binary.BigEndian.PutUint64(co64[8+i*8:], off)
	}
	// Make sync sample offsets strictly increasing across a dedicated range:
	// enlarge mdat so all 9,375 keyframes have distinct increasing offsets.
	keyCount := (samples + gop - 1) / gop
	mdat := box("mdat", make([]byte, keyCount+64))
	for i := 0; i < samples; i++ {
		off := uint64(mdatPayloadStart) + uint64(i/gop)
		binary.BigEndian.PutUint64(co64[8+i*8:], off)
	}
	stsc := make([]byte, 8+samples*12)
	binary.BigEndian.PutUint32(stsc[4:], samples)
	for i := 0; i < samples; i++ {
		at := 8 + i*12
		binary.BigEndian.PutUint32(stsc[at:], uint32(i+1))
		binary.BigEndian.PutUint32(stsc[at+4:], 1)
		binary.BigEndian.PutUint32(stsc[at+8:], 1)
	}
	stts := make([]byte, 8+samples*8)
	binary.BigEndian.PutUint32(stts[4:], samples)
	for i := 0; i < samples; i++ {
		at := 8 + i*8
		binary.BigEndian.PutUint32(stts[at:], 1)
		binary.BigEndian.PutUint32(stts[at+4:], 1001)
	}
	ctts := make([]byte, 8+samples*8)
	binary.BigEndian.PutUint32(ctts[4:], samples)
	for i := 0; i < samples; i++ {
		at := 8 + i*8
		binary.BigEndian.PutUint32(ctts[at:], 1)
		binary.BigEndian.PutUint32(ctts[at+4:], 0)
	}
	stss := make([]byte, 8+keyCount*4)
	binary.BigEndian.PutUint32(stss[4:], uint32(keyCount))
	for i := 0; i < keyCount; i++ {
		binary.BigEndian.PutUint32(stss[8+i*4:], uint32(i*gop+1))
	}

	videoStbl := box("stbl",
		box("stsz", stsz),
		box("co64", co64),
		box("stsc", stsc),
		box("stts", stts),
		box("ctts", ctts),
		box("stss", stss),
	)
	if len(videoStbl) <= maxInlineMoov {
		t.Fatalf("expected video stbl > maxInlineMoov (%d), got %d", maxInlineMoov, len(videoStbl))
	}
	videoTrak := box("trak", box("mdia",
		box("hdlr", append(words(0, 0), []byte("vide")...)),
		box("mdhd", words(0, 0, 0, 24000)),
		box("minf", videoStbl),
	))
	audioTrak := box("trak", box("mdia",
		box("hdlr", append(words(0, 0), []byte("soun")...)),
		box("mdhd", words(0, 0, 0, 48000)),
		box("minf", box("stbl", box("stsz", make([]byte, 4<<20)))),
	))
	moov := box("moov", box("mvhd", words(0, 0, 0, 1000)), audioTrak, videoTrak)
	b := bytes.Join([][]byte{ftyp, mdat, moov}, nil)
	r := &recordIndexReader{Reader: bytes.NewReader(b)}

	pts, source, err := containerIndexWithSourceErr(context.Background(), r, int64(len(b)))
	if err != nil {
		t.Fatalf("containerIndexWithSourceErr: %v", err)
	}
	if source != core.KeyframeIndexMP4STSS {
		t.Fatalf("source = %q, want %q", source, core.KeyframeIndexMP4STSS)
	}
	if len(pts) != keyCount {
		t.Fatalf("got %d keyframes, want %d", len(pts), keyCount)
	}
	var totalRead int64
	for _, rd := range r.reads {
		totalRead += rd[1]
	}
	if totalRead >= int64(len(moov))-2<<20 {
		t.Fatalf("read %d bytes (moov=%d); audio stbl should have been skipped", totalRead, len(moov))
	}
}

func TestMP4EmptySTCOFallsBackToCO64(t *testing.T) {
	ftyp := box("ftyp", []byte("isom0000"))
	mdat := box("mdat", make([]byte, 256))
	stbl := box("stbl",
		box("stsz", words(0, 0, 3, 10, 20, 30)),
		box("stco", words(0, 0)),
		box("co64", words(0, 3, 0, 24, 0, 44, 0, 74)),
		box("stsc", words(0, 1, 1, 1, 1)),
		box("stts", words(0, 1, 3, 1000)),
		box("stss", words(0, 2, 1, 3)),
	)
	trak := box("trak", box("mdia",
		box("hdlr", append(words(0, 0), []byte("vide")...)),
		box("mdhd", words(0, 0, 0, 1000)),
		box("minf", stbl),
	))
	moov := box("moov", box("mvhd", words(0, 0, 0, 1000)), trak)
	b := bytes.Join([][]byte{ftyp, mdat, moov}, nil)
	pts, src, err := containerIndexWithSourceErr(context.Background(), bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if src != core.KeyframeIndexMP4STSS || len(pts) != 2 {
		t.Fatalf("got (%d pts, %q), want (2, %q)", len(pts), src, core.KeyframeIndexMP4STSS)
	}
}

func TestMP4LeadingCoverArtVideoTrackSkipped(t *testing.T) {
	ftyp := box("ftyp", []byte("isom0000"))
	mdat := box("mdat", make([]byte, 256))
	coverTrak := box("trak", box("mdia",
		box("hdlr", append(words(0, 0), []byte("vide")...)),
		box("mdhd", words(0, 0, 0, 1000)),
		box("minf", box("stbl",
			box("stsz", words(0, 0, 1, 16)),
			box("stco", words(0, 1, 24)),
			box("stsc", words(0, 1, 1, 1, 1)),
			box("stts", words(0, 1, 1, 1000)),
		)),
	))
	mainTrak := box("trak", box("mdia",
		box("hdlr", append(words(0, 0), []byte("vide")...)),
		box("mdhd", words(0, 0, 0, 1000)),
		box("minf", box("stbl",
			box("stsz", words(0, 0, 3, 10, 20, 30)),
			box("stco", words(0, 3, 40, 60, 90)),
			box("stsc", words(0, 1, 1, 1, 1)),
			box("stts", words(0, 1, 3, 1000)),
			box("stss", words(0, 2, 1, 3)),
		)),
	))
	for _, large := range []bool{false, true} {
		name := "inline"
		extra := []byte(nil)
		if large {
			name = "large-moov"
			extra = box("free", make([]byte, maxInlineMoov+64<<10))
		}
		t.Run(name, func(t *testing.T) {
			moov := box("moov", box("mvhd", words(0, 0, 0, 1000)), coverTrak, extra, mainTrak)
			b := bytes.Join([][]byte{ftyp, mdat, moov}, nil)
			pts, src, err := containerIndexWithSourceErr(context.Background(), bytes.NewReader(b), int64(len(b)))
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if src != core.KeyframeIndexMP4STSS || len(pts) != 2 {
				t.Fatalf("got (%d pts, %q), want (2, %q)", len(pts), src, core.KeyframeIndexMP4STSS)
			}
		})
	}
}

type exactEOFReaderAt struct {
	b []byte
}

func (r exactEOFReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(r.b)) {
		return 0, io.EOF
	}
	n := copy(p, r.b[off:])
	if off+int64(n) == int64(len(r.b)) {
		return n, io.EOF
	}
	return n, nil
}

func TestContainerIndexAcceptsExactEOFReadAt(t *testing.T) {
	b := indexedMP4(false)
	pts, src, err := containerIndexWithSourceErr(context.Background(), exactEOFReaderAt{b: b}, int64(len(b)))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if src != core.KeyframeIndexMP4STSS || len(pts) == 0 {
		t.Fatalf("got (%d pts, %q), want (>0, %q)", len(pts), src, core.KeyframeIndexMP4STSS)
	}
}
