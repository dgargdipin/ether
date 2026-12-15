package transcode

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestMeasuredMatroskaRestartWaitsForChunkClose(t *testing.T) {
	dir := t.TempDir()
	chunks := filepath.Join(dir, "chunks")
	if err := os.Mkdir(chunks, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(chunks, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Unix(0, 0)
	m := &Manager{}
	m.opts.now = func() time.Time { return now }
	m.opts.pollInterval = 50 * time.Millisecond
	proc := &blockedProc{done: make(chan struct{})}
	t.Cleanup(proc.Stop)
	r := &run{
		proc: proc, stderr: newTailBuffer(10), startSeg: 2, maxDone: 1, planEnd: -1,
		spec:   runSpec{Dir: chunks, Playlist: "run.m3u8", Info: core.MediaInfo{Duration: 20 * time.Second}},
		chunks: &chunkRun{dir: chunks, mkvRead: true, mkvVideo: 1, sl: newSlotter(0, 4*time.Second, 5, 2)},
	}
	s := &Session{
		m: m, dir: dir, container: ContainerMatroska, segDur: 4 * time.Second, log: testLogger(t),
		measuredMKV: true, measuredMKVCuts: []matroskaCut{{0, 4 * time.Second}, {4 * time.Second, 8 * time.Second}},
		sessionEncoding: sessionEncoding{cur: r},
		sessionDelivery: sessionDelivery{done: []map[int]bool{{}}, changed: make(chan struct{})},
	}

	keyframe := mkvTestBlock(1, 0, true, []byte("keyframe"))
	audio := mkvTestBlock(2, 0, true, []byte("audio"))
	write("00000.mkv", mkvTestCluster(18000, keyframe))
	write("00001.mkv", mkvTestCluster(22000, keyframe))
	write("00002.mkv", mkvTestCluster(26000, audio))
	// ssegment publishes the list before closing the last listed file.
	write("run.m3u8", []byte("#EXTM3U\n#EXTINF:4,\n00000.mkv\n#EXTINF:4,\n00001.mkv\n#EXTINF:4,\n00002.mkv\n"))
	for range maxChunkParseRetries {
		s.collectMeasuredMatroska(r, false, false)
		now = now.Add(m.opts.pollInterval)
	}
	if r.chunks.failed || !s.done[0][2] || s.done[0][3] {
		t.Fatalf("partially written lookahead: failed=%v published=%v", r.chunks.failed, s.done[0])
	}

	write("00002.mkv", mkvTestCluster(26000, audio, keyframe))
	write("00003.mkv", nil) // The muxer opens the next file after closing 00002.
	s.collectMeasuredMatroska(r, false, false)
	if r.chunks.failed || !s.done[0][3] {
		t.Fatalf("restart after close: failed=%v published=%v", r.chunks.failed, s.done[0])
	}
}
