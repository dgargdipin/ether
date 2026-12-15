package transcode

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"
)

func TestRelayOpenCopyCutUsesVideoPTSFromOneRun(t *testing.T) {
	const clock = 1000
	const start = 60 * clock

	sample := func(track, dts, duration uint32, key bool, offset int32) []byte {
		sampleFlags := uint32(0x1010000)
		if key {
			sampleFlags = 0x2000000
		}
		return mkBox("moof", mkBox("traf",
			mkFullBox("tfhd", 0, 0x28, u32(track), u32(duration), u32(sampleFlags)),
			mkFullBox("tfdt", 1, 0, u64(uint64(dts))),
			mkFullBox("trun", 1, 0x800, u32(1), u32(uint32(offset)))))
	}
	newRun := func() *run {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "init.mp4"), testInit("vide", clock, 0, avc1Entry(1280, 720, 0x64, 0, 0x28)))
		return &run{spec: runSpec{Dir: dir, InitName: "init.mp4", RelayCopyChunks: true}}
	}
	writeCut := func(r *run, n int, boxes ...[]byte) {
		t.Helper()
		writeFile(t, filepath.Join(r.spec.Dir, SegmentName(n, ContainerFMP4)), bytes.Join(boxes, nil))
	}
	s := &Session{sessionEncoding: sessionEncoding{cur: newRun()}}
	writeCut(s.cur, 1,
		sample(1, start, 4980, true, 0),
		sample(1, start+4980, 4980, true, 0),
		sample(1, start+9960, 20, true, 0),
		sample(2, start+20*clock, clock, false, 0))
	writeCut(s.cur, 2,
		sample(1, start+9980, 5900, true, 0),
		sample(1, start+15880, 100, false, 200))
	if got := s.RelayOpenCopyCut(1); got != 4980*time.Millisecond {
		t.Fatalf("steady GOPs in cut 1 = %s, want 4.98s", got)
	}
	if got := s.RelayOpenCopyCut(2); got != 6100*time.Millisecond {
		t.Fatalf("open GOP in cut 2 = %s, want 6.1s from presentation timestamps", got)
	}
	if got := s.RelayOpenCopyCut(2); got != 6100*time.Millisecond {
		t.Fatalf("waiting on unchanged media changed the measurement to %s", got)
	}
	s.cur = newRun()
	writeCut(s.cur, 2,
		sample(1, 2000, 1000, true, 0),
		sample(1, 3000, 1000, false, 0))
	if got := s.RelayOpenCopyCut(2); got != time.Second {
		t.Fatalf("cut number reused in a new run = %s, want 1s", got)
	}
}
