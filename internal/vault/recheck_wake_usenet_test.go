package vault

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

// With the real Usenet fetcher: a walk parked because the provider refuses
// its login resumes, once, when only the credentials are fixed (the
// provider set and so the scope stay the same), through the fetcher's own
// state callback, and clears the record.
func TestRecheckResumesWhenTheCredentialsAreFixed(t *testing.T) {
	ctx := t.Context()
	run := newRecheckRun(t)
	srv := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	if _, err := srv.AddYenc("a@x", []byte("movie bytes"), yenc.EncodeOptions{Name: "movie.mkv"}); err != nil {
		t.Fatal(err)
	}
	var walk atomic.Pointer[Rechecker]
	var wakes atomic.Int32 // state callbacks
	bad := srv.Provider("p", 2)
	bad.Password = "wrong"
	f := usenet.New([]config.UsenetProvider{bad}, usenet.Options{MinIdle: -1, OnStateChange: func() {
		wakes.Add(1)
		walk.Load().WakeAfterLockout() // also called while the fetcher is built, before any walk
	}})
	defer f.Close()
	_, _ = f.VerifyArticles(ctx, []string{"a@x"}, []string{"g"}) // the login is refused
	scope, locked := f.Scope()
	if !locked || scope == "" {
		t.Fatalf("provider not locked out: scope %q locked %v", scope, locked)
	}
	run.setScope(scope)
	run.add("a", "S1", 10)
	p := &pendingWaits{clock: run.now, waits: make(chan time.Duration, 8)}
	r := NewRechecker(run.lib, f, f.Scope, nil)
	defer r.Close()
	r.now, r.wait = p.now, p.wait
	run.lib.leaseNow = func() int64 { return p.now().UnixMilli() }
	idle := make(chan bool, 4)
	r.onIdle = func() { idle <- r.parked.Load() }
	walk.Store(r)
	r.Kick()
	select {
	case parked := <-idle:
		if !parked {
			t.Fatal("the walk ended instead of parking")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the walk did not park")
	}
	run.expect("while locked out", run.state("a"), deadOn("S1"))
	before := wakes.Load()
	good := srv.Provider("p", 2)
	f.UpdateConfig(config.Usenet{Providers: []config.UsenetProvider{good}, MinIdle: -1})
	if again, locked := f.Scope(); again != scope || locked {
		t.Fatalf("after the fix: scope %q (was %q) locked %v", again, scope, locked)
	}
	if wakes.Load() == before {
		t.Fatal("no state callback for the fixed credentials")
	}
	select {
	case d := <-p.waits: // the pause after its check
		if d != time.Hour/recheckPerHour {
			t.Fatalf("pause %v after the check", d)
		}
	case <-idle:
		t.Fatal("idle before checking")
	case <-time.After(10 * time.Second):
		t.Fatal("the walk was not woken")
	}
	run.expect("after the fix", run.state("a"), wholeNow)
}
