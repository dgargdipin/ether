package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestDownloadVerifiedFetcherAndEngine(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	data := fixtureData(2 << 20)
	posting, err := s.Post(map[string][]byte{"fixture.mkv": data}, 128<<10, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	m := manifest{Version: 1, File: "fixture.mkv", Size: int64(len(data)), Providers: []config.UsenetProvider{s.Provider("primary", 4)}, NZB: filepath.Join(dir, "fixture.nzb")}
	hash := sha256.Sum256(data)
	m.SHA256 = hex.EncodeToString(hash[:])
	for _, part := range posting.Files[0].Segments {
		m.Segments = append(m.Segments, segment{part.MessageID, part.Begin - 1, part.End - part.Begin + 1})
	}
	writeJSONFixture(t, dir, m, posting.NZB)
	for _, mode := range []string{"fetcher", "engine"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"download", "-manifest", filepath.Join(dir, "manifest.json"), "-output", filepath.Join(dir, mode+".bin"), "-depth", "4", "-connections", "2", "-workers", "8"}
			if mode == "engine" {
				args = append(args, "-engine")
			}
			var output bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := run(ctx, args, &output, io.Discard); err != nil {
				t.Fatal(err)
			}
			var r result
			if err := json.Unmarshal(output.Bytes(), &r); err != nil {
				t.Fatal(err)
			}
			if !r.Verified || r.SHA256 != m.SHA256 || r.Size != m.Size || r.FirstPartSeconds <= 0 || r.FullSeconds < r.FirstPartSeconds || r.Mode != mode {
				t.Fatalf("report %+v", r)
			}
		})
	}
}

func writeJSONFixture(t *testing.T, dir string, m manifest, nzb []byte) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.NZB, nzb, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestManifestRejectsGapsAndOversize(t *testing.T) {
	m := manifest{Version: 1, Size: 4, SHA256: hex.EncodeToString(make([]byte, 32)), Providers: []config.UsenetProvider{{Host: "test"}}, Segments: []segment{{"a", 0, 4}}}
	if _, err := validateManifest(m); err != nil {
		t.Fatal(err)
	}
	m.Segments[0].Offset = 1
	if _, err := validateManifest(m); err == nil {
		t.Fatal("accepted gap")
	}
	m.Segments[0].Offset = 0
	m.Segments[0].Size = 5
	if _, err := validateManifest(m); err == nil {
		t.Fatal("accepted oversize part")
	}
}

func TestServeBackfillFixtureRoundTrip(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	dir := t.TempDir()
	go func() {
		err := run(ctx, []string{"serve", "-dir", dir, "-size-mib", "1", "-segment-kib", "64", "-scenario", "backfill"}, writer, io.Discard)
		writer.CloseWithError(err)
		done <- err
	}()
	defer func() {
		cancel()
		reader.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	var ready struct {
		Ready    bool   `json:"ready"`
		Manifest string `json:"manifest"`
		Backup   string `json:"backup"`
	}
	if err := json.NewDecoder(reader).Decode(&ready); err != nil {
		t.Fatal(err)
	}
	if !ready.Ready || ready.Backup == "" {
		t.Fatalf("ready %+v", ready)
	}
	var output bytes.Buffer
	if err := run(context.Background(), []string{"download", "-manifest", ready.Manifest, "-output", filepath.Join(dir, "actual.bin")}, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	var result result
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Verified || len(result.Providers) != 2 || result.Providers[1].BackfillSaves == 0 {
		t.Fatalf("result %+v", result)
	}
}

// streamsFixture posts n independent files, each with its own NZB, and
// writes a manifest listing them as Streams.
func streamsFixture(t *testing.T, s *nntptest.Server, n, size, part int) string {
	t.Helper()
	dir := t.TempDir()
	var m manifest
	for i := range n {
		data := fixtureDataSeed(size, uint64(i))
		name := filepath.Join(dir, "f"+string(rune('a'+i))+".nzb")
		posting, err := s.Post(map[string][]byte{"f.mkv": data}, part, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, posting.NZB, 0600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		m.Streams = append(m.Streams, streamFile{File: "f.mkv", NZB: name, Size: int64(size), SHA256: hex.EncodeToString(sum[:])})
		if i == 0 {
			m = manifest{Version: 1, File: "f.mkv", Size: int64(size), SHA256: m.Streams[0].SHA256, NZB: name, Providers: []config.UsenetProvider{s.Provider("primary", 4)}, Streams: m.Streams}
			for _, p := range posting.Files[0].Segments {
				m.Segments = append(m.Segments, segment{p.MessageID, p.Begin - 1, p.End - p.Begin + 1})
			}
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func runStreamsJSON(t *testing.T, args ...string) result {
	t.Helper()
	var output bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := run(ctx, append([]string{"download"}, args...), &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	var r result
	if err := json.Unmarshal(output.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDownloadConcurrentStreamsVerified(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	path := streamsFixture(t, s, 3, 1<<20, 64<<10)
	r := runStreamsJSON(t, "-manifest", path, "-streams", "3", "-stream-mbit", "0", "-connections", "4", "-read-kib", "128")
	st := r.Streams
	if r.Mode != "streams" || !r.Verified || st == nil || st.Count != 3 || len(st.PerStream) != 3 || st.Bytes != 3<<20 || st.AggregateMBps <= 0 || st.SlowestMBps <= 0 || st.P95TTFBSeconds <= 0 || st.P95TTFBSeconds < st.P50TTFBSeconds {
		t.Fatalf("report %+v streams %+v", r, st)
	}
	for _, p := range st.PerStream {
		if !p.Verified || p.Bytes != 1<<20 || p.Error != "" {
			t.Fatalf("stream %+v", p)
		}
	}
	// The engine must fetch each file separately: no stream rides another's
	// decoded segments.
	if r.Engine == nil || r.Engine.Fetches < 3*16 {
		t.Fatalf("engine %+v", r.Engine)
	}
}

func TestDownloadStreamsCountsStallsWhenPaceExceedsSupply(t *testing.T) {
	// Two connections at 250 ms per reply deliver about 0.5 MB/s of 64 KiB
	// articles, far below a 40 Mbit/s (5 MB/s) pace, so the paced reader
	// with no buffer must underrun.
	s := nntptest.Start(t, nntptest.Options{Latency: 250 * time.Millisecond})
	path := streamsFixture(t, s, 1, 1<<20, 64<<10)
	r := runStreamsJSON(t, "-manifest", path, "-streams", "1", "-stream-mbit", "40", "-stream-buffer", "0s", "-connections", "2", "-read-kib", "64")
	if !r.Verified || r.Streams.Stalls == 0 || r.Streams.StallSeconds <= 0 {
		t.Fatalf("streams %+v", r.Streams)
	}
}

func TestDownloadStreamsNeedsEnoughFiles(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	path := streamsFixture(t, s, 1, 1<<20, 64<<10)
	err := run(context.Background(), []string{"download", "-manifest", path, "-streams", "2"}, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("accepted more streams than fixture files")
	}
}

func TestPercentileNearestRank(t *testing.T) {
	values := []float64{5, 1, 4, 2, 3}
	if got := percentile(values, 0.95); got != 5 {
		t.Fatalf("p95 %v", got)
	}
	if got := percentile(values, 0.5); got != 3 {
		t.Fatalf("p50 %v", got)
	}
	if got := percentile(nil, 0.95); got != 0 {
		t.Fatalf("empty %v", got)
	}
}

func TestServeCapsTotalFixtureSize(t *testing.T) {
	err := run(context.Background(), []string{"serve", "-dir", t.TempDir(), "-size-mib", "1024", "-files", "3"}, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("accepted total fixture size exceeding limit")
	}
}

func TestDownloadRejectsInvalidPaceValues(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	path := streamsFixture(t, s, 1, 256<<10, 64<<10)
	for _, bad := range []string{"NaN", "+Inf", "-Inf", "-1"} {
		t.Run(bad, func(t *testing.T) {
			var out bytes.Buffer
			err := run(context.Background(), []string{"download", "-manifest", path, "-streams", "1", "-stream-mbit", bad}, &out, io.Discard)
			if err == nil {
				t.Fatalf("accepted invalid -stream-mbit=%s", bad)
			}
			if out.Len() != 0 {
				t.Fatalf("expected no report output on invalid pace, got %q", out.String())
			}
		})
	}
}

func TestDownloadConcurrentStreamsOverlapWithPlaybackReadAhead(t *testing.T) {
	// Hold each file's opening BODY until all three readers have requested
	// theirs. A sequential playback loop cannot cross this barrier.
	// The stream package checks read-ahead disk coverage. At this layer a
	// successful reader can use the hot buffer or join an in-flight fetch,
	// so zero disk hits is also a valid result.
	const (
		clipSize = 24 << 20
		partSize = 1 << 20
	)
	s := nntptest.Start(t, nntptest.Options{})
	path := streamsFixture(t, s, 3, clipSize, partSize)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var mu sync.Mutex
	started := make(map[string]bool)
	allStarted := make(chan struct{})
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && strings.HasPrefix(arg, "part1of") {
			mu.Lock()
			if !started[arg] {
				started[arg] = true
				if len(started) == 3 {
					close(allStarted)
				}
			}
			mu.Unlock()
			select {
			case <-allStarted:
			case <-ctx.Done():
			}
		}
		return nntptest.Fault{}
	})
	r := runStreamsJSON(t,
		"-manifest", path,
		"-streams", "3",
		"-stream-mbit", "160",
		"-stream-buffer", "100ms",
		"-hot-mib", "4",
		"-read-ahead-mib", "1",
		"-playback-read-ahead", "5m",
		"-connections", "6",
		"-read-kib", "1024",
	)
	st := r.Streams
	if !r.Verified || st == nil || st.Count != 3 || len(st.PerStream) != 3 {
		t.Fatalf("report %+v streams %+v", r, st)
	}
	for _, p := range st.PerStream {
		if !p.Verified || p.Bytes != clipSize || p.Error != "" {
			t.Fatalf("stream %+v", p)
		}
	}
	select {
	case <-allStarted:
	default:
		t.Fatal("the three readers did not overlap")
	}
	if r.Engine == nil || r.Engine.Fetches < 3*(clipSize/partSize) {
		t.Fatalf("engine %+v", r.Engine)
	}
}
