package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// upkeepHash is the 40-character hex info hash numbered i.
func upkeepHash(i int) string { return fmt.Sprintf("%040x", i) }

// upkeepRD is a fake Real-Debrid: each API key has a list of n torrents
// (ids <key>-<i>, hashes upkeepHash(i), all downloaded), served by offset
// and limit. Anything but GET /torrents fails the test.
type upkeepRD struct {
	t        *testing.T
	sizes    map[string]int
	mu       sync.Mutex
	requests []string // "<key>@<offset>/<limit>"
	onPage   func(key string, offset int)
	onServe  func(*http.Request) // runs before a page is written
}

func (f *upkeepRD) start() string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.Method != http.MethodGet || r.URL.Path != "/torrents" {
			f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		f.mu.Lock()
		f.requests = append(f.requests, fmt.Sprintf("%s@%d/%d", key, offset, limit))
		n, onPage, onServe := f.sizes[key], f.onPage, f.onServe
		f.mu.Unlock()
		if onPage != nil {
			onPage(key, offset)
		}
		if onServe != nil {
			onServe(r)
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(n))
		var rows []map[string]string
		for i := offset; i < min(n, offset+limit); i++ {
			rows = append(rows, map[string]string{"id": strconv.Itoa(i + 1), "hash": upkeepHash(i), "status": "downloaded"})
		}
		_ = json.NewEncoder(w).Encode(rows)
	}))
	f.t.Cleanup(srv.Close)
	return srv.URL
}

func (f *upkeepRD) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *upkeepRD) setOnPage(fn func(string, int)) {
	f.mu.Lock()
	f.onPage = fn
	f.mu.Unlock()
}

type upkeepFixture struct {
	rd        *upkeepRD
	svc       *debrid.Service
	now       time.Time
	enabled   atomic.Bool
	busy      atomic.Bool
	revision  atomic.Uint64
	epoch     atomic.Int64
	attempted time.Time // the shared record of the last started pass
	pinList   []resolver.Pin
	mu        sync.Mutex
	saved     []map[string]resolver.PinUpkeep
	savedAt   time.Time
	saveErr   error
	claimErr  error
	beforeVal func() // runs inside save, before the validity check
	// beforeClaim runs inside claim, before it compares
	beforeClaim func()
}

func newUpkeepFixture(t *testing.T, sizes map[string]int) *upkeepFixture {
	f := &upkeepFixture{rd: &upkeepRD{t: t, sizes: sizes}, now: time.Unix(1_800_000_000, 0)}
	base := f.rd.start()
	var accounts []config.DebridProvider
	for _, key := range []string{"key-a", "key-b"} {
		if _, ok := sizes[key]; ok {
			accounts = append(accounts, config.DebridProvider{ID: key, Name: key, Kind: config.DebridRealDebrid, APIKey: key, Enabled: true})
		}
	}
	f.svc = debrid.NewService(config.Debrid{Providers: accounts}, debrid.Options{ProviderOptions: debrid.ProviderOptions{BaseURL: base}})
	f.enabled.Store(true)
	f.epoch.Store(1)
	f.pinList = []resolver.Pin{
		upkeepPin(core.MovieKey(1), strings.ToUpper(upkeepHash(1)), true, core.ProtocolTorrent),
		upkeepPin(core.MovieKey(2), upkeepHash(1), true, core.ProtocolTorrent), // same torrent
		upkeepPin(core.MovieKey(3), upkeepHash(99999), true, core.ProtocolTorrent),
		upkeepPin(core.MovieKey(4), upkeepHash(2), false, core.ProtocolTorrent), // strict
		upkeepPin(core.MovieKey(5), "", true, ""),                               // Usenet
	}
	return f
}

func upkeepPin(key core.RatingKey, hash string, fallback bool, protocol string) resolver.Pin {
	return resolver.Pin{TitleKey: key, Fallback: fallback, Release: core.Release{ID: "r-" + hash, Protocol: protocol, InfoHash: hash}}
}

func (f *upkeepFixture) pass() pinUpkeep {
	return pinUpkeep{
		now:      func() time.Time { return f.now },
		enabled:  f.enabled.Load,
		busy:     func(context.Context) (bool, error) { return f.busy.Load(), nil },
		revision: f.revision.Load,
		epoch:    f.epoch.Load,
		pins:     func() []resolver.Pin { return f.pinList },
		last: func(context.Context) (time.Time, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.savedAt, nil
		},
		attempted: func(context.Context) (time.Time, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.attempted, nil
		},
		claim: func(_ context.Context, at time.Time) (bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.beforeClaim != nil {
				f.beforeClaim()
			}
			if f.claimErr != nil {
				return false, f.claimErr
			}
			if !f.attempted.IsZero() && at.Sub(f.attempted) < pinUpkeepEvery {
				return false, nil
			}
			f.attempted = at
			return true, nil
		},
		held:  f.svc.HeldTorrents,
		watch: 10 * time.Millisecond,
		save: func(_ context.Context, at time.Time, held map[string]resolver.PinUpkeep, valid func() error) error {
			if f.beforeVal != nil {
				f.beforeVal()
			}
			if err := valid(); err != nil {
				return err
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.saveErr != nil {
				return f.saveErr
			}
			f.saved = append(f.saved, held)
			if len(held) == 0 {
				f.savedAt = time.Time{} // an empty table has no last pass
			} else {
				f.savedAt = at
			}
			return nil
		},
	}
}

func (f *upkeepFixture) saves() []map[string]resolver.PinUpkeep {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.saved
}

func TestPinUpkeepPassRunsAtMostDaily(t *testing.T) {
	f := newUpkeepFixture(t, map[string]int{"key-a": 3})
	ctx := context.Background()
	if err := f.pass().pass(ctx); err != nil {
		t.Fatal(err)
	}
	saves := f.saves()
	if len(saves) != 1 || len(saves[0]) != 2 || saves[0][upkeepHash(1)] != resolver.UpkeepReady || saves[0][upkeepHash(99999)] != resolver.UpkeepMissing {
		t.Fatalf("first pass saved %v", saves)
	}
	if got := f.rd.seen(); len(got) != 1 {
		t.Fatalf("requests %v, want one list page", got)
	}
	f.now = f.now.Add(23 * time.Hour)
	if err := f.pass().pass(ctx); err != nil || len(f.saves()) != 1 || len(f.rd.seen()) != 1 {
		t.Fatalf("pass within a day: err=%v saves=%d requests=%v", err, len(f.saves()), f.rd.seen())
	}
	f.now = f.now.Add(time.Hour)
	if err := f.pass().pass(ctx); err != nil || len(f.saves()) != 2 || len(f.rd.seen()) != 2 {
		t.Fatalf("pass after a day: err=%v saves=%d requests=%v", err, len(f.saves()), f.rd.seen())
	}
}

func TestPinUpkeepPassNeedsTheSwitchIdleAndLeadership(t *testing.T) {
	f := newUpkeepFixture(t, map[string]int{"key-a": 3})
	ctx := context.Background()
	f.enabled.Store(false)
	if err := f.pass().pass(ctx); err != nil {
		t.Fatal(err)
	}
	f.enabled.Store(true)
	f.busy.Store(true)
	if err := f.pass().pass(ctx); err != nil {
		t.Fatal(err)
	}
	f.busy.Store(false)
	f.epoch.Store(0)
	if err := f.pass().pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.rd.seen()) != 0 || len(f.saves()) != 0 {
		t.Fatalf("requests %v saves %d", f.rd.seen(), len(f.saves()))
	}
}

// Anything that changes during the first page of a two-page account stops
// the pass before its next request, and nothing is published.
func TestPinUpkeepPassStopsBeforeTheNextPage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *upkeepFixture)
	}{
		{"playback starts", func(f *upkeepFixture) { f.busy.Store(true) }},
		{"switch turned off", func(f *upkeepFixture) { f.enabled.Store(false) }},
		{"switch turned off and on again", func(f *upkeepFixture) { f.revision.Add(2) }},
		{"leadership lost", func(f *upkeepFixture) { f.epoch.Store(0) }},
		{"leadership lost and regained", func(f *upkeepFixture) { f.epoch.Store(2) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpkeepFixture(t, map[string]int{"key-a": 5001, "key-b": 3})
			f.rd.setOnPage(func(string, int) { tc.change(f) })
			if err := f.pass().pass(context.Background()); err == nil {
				t.Fatal("pass completed")
			}
			if got := f.rd.seen(); len(got) != 1 || got[0] != "key-a@0/5000" {
				t.Fatalf("requests %v, want only the first page", got)
			}
			if len(f.saves()) != 0 {
				t.Fatalf("saved %v", f.saves())
			}
		})
	}
	// It runs in full once nothing changes: both pages of a and the head
	// check, then b.
	f := newUpkeepFixture(t, map[string]int{"key-a": 5001, "key-b": 3})
	if err := f.pass().pass(context.Background()); err != nil || len(f.saves()) != 1 {
		t.Fatalf("err=%v saves=%v", err, f.saves())
	}
	if got := f.rd.seen(); len(got) != 4 {
		t.Fatalf("requests %v, want both pages of a, its head check and one page of b", got)
	}
}

// A change after the last list request is caught before or inside the save.
func TestPinUpkeepPassDiscardedByALateChange(t *testing.T) {
	f := newUpkeepFixture(t, map[string]int{"key-a": 3, "key-b": 3})
	// An account removed during the read.
	var once sync.Once
	f.rd.setOnPage(func(string, int) {
		once.Do(func() {
			f.svc.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "key-a", Name: "key-a", Kind: config.DebridRealDebrid, APIKey: "key-a", Enabled: true}}})
		})
	})
	if err := f.pass().pass(context.Background()); !errors.Is(err, debrid.ErrAccountsChanged) || len(f.saves()) != 0 {
		t.Fatalf("accounts changed mid-pass: err=%v saves=%v", err, f.saves())
	}
	f.rd.setOnPage(nil)
	// A settings change, or leadership lost, between the check before the
	// save and its commit.
	for _, change := range []func(){func() { f.revision.Add(1) }, func() { f.epoch.Add(1) }} {
		f.now = f.now.Add(pinUpkeepEvery)
		f.beforeVal = change
		if err := f.pass().pass(context.Background()); !errors.Is(err, errPinUpkeepStopped) || len(f.saves()) != 0 {
			t.Fatalf("late change: err=%v saves=%v", err, f.saves())
		}
	}
}

// With no preferred torrent pins left, a pass clears the stored results
// without reading any account, and then does nothing.
func TestPinUpkeepPassClearsWhenNoPinsAreLeft(t *testing.T) {
	f := newUpkeepFixture(t, map[string]int{"key-a": 3})
	if err := f.pass().pass(context.Background()); err != nil || len(f.saves()) != 1 {
		t.Fatalf("err=%v saves=%v", err, f.saves())
	}
	f.pinList = f.pinList[3:] // the strict and the Usenet pin remain
	f.now = f.now.Add(time.Hour)
	if err := f.pass().pass(context.Background()); err != nil || len(f.saves()) != 2 || len(f.saves()[1]) != 0 {
		t.Fatalf("clear: err=%v saves=%v", err, f.saves())
	}
	if err := f.pass().pass(context.Background()); err != nil || len(f.saves()) != 2 || len(f.rd.seen()) != 1 {
		t.Fatalf("after clearing: err=%v saves=%v requests=%v", err, f.saves(), f.rd.seen())
	}
}

// Playback starting while a list page is being read cancels that request
// rather than letting it finish, and the pass saves nothing.
func TestPinUpkeepCancelsTheReadWhenPlaybackStarts(t *testing.T) {
	f := newUpkeepFixture(t, map[string]int{"key-a": 3})
	cancelled := make(chan bool, 1)
	f.rd.mu.Lock()
	f.rd.onServe = func(r *http.Request) {
		f.busy.Store(true)
		select {
		case <-r.Context().Done():
			cancelled <- true
		case <-time.After(time.Minute): // a hang guard
			cancelled <- false
		}
	}
	f.rd.mu.Unlock()
	u := f.pass()
	// The cause the read's context ended with, taken as the read returns:
	// only the pass's watcher sets one. The provider's own request timeout
	// ends the request without cancelling this context.
	var cause error
	read := u.held
	u.held = func(ctx context.Context, hashes []string) (map[string]string, error) {
		held, err := read(ctx, hashes)
		cause = context.Cause(ctx)
		return held, err
	}
	err := u.pass(context.Background())
	if !<-cancelled {
		t.Fatal("the page request ran on after playback started")
	}
	if !errors.Is(cause, errPinUpkeepStopped) {
		t.Fatalf("the read ended with cause %v, want the watcher's stop for playback", cause)
	}
	if !errors.Is(err, errPinUpkeepStopped) || len(f.saves()) != 0 {
		t.Fatalf("err=%v saves=%v, want a pass stopped for playback that saves nothing", err, f.saves())
	}
}

// Playback seen at any moment of the read discards the pass, even when the
// read itself finished and playback ended before the save.
func TestPinUpkeepDiscardsAPassThatSawPlayback(t *testing.T) {
	f := newUpkeepFixture(t, map[string]int{"key-a": 3})
	u := f.pass()
	u.held = func(ctx context.Context, hashes []string) (map[string]string, error) {
		f.busy.Store(true)
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute): // a hang guard
			t.Error("the read ran on after playback started")
		}
		f.busy.Store(false)
		return map[string]string{upkeepHash(1): debrid.HeldMissing}, nil
	}
	if err := u.pass(context.Background()); err == nil || len(f.saves()) != 0 {
		t.Fatalf("err=%v saves=%v, want a discarded pass", err, f.saves())
	}
}

func TestPinUpkeepStoppingTheWatcherDoesNotDiscardAPass(t *testing.T) {
	f := newUpkeepFixture(t, nil)
	u := f.pass()
	polling := make(chan struct{})
	var calls atomic.Int32
	u.busy = func(ctx context.Context) (bool, error) {
		if calls.Add(1) == 2 {
			close(polling)
			<-ctx.Done()
			return playbackBusy(ctx, fakeAdmission{err: ctx.Err()})
		}
		return false, nil
	}
	u.held = func(ctx context.Context, _ []string) (map[string]string, error) {
		select {
		case <-polling:
			return map[string]string{upkeepHash(1): debrid.HeldReady}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := u.pass(ctx); err != nil || len(f.saves()) != 1 {
		t.Fatalf("err=%v saves=%v, want a completed pass", err, f.saves())
	}
}

// Once a day counts reads that were started, not passes that were saved: a
// pass that playback interrupted, whose save failed or whose leader changed
// holds back the next read for a day, also on a new leader.
func TestPinUpkeepCountsAttemptsNotSaves(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(f *upkeepFixture)
		after func(f *upkeepFixture)
	}{
		{"interrupted by playback", func(f *upkeepFixture) {
			f.rd.setOnPage(func(string, int) { f.busy.Store(true) })
		}, func(f *upkeepFixture) { f.busy.Store(false) }},
		{"save failed", func(f *upkeepFixture) {
			f.saveErr = errors.New("database is locked")
		}, func(f *upkeepFixture) { f.saveErr = nil }},
		{"leader changed", func(f *upkeepFixture) {
			f.rd.setOnPage(func(string, int) { f.epoch.Store(0) })
		}, func(f *upkeepFixture) { f.epoch.Store(2) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpkeepFixture(t, map[string]int{"key-a": 5001})
			tc.start(f)
			if err := f.pass().pass(context.Background()); err == nil || len(f.rd.seen()) == 0 {
				t.Fatalf("first pass: err=%v requests=%v", err, f.rd.seen())
			}
			f.rd.setOnPage(nil)
			tc.after(f)
			read := len(f.rd.seen())
			start := f.now
			for _, later := range []time.Duration{pinUpkeepRetry, 2 * time.Hour, pinUpkeepEvery - time.Minute} {
				f.now = start.Add(later)
				if err := f.pass().pass(context.Background()); err != nil || len(f.rd.seen()) != read || len(f.saves()) != 0 {
					t.Fatalf("pass %v later: err=%v requests=%v saves=%v", later, err, f.rd.seen(), f.saves())
				}
			}
			f.now = start.Add(pinUpkeepEvery)
			if err := f.pass().pass(context.Background()); err != nil || len(f.rd.seen()) == read || len(f.saves()) != 1 {
				t.Fatalf("pass a day later: err=%v requests=%v saves=%v", err, f.rd.seen(), f.saves())
			}
		})
	}
}

type fakeAdmission struct {
	on  bool
	err error
}

func (f fakeAdmission) Admitted(context.Context) (bool, error) { return f.on, f.err }

// Admissions that cannot be read are an error, not playback; once the
// lookup is no longer needed they are neither.
func TestPinUpkeepAdmissionsThatCannotBeRead(t *testing.T) {
	ctx := context.Background()
	done, cancel := context.WithCancel(ctx)
	cancel()
	for _, tc := range []struct {
		ctx  context.Context
		m    fakeAdmission
		busy bool
		err  bool
	}{
		{ctx, fakeAdmission{}, false, false},
		{ctx, fakeAdmission{on: true}, true, false},
		{ctx, fakeAdmission{on: true, err: errors.New("remote sessions unavailable")}, true, false},
		{ctx, fakeAdmission{err: errors.New("database unavailable")}, false, true},
		{done, fakeAdmission{err: context.Canceled}, false, false},
	} {
		if got, err := playbackBusy(tc.ctx, tc.m); got != tc.busy || (err != nil) != tc.err {
			t.Errorf("%+v: busy = %v, %v; want %v, error %v", tc.m, got, err, tc.busy, tc.err)
		}
	}
}

// Admissions that cannot be read during a read stop it as a failure, never
// as playback.
func TestPinUpkeepAdmissionFailureDuringARead(t *testing.T) {
	f := newUpkeepFixture(t, map[string]int{"key-a": 3})
	u := f.pass()
	unreachable := errors.New("remote sessions unavailable")
	var calls atomic.Int32
	u.busy = func(ctx context.Context) (bool, error) {
		if calls.Add(1) == 1 {
			return false, nil
		}
		return playbackBusy(ctx, fakeAdmission{err: unreachable})
	}
	u.held = func(ctx context.Context, _ []string) (map[string]string, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Minute): // a hang guard
			return nil, errors.New("the read ran on")
		}
	}
	err := u.pass(context.Background())
	if !errors.Is(err, unreachable) || errors.Is(err, errPinUpkeepStopped) || len(f.saves()) != 0 {
		t.Fatalf("err=%v saves=%v, want the admissions failure, not playback", err, f.saves())
	}
}
