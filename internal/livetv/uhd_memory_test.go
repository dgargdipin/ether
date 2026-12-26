package livetv

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// TestUHDChannelMemory runs a real 4K channel over a change of programme and a
// source that stops for a while, and reports Ether's own memory:
//
//	ETHER_UHD_FILMS=/dir/film-a.mkv,/dir/film-b.mkv go test ./internal/livetv -run TestUHDChannelMemory -v
//
// ETHER_UHD_CHANNELS runs several at once, ETHER_UHD_PROFILE writes heap profiles.
func TestUHDChannelMemory(t *testing.T) {
	films := strings.Split(os.Getenv("ETHER_UHD_FILMS"), ",")
	if len(films) < 2 {
		t.Skip("set ETHER_UHD_FILMS to two 4K films")
	}
	logs := &uhdLog{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "auto"}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var stall atomic.Int64 // milliseconds every read waits
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(filepath.Base(r.URL.Path))
		f, err := os.Open(films[n%len(films)])
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer f.Close()
		http.ServeContent(w, r, "film.mkv", time.Time{}, &stallingFile{f, &stall})
	}))
	defer server.Close()
	pb := &filmPlayback{url: server.URL, films: films, facts: map[int]*core.MediaInfo{}}
	for n, film := range films {
		if pb.facts[n], err = m.Probe(t.Context(), film); err != nil {
			t.Fatal(err)
		}
	}
	tc := &measuredUHDTranscoder{Manager: m}
	s := testService(t, Options{Playback: pb, Transcoder: tc, Logger: log})
	channels := 1
	if n, err := strconv.Atoi(os.Getenv("ETHER_UHD_CHANNELS")); err == nil {
		channels = n
	}
	before := memoryNow()
	watch := watchMemory(before)
	report := func(phase string) {
		heap, rss := watch.take()
		t.Logf("%-28s live heap +%4d MB, process +%4d MB, %d of %d pictures held", phase, heap>>20, rss>>20, tc.held.Swap(0), tc.ticks.Swap(0))
	}
	for n := range channels {
		c := testChannel()
		c.ID, c.Name, c.Number = fmt.Sprint("uhd", n), fmt.Sprint("UHD ", n), fmt.Sprint(70+n)
		c.Items = []Item{{Key: core.MovieKey(int64(2*n) + 1), Title: "A", DurationMS: 45000}, {Key: core.MovieKey(int64(2*n) + 2), Title: "B", DurationMS: 600000}}
		c.Epoch = time.Now().Add(-15 * time.Second)
		if c, err = s.SaveChannel(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		ss := &session{info: SessionInfo{ID: fmt.Sprint("viewer", n), Channel: c}, user: core.User{ID: 1, IsOwner: true}, caps: core.ClientCaps{VideoCodecs: []string{"hevc", "h264"}}}
		began := time.Now()
		if err := s.startBroadcast(t.Context(), ss); err != nil {
			t.Fatal(err)
		}
		defer ss.broadcast.close()
		b := ss.broadcast.broadcast
		t.Logf("channel %d at %dp after %s", n, b.format.Height, time.Since(began).Round(time.Millisecond))
		if b.format.Height != 2160 {
			t.Fatal("not a 4K channel")
		}
		time.Sleep(12 * time.Second)
		report(fmt.Sprintf("channel %d playing", n+1))
	}
	profile(t, "playing")
	dump := func() { _ = os.WriteFile(os.Getenv("ETHER_UHD_LOG"), []byte(logs.from(0)), 0o600) }
	if os.Getenv("ETHER_UHD_LOG") != "" {
		dump()
		defer dump()
	}
	time.Sleep(25 * time.Second) // over the change
	report("change of programme")
	for _, ms := range []int64{1000, 3000, 4500, 6000} {
		mark := logs.len()
		stall.Store(ms)
		time.Sleep(time.Duration(ms) * time.Millisecond)
		stall.Store(0)
		time.Sleep(5 * time.Second)
		report(fmt.Sprintf("source silent for %d ms", ms))
		if found := troubles(logs.from(mark)); found != "" {
			t.Logf("  %s", found)
		}
	}
	t.Logf("whole run: %s", troubles(logs.from(0)))
}

type measuredUHDTranscoder struct {
	*transcode.Manager
	ticks, held atomic.Int64 // pictures sent to encoders, and those that repeat the last one
}

func (m *measuredUHDTranscoder) StartEncoder(ctx context.Context, r transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	enc, err := m.Manager.StartEncoder(ctx, r)
	if err != nil {
		return nil, err
	}
	return &countingEncoder{ContinuousEncoder: enc, m: m}, nil
}

type countingEncoder struct {
	transcode.ContinuousEncoder
	m    *measuredUHDTranscoder
	last *byte
}

func (e *countingEncoder) WriteShared(ctx context.Context, f transcode.RawFrame) error {
	e.m.ticks.Add(1)
	if e.last == &f.Video[0] {
		e.m.held.Add(1)
	}
	e.last = &f.Video[0]
	return e.ContinuousEncoder.(interface {
		WriteShared(context.Context, transcode.RawFrame) error
	}).WriteShared(ctx, f)
}

func (*measuredUHDTranscoder) ChannelCapability() (transcode.ChannelCapability, bool) {
	return *uhdMeasured(2.4), true
}

type stallingFile struct {
	io.ReadSeeker // only these, so nothing copies the file past Read
	stall         *atomic.Int64
}

func (f *stallingFile) Read(p []byte) (int, error) {
	for f.stall.Load() > 0 {
		time.Sleep(5 * time.Millisecond)
	}
	return f.ReadSeeker.Read(p[:min(len(p), 256<<10)])
}

type filmPlayback struct {
	fakePlayback
	url   string
	films []string
	facts map[int]*core.MediaInfo
}

func (p *filmPlayback) PrepareChannel(_ context.Context, _ *core.User, key core.RatingKey, _ core.ClientCaps, _ string) (*core.PlaySession, error) {
	n := int(uint64(key) - uint64(core.MovieKey(1)))
	return &core.PlaySession{ID: strconv.Itoa(n), Key: key, Info: *p.facts[n%len(p.films)], Resolution: &core.Resolution{Release: core.Release{ID: fmt.Sprint("film", n)}}}, nil
}
func (p *filmPlayback) InputURL(id string) string { return p.url + "/" + id }

type uhdLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *uhdLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *uhdLog) len() int { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.Len() }
func (b *uhdLog) from(at int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf.Bytes()[at:])
}

func troubles(log string) string {
	counts := map[string]int{}
	for line := range strings.Lines(log) {
		for _, what := range []string{"level=WARN", "level=ERROR", "repeating=true", "broadcast input stalled", "published late", "broadcast output switched"} {
			if strings.Contains(line, what) {
				counts[what]++
				if what == "level=WARN" || what == "level=ERROR" {
					_, msg, _ := strings.Cut(line, "msg=")
					counts[msg[:min(60, len(msg))]]++
				}
			}
		}
	}
	var out []string
	for what, n := range counts {
		out = append(out, fmt.Sprintf("%s: %d", strings.TrimSpace(what), n))
	}
	slices.Sort(out)
	return strings.Join(out, "; ")
}

type memory struct{ heap, rss int64 }

func memoryNow() memory {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	out, _ := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	kb, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return memory{int64(stats.HeapAlloc), kb << 10}
}

type memoryWatch struct {
	mu         sync.Mutex
	base, peak memory
	live       int64
}

// watchMemory follows the peaks. Live heap is what a collection just left.
func watchMemory(base memory) *memoryWatch {
	w := &memoryWatch{base: base}
	go func() {
		var last uint32
		for {
			time.Sleep(50 * time.Millisecond)
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			now := memoryNow()
			w.mu.Lock()
			if stats.NumGC != last {
				last = stats.NumGC
				w.live = max(w.live, int64(stats.NextGC)/2)
			}
			w.peak.rss = max(w.peak.rss, now.rss)
			w.mu.Unlock()
		}
	}()
	return w
}

func (w *memoryWatch) take() (live, rss int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	live, rss = w.live-w.base.heap, w.peak.rss-w.base.rss
	w.live, w.peak = 0, memory{}
	return live, rss
}

func profile(t *testing.T, name string) {
	dir := os.Getenv("ETHER_UHD_PROFILE")
	if dir == "" {
		return
	}
	runtime.GC()
	f, err := os.Create(filepath.Join(dir, name+".pb.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := pprof.Lookup("heap").WriteTo(f, 0); err != nil && err != io.EOF {
		t.Fatal(err)
	}
}
