package wasm

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepHotFacts(t *testing.T) {
	for _, mode := range []string{"rank", "condition"} {
		t.Run(mode, func(t *testing.T) {
			p, err := testEngine(t).LoadJS("test.keep", "1", hotJS, nil, Limits{})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			playAfterLoad := p.hot.snapshot()
			keep, play := core.WithKeptBackground(t.Context()), core.WithExplicitPlay(t.Context())
			// Prove Play has a real, idle hot instance before starting the cold
			// Keep build. This fixture lease cannot queue or trigger a refill.
			playInstance, playLease, err := p.hot.getForRouteNow(play, "test readiness")
			if err != nil {
				t.Fatalf("Play fixture has no ready hot instance after load: %v (pool %+v)", err, playAfterLoad)
			}
			p.hot.putLease(playInstance, playLease, true)
			a := Candidate{ReleaseID: "same", Facts: json.RawMessage(`{"resolution":720,"group":"A"}`)}
			b := Candidate{ReleaseID: "same", Facts: json.RawMessage(`{"resolution":2160,"group":"B"}`)}
			build := p.keepHot.makeFn
			built := make(chan bool, 1)
			// Keep is still cold when Play runs. Leave the Keep build in flight
			// without racing QuickJS initialization against Play's lease budget.
			allowKeepBuild := make(chan struct{})
			releaseKeepBuild := sync.OnceFunc(func() { close(allowKeepBuild) })
			defer releaseKeepBuild()
			p.keepHot.makeFn = func(ctx context.Context) (instance, error) {
				_, limited := ctx.Deadline()
				built <- limited
				<-allowKeepBuild
				return build(ctx)
			}
			call := func(ctx context.Context, c Candidate, want bool) Outcome {
				t.Helper()
				if mode == "rank" {
					c.Facts = json.RawMessage(`{"counting":true}`)
					scores, out, err := p.RankBatch(ctx, []Candidate{c}, nil)
					if err != nil || len(scores) != 1 || want && scores[0] != 1 {
						t.Fatal(scores, out, err)
					}
					return out
				}
				// CondMatch reports a lease failure as a neutral result. Record
				// whether the load-time fill left Play an idle instance and
				// whether Keep's independent build was still running.
				isPlay := core.ExplicitPlay(ctx)
				var playBefore, keepBefore PoolStats
				if isPlay {
					playBefore = p.hot.snapshot()
					keepBefore = p.keepHot.snapshot()
				}
				ok, out, err := p.CondMatch(ctx, c, "is", json.RawMessage(`"B"`))
				if err != nil || ok != want {
					if isPlay {
						t.Logf("Play condition lease budget=%s, caller context error=%v", p.lim.RankPerCandidate, ctx.Err())
						t.Logf("Play pool after load: %+v, before call: %+v, after call: %+v", playAfterLoad, playBefore, p.hot.snapshot())
						t.Logf("Keep pool before Play: %+v, after Play: %+v", keepBefore, p.keepHot.snapshot())
					}
					t.Fatalf("condition match=%t, want %t, outcome=%+v, error=%v", ok, want, out, err)
				}
				return out
			}
			if out := call(keep, a, false); out.Status != StatusTimeout || out.SlowCandidates != 1 {
				t.Fatal("cold call", out)
			}
			if <-built {
				t.Fatal("cold build inherited candidate deadline")
			}
			if out := call(play, b, true); out.Status != StatusOK || out.MemoHits != 0 {
				t.Fatal("Play", out)
			}
			if state := p.keepHot.snapshot(); state.Building != 1 || state.Idle != 0 || state.InUse != 0 {
				t.Fatalf("Play ran without an isolated cold Keep build: %+v", state)
			}
			releaseKeepBuild()
			in, err := p.keepHot.get(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			p.keepHot.put(in, true)
			if out := call(keep, b, true); out.Status != StatusOK || out.SlowCandidates != 0 || out.MemoHits != 0 {
				t.Fatal("warm retry", out)
			}
			if len(built) != 0 {
				t.Fatal("repeated build")
			}
		})
	}
}

func TestKeepHotLease(t *testing.T) {
	p, err := testEngine(t).LoadJS("test.keep", "1", hotJS, nil, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := core.WithKeptBackground(t.Context())
	if _, _, err := p.hotInstance(ctx, "rank_key", time.Minute); err == nil {
		t.Fatal("cold call acquired an instance")
	}
	in, id, err := p.keepHot.getForRoute(ctx, "rank_key")
	if err == nil {
		defer p.hotFor(ctx).putLease(in, id, true)
	}
	if err != nil || p.hot.snapshot().InUse != 0 {
		t.Fatal("Keep holds playback instance", err)
	}
}

// The private instance is told whether it was leased before, and an instance
// whose delivery failed is not used again.
func TestKeepSettingsLease(t *testing.T) {
	p, err := testEngine(t).LoadJS("test.keep", "1", `let seen="none"; globalThis.handle = req => {
 if (req.path === "/ether/configure") { if (req.body.fail) return {status:500}; seen = JSON.stringify(req.body); return {status:200,body:{}}; }
 return {status:200,body:seen}; };`, nil, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var leased []bool
	doc := `{"v":1}`
	p.SetKeepSettings(func(_ context.Context, before bool) (Request, error) {
		leased = append(leased, before)
		return Request{Method: "POST", Path: "/ether/configure", Body: json.RawMessage(doc)}, nil
	}, func(resp Response) error {
		if resp.Status != 0 && (resp.Status < 200 || resp.Status >= 300) {
			return ErrMalformedResponse
		}
		return nil
	})
	ctx := core.WithKeptBackground(t.Context())
	call := func() (string, error) {
		resp, err := p.Call(ctx, Request{Method: "GET", Path: "/ether/health"})
		var got string
		_ = json.Unmarshal(resp.Body, &got)
		return got, err
	}
	if got, err := call(); err != nil || got != `{"v":1}` {
		t.Fatal(got, err)
	}
	doc = `{"fail":true}`
	p.SettingsCommitted()
	if _, err := call(); err == nil {
		t.Fatal("failed delivery was ignored")
	}
	doc = `{"v":2}`
	if got, err := call(); err != nil || got != `{"v":2}` {
		t.Fatal(got, err)
	}
	if len(leased) != 3 || leased[0] || !leased[1] || leased[2] {
		t.Fatalf("leased %v: the instance that refused its settings was reused", leased)
	}
}

// Keep's ranking instance is built in the background, one build at a time:
// a call while it is missing or building returns at once, and after a failed
// build (first build or replacement) no new build starts until the retry
// time. Play's instances are untouched.
func TestKeepHotBuilds(t *testing.T) {
	for _, engine := range []string{"js", "raw"} {
		for _, entry := range []string{"rank", "condition", "condition batch"} {
			t.Run(engine+"/"+entry, func(t *testing.T) {
				var p *Plugin
				if engine == "js" {
					var err error
					if p, err = testEngine(t).LoadJS("test.keep", "1", hotJS, nil, roomyHot()); err != nil {
						t.Fatal(err)
					}
					defer p.Close()
				} else {
					p = loadRaw(t, testEngine(t), "rawplugin.wasm", newFakeHost(), roomyHot())
				}
				q := p.keepHot
				var now atomic.Int64
				now.Store(time.Unix(1800000000, 0).UnixNano())
				q.clock = func() time.Time { return time.Unix(0, now.Load()) }
				build := q.makeFn
				var builds atomic.Int32
				var fail atomic.Bool
				var block atomic.Bool
				release := make(chan struct{})
				q.makeFn = func(ctx context.Context) (instance, error) {
					builds.Add(1)
					if block.Load() {
						<-release
					}
					if fail.Load() {
						return nil, errors.New("build failed")
					}
					return build(ctx)
				}
				settle := func() {
					t.Helper()
					for q.snapshot().Building != 0 {
						runtime.Gosched()
					}
				}
				keep := core.WithKeptBackground(t.Context())
				c := Candidate{ReleaseID: "r", Facts: json.RawMessage(`{"group":"B"}`)}
				ready := func(ctx context.Context) bool {
					t.Helper()
					switch entry {
					case "rank":
						_, out, err := p.RankBatch(ctx, []Candidate{c}, nil)
						return err == nil && out.Status == StatusOK && out.SlowCandidates == 0
					case "condition":
						_, out, err := p.CondMatch(ctx, c, "is", json.RawMessage(`"B"`))
						return err == nil && out.Status == StatusOK && out.SlowCandidates == 0
					}
					_, out, err := p.CondBatch(ctx, []Candidate{c}, "is", json.RawMessage(`"B"`))
					return err == nil && out.SlowCandidates == 0
				}
				// A call starts at most one build in the background. Let it
				// finish, or reach the gate, before counting.
				step := func(name string, wantReady bool, wantBuilds int32) {
					t.Helper()
					got := ready(keep)
					if !block.Load() {
						settle()
					} else {
						for q.snapshot().Building != 0 && builds.Load() < wantBuilds {
							runtime.Gosched()
						}
					}
					if got != wantReady || builds.Load() != wantBuilds {
						t.Fatalf("%s: ready %t, builds %d; want %t, %d", name, got, builds.Load(), wantReady, wantBuilds)
					}
				}
				fail.Store(true)
				step("cold", false, 1)
				settle()
				step("after a failed build", false, 1)
				// Play's own pool still builds while Keep's waits.
				for p.hot.snapshot().Building != 0 {
					runtime.Gosched()
				}
				playBuild := p.hot.makeFn
				var playBuilds atomic.Int32
				p.hot.makeFn = func(ctx context.Context) (instance, error) {
					playBuilds.Add(1)
					return playBuild(ctx)
				}
				play := core.WithExplicitPlay(t.Context())
				in, id, err := p.hot.getForRoute(play, "rank_key")
				if err != nil {
					t.Fatal(err)
				}
				p.hot.putLease(in, id, false)
				for p.hot.snapshot().Building != 0 {
					runtime.Gosched()
				}
				if playBuilds.Load() != 1 || !ready(play) || builds.Load() != 1 {
					t.Fatalf("during Keep's wait: Play builds %d, Keep builds %d", playBuilds.Load(), builds.Load())
				}
				now.Add(int64(29 * time.Second))
				fail.Store(false)
				step("29 s after the failure", false, 1)
				now.Add(int64(time.Second))
				block.Store(true)
				step("30 s after the failure", false, 2)
				got := make(chan error, 1)
				go func() {
					_, _, err := p.hotInstance(keep, "rank_key", time.Hour)
					got <- err
				}()
				for waited := false; !waited; {
					select {
					case err := <-got:
						if err == nil {
							t.Fatal("leased an instance still being built")
						}
						waited = true
					default:
						if q.snapshot().Waiting != 0 {
							close(release)
							t.Fatal("Keep queued behind its own build")
						}
						runtime.Gosched()
					}
				}
				step("while building", false, 2)
				block.Store(false)
				close(release)
				settle()
				step("built", true, 2)
				// An instance that failed in use is replaced in the background.
				in, id, err = q.getForRoute(keep, "rank_key")
				if err != nil {
					t.Fatal(err)
				}
				fail.Store(true)
				q.putLease(in, id, false)
				settle()
				step("after a failed replacement", false, 3)
				now.Add(int64(29 * time.Second))
				fail.Store(false)
				step("29 s after the failed replacement", false, 3)
				now.Add(int64(time.Second))
				step("replacement retried", false, 4)
				settle()
				step("recovered", true, 4)
				if !ready(play) || builds.Load() != 4 {
					t.Fatal("Play used the Keep instance")
				}
			})
		}
	}
}
