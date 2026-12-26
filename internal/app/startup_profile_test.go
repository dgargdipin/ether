package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

// startupProfileEnv runs TestStartupConstructionProfile: it starts a server
// on the perf gate's libraries and prints how long every startup phase took
// from the open database to the first request served with real handlers.
// The value names a directory that caches the generated libraries.
const startupProfileEnv = "ETHER_STARTUP_PROFILE"

// phaseRecorder keeps every "startup phase" record a server logs.
type phaseRecorder struct {
	mu     sync.Mutex
	phases []recordedPhase
	start  time.Time
	opened time.Time
}

type recordedPhase struct {
	name     string
	duration time.Duration
	at       time.Duration
}

func (r *phaseRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *phaseRecorder) WithAttrs([]slog.Attr) slog.Handler       { return r }
func (r *phaseRecorder) WithGroup(string) slog.Handler            { return r }
func (r *phaseRecorder) Handle(_ context.Context, rec slog.Record) error {
	if rec.Message != "startup phase" {
		return nil
	}
	var p recordedPhase
	rec.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "phase":
			p.name = a.Value.String()
		case "duration":
			p.duration = a.Value.Duration()
		}
		return true
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	p.at = rec.Time.Sub(r.start)
	if p.name == "open database and apply schema updates" {
		r.opened = rec.Time
	}
	r.phases = append(r.phases, p)
	return nil
}

func TestStartupConstructionProfile(t *testing.T) {
	cache := os.Getenv(startupProfileEnv)
	if cache == "" {
		t.Skip("set " + startupProfileEnv + "=<fixture cache dir> to profile startup on the perf gate's libraries")
	}
	for _, c := range []struct {
		name  string
		scale perfharness.Scale
	}{{"1x", perfharness.SmallScale}, {"10x", perfharness.LargeScale}} {
		t.Run(c.name, func(t *testing.T) {
			profileStartup(t, cache, c.name, c.scale)
		})
	}
}

func profileStartup(t *testing.T, cache, name string, scale perfharness.Scale) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(cache, fmt.Sprintf("startup-profile-v1-%d.db", scale.Rows()))
	if _, err := os.Stat(fixture); err != nil {
		built := t.TempDir()
		db, err := store.Open(ctx, built)
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		if err := perfharness.Generate(ctx, db, scale, perfGateNow()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, fixture+".new"); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if err := os.Rename(fixture+".new", fixture); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: generated %d rows in %s", name, scale.Rows(), time.Since(started).Round(time.Millisecond))
	}
	if err := cloneFile(fixture, filepath.Join(dir, "ether.db")); err != nil {
		t.Fatal(err)
	}
	configurePerfScale(t, dir, true, nil)
	// Profile with the FFmpeg this machine has, as a server would.
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error { c.Transcode.FFmpegPath = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	cfg.Close()

	// The first start of a generated library also runs its one-time
	// upgrades and seeding; the second is a server restarting.
	for _, label := range []string{"first start", "restart"} {
		measureStart(t, dir, name+" "+label, scale)
	}
}

func measureStart(t *testing.T, dir, name string, scale perfharness.Scale) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := filepath.Join(dir, "ether.db")
	stopWork := store.AccountSQLiteWork(path)
	defer stopWork()
	if out := os.Getenv("ETHER_STARTUP_PROFILE_CPU"); out != "" {
		f, err := os.Create(out + "-" + strings.ReplaceAll(name, " ", "-") + ".pprof")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := pprof.StartCPUProfile(f); err != nil {
			t.Fatal(err)
		}
		defer pprof.StopCPUProfile()
	}
	samples := map[string]int{}
	stopSampling := make(chan struct{})
	sampled := make(chan struct{})
	if os.Getenv("ETHER_STARTUP_PROFILE_WALL") != "" {
		go func() {
			defer close(sampled)
			buf := make([]byte, 64<<20)
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-stopSampling:
					return
				case <-tick.C:
				}
				n := runtime.Stack(buf, true)
				for _, g := range strings.Split(string(buf[:n]), "\n\n") {
					if !strings.Contains(g, "app.New(") && !strings.Contains(g, "app.(*App).Run(") {
						continue
					}
					lines := strings.Split(g, "\n")
					state := lines[0]
					if i := strings.Index(state, "["); i >= 0 {
						state = state[i:]
						if j := strings.Index(state, ","); j >= 0 {
							state = state[:j] + "]"
						}
					}
					seen := map[string]bool{}
					for i := 1; i+1 < len(lines); i += 2 {
						fn := lines[i]
						if !strings.HasPrefix(fn, "github.com/braedonsaunders/ether/") {
							continue
						}
						if k := strings.LastIndex(fn, "("); k > 0 {
							fn = fn[:k]
						}
						fn = strings.TrimPrefix(fn, "github.com/braedonsaunders/ether/internal/")
						if !seen[fn] {
							seen[fn] = true
							samples["incl "+fn]++
						}
					}
					var frames []string
					for i := 1; i+1 < len(lines) && len(frames) < 4; i += 2 {
						fn := lines[i]
						if strings.HasPrefix(fn, "github.com/braedonsaunders/ether/") {
							if k := strings.LastIndex(fn, "("); k > 0 {
								fn = fn[:k]
							}
							frames = append(frames, strings.TrimPrefix(fn, "github.com/braedonsaunders/ether/internal/"))
						}
					}
					samples["leaf "+state+" "+strings.Join(frames, " < ")]++
				}
			}
		}()
	} else {
		close(sampled)
	}
	rec := &phaseRecorder{start: time.Now()}
	front := newFrontDoor(startup.NewTracker("test", nil), quietLog())
	server := readNodeFacts(dir, os.Getenv).Server
	server.Port, server.ConsolePort, server.BindAddress = 0, 0, "127.0.0.1"
	if err := front.bind(server, false); err != nil {
		t.Fatal(err)
	}
	defer front.close()
	a, err := New(ctx, Options{DataDir: dir, Logger: slog.New(rec), front: front, CatalogNow: perfGateNow, fixtureNow: perfGateNow,
		fixtureDisablePluginScheduler: true, fixtureEphemeralFrontendPorts: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-a.listening.channel():
	case err := <-done:
		t.Fatalf("run ended before listening: %v", err)
	}
	listening := time.Now()
	pprof.StopCPUProfile()
	close(stopSampling)
	<-sampled
	work := statementShapes(store.SQLiteWork(path))
	cancel()
	<-done

	rec.mu.Lock()
	defer rec.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%d catalogue rows): database open to listening %s\n", name, scale.Rows(), listening.Sub(rec.opened).Round(time.Millisecond))
	phases := append([]recordedPhase(nil), rec.phases...)
	sort.SliceStable(phases, func(i, j int) bool { return phases[i].at < phases[j].at })
	for _, p := range phases {
		fmt.Fprintf(&b, "  %-55s %10s  (ended at +%s)\n", p.name, p.duration.Round(time.Millisecond/10), p.at.Round(time.Millisecond))
	}
	shapes := make([]string, 0, len(work))
	for shape := range work {
		shapes = append(shapes, shape)
	}
	sort.Slice(shapes, func(i, j int) bool { return work[shapes[i]].Pages > work[shapes[j]].Pages })
	fmt.Fprintf(&b, "statements until listening: %d shapes, %d pages\n", len(work), totalPages(work))
	for _, shape := range shapes[:min(40, len(shapes))] {
		text := shape
		if len(text) > 220 {
			text = text[:220] + " ..."
		}
		fmt.Fprintf(&b, "  %8d pages %5d runs  %s\n", work[shape].Pages, work[shape].Runs, text)
	}
	keys := make([]string, 0, len(samples))
	for k := range samples {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return samples[keys[i]] > samples[keys[j]] })
	for _, k := range keys[:min(150, len(keys))] {
		fmt.Fprintf(&b, "  %5d x 5ms %s\n", samples[k], k)
	}
	t.Log("\n" + b.String())
}
