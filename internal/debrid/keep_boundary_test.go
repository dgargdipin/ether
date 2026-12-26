package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The mutation boundary of an admitted Keep add.

// keepAuthorized fills a test's Keep add with authorizations that allow
// everything, where it sets none.
func keepAuthorized(req KeepAdd) KeepAdd {
	if req.Authorize == nil {
		req.Authorize = func(context.Context, KeepDispatch) error { return nil }
	}
	if req.AuthorizeSelect == nil {
		req.AuthorizeSelect = func(context.Context, KeepSelection) error { return nil }
	}
	return req
}

// keepAuth counts the boundary's calls and answers them.
type keepAuth struct {
	mu         sync.Mutex
	adds       int
	selects    []string
	dispatches []KeepDispatch
	selections []KeepSelection
	addErr     error
	selErr     error
	onAdd      func()
}

func (a *keepAuth) req(req KeepAdd) KeepAdd {
	req.Authorize = func(_ context.Context, d KeepDispatch) error {
		a.mu.Lock()
		a.adds++
		a.dispatches = append(a.dispatches, d)
		err, hook := a.addErr, a.onAdd
		a.mu.Unlock()
		if hook != nil {
			hook()
		}
		return err
	}
	req.AuthorizeSelect = func(_ context.Context, sel KeepSelection) error {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.selects = append(a.selects, sel.ItemID)
		a.selections = append(a.selections, sel)
		return a.selErr
	}
	return req
}

func (a *keepAuth) counts() (int, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.adds, slices.Clone(a.selects)
}

// keepAddingPlugin adds whether or not it is handed an item id (an HTTP
// plugin may), and reports the first item gone.
type keepAddingPlugin struct {
	Provider
	adds atomic.Int32
}

func (p *keepAddingPlugin) CheckCached(context.Context, []string) (map[string]bool, error) {
	return nil, ErrUnsupported
}
func (p *keepAddingPlugin) Find(context.Context, string) (string, error) { return "77", nil }
func (p *keepAddingPlugin) Acquire(ctx context.Context, r AcquireRequest) (*Acquired, error) {
	n := p.adds.Add(1)
	r.ClaimAnswered(ctx, r.ClaimAdd(ctx), "78", true, nil)
	if n == 1 {
		return nil, ErrGone
	}
	return &Acquired{TorrentID: "78", Added: true, File: File{ID: "1", Path: "Film.mkv", Size: 2000000000}, direct: &DirectLink{URL: "https://cdn.example/film", Size: 2000000000}}, nil
}

// Once admitted, the ticket decides the lane: a latch an explicit Play
// fires on the caller's context after admission (in Recheck, Authorize or
// AuthorizeSelect) changes nothing, also when the caller is a detached
// reader that inherited its add permission from the latched request. The
// add runs exactly as the same add whose latch is not fired: Keep's lane
// and pacing (no entry in Play's Real-Debrid add ledger), one Authorize,
// the same requests and outcome.
func TestKeepLatchAfterAdmissionChangesNothing(t *testing.T) {
	type outcome struct {
		adds, selects, authorized, playLedger, keepLedger int
		sent, failed                                      bool
		outcome                                           KeepOutcome
		lane                                              string // at Authorize
	}
	run := func(t *testing.T, kind, at string, detached, latched bool) outcome {
		src, latch := core.WithExplicitPlayLatch(t.Context())
		ctx := src
		if detached {
			ctx = inheritReadPriority(t.Context(), src)
		}
		fire := func() {
			if latched {
				latch()
			}
		}
		var auth keepAuth
		req := auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true})
		var s *Service
		var adds func() int32
		selects := func() int { return 0 }
		if kind == "realdebrid/select" {
			a := newRDSelect(t, false, false, "/Film.mkv")
			s, adds, selects = keepAll(a.f.service(nil, nil)), a.f.adds.Load, func() int { return len(a.selects()) }
		} else {
			f := newLifecycle(t, kind, "ready")
			s, adds = keepAll(f.service(nil, nil)), f.adds.Load
			req.Download = keepDownload(kind)
		}
		switch at {
		case "Recheck":
			req.Recheck = func(context.Context) error { fire(); return nil }
		case "Authorize":
			inner := req.Authorize
			req.Authorize = func(c context.Context, d KeepDispatch) error { fire(); return inner(c, d) }
		case "AuthorizeSelect":
			inner := req.AuthorizeSelect
			req.AuthorizeSelect = func(c context.Context, sel KeepSelection) error { fire(); return inner(c, sel) }
		}
		var seen string
		authorize := req.Authorize
		req.Authorize = func(c context.Context, d KeepDispatch) error {
			err := authorize(c, d)
			seen = laneOf(c).Lane.String()
			return err
		}
		e := s.active()[0]
		r, err := s.AcquireForKeep(ctx, e.config().ID, req)
		if core.ExplicitPlay(src) != latched {
			t.Fatalf("the latch at %s did not fire", at)
		}
		n, _ := auth.counts()
		o := outcome{adds: int(adds()), selects: selects(), authorized: n, sent: r.Sent, failed: err != nil, outcome: r.Outcome, lane: seen}
		if e.api != nil {
			e.api.mu.Lock()
			o.playLedger, o.keepLedger = len(e.api.rdAdds.Admissions), len(e.api.rdAdds.KeepAdmissions)
			e.api.mu.Unlock()
		}
		return o
	}
	type row struct {
		kind, at string
		detached bool
	}
	var rows []row
	for _, kind := range keepAdding {
		rows = append(rows, row{kind, "Recheck", false}, row{kind, "Authorize", false})
	}
	rows = append(rows, row{"realdebrid/select", "AuthorizeSelect", false}, row{"realdebrid", "Recheck", true})
	for _, c := range rows {
		name := c.kind + "/" + c.at
		if c.detached {
			name += "/detached"
		}
		t.Run(name, func(t *testing.T) {
			want, got := run(t, c.kind, c.at, c.detached, false), run(t, c.kind, c.at, c.detached, true)
			if c.detached {
				// A detached caller's add runs in the same lane as a
				// direct caller's.
				if plain := run(t, c.kind, c.at, false, false); want.lane != plain.lane {
					t.Fatalf("detached caller in lane %q, a direct caller in %q", want.lane, plain.lane)
				}
			}
			if got != want || !got.sent || got.adds != 1 || got.authorized != 1 || got.playLedger != 0 {
				t.Fatalf("latched after admission: %+v, not latched: %+v", got, want)
			}
		})
	}
}

// A Keep-marked plugin acquisition needs an admitted add even when the
// plugin is handed an item id: a plugin may add with one.
func TestKeepMarkedPluginNeedsAdmission(t *testing.T) {
	for _, mark := range []string{"keep-add", "kept-background"} {
		t.Run(mark, func(t *testing.T) {
			f := newLifecycle(t, "plugin", "ready")
			s := f.service(nil, nil)
			p := &keepAddingPlugin{}
			s.RegisterPluginProvider("fixture", "fixture", p)
			ctx := core.WithKeepAdd(t.Context())
			if mark == "kept-background" {
				ctx = core.WithKeptBackground(t.Context())
			}
			_, err := s.acquireOn(ctx, s.active()[0], Payload{InfoHash: testHash, Magnet: bareMagnet(testHash)}, acquireReq(false).Choose, true, false)
			if p.adds.Load() != 0 || err == nil {
				t.Fatalf("Keep-marked plugin acquire without admission: %d calls, %v", p.adds.Load(), err)
			}
		})
	}
	// With a ticket, the job's re-check and the switch run before the plugin
	// is called with an id.
	t.Run("admitted, vetoed", func(t *testing.T) {
		f := newLifecycle(t, "plugin", "ready")
		s := f.service(nil, nil)
		p := &keepAddingPlugin{}
		s.RegisterPluginProvider("fixture", "fixture", p)
		keepAll(s)
		var auth keepAuth
		cause := errors.New("no longer wanted")
		r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true,
			Recheck: func(context.Context) error { return cause }}))
		adds, _ := auth.counts()
		if p.adds.Load() != 0 || adds != 0 || r.Sent || !errors.Is(err, cause) {
			t.Fatalf("vetoed plugin add: %d plugin calls, Authorize %d, receipt %+v, %v", p.adds.Load(), adds, r, err)
		}
	})
}

// The selection boundary checks again after AuthorizeSelect returns: a
// switch turned off meanwhile sends no selection.
func TestKeepSelectRechecksAfterAuthorize(t *testing.T) {
	a := newRDSelect(t, false, false, "/Show.S01E01.mkv", "/Show.S01E02.mkv")
	s := keepAll(a.f.service(nil, nil))
	var auth keepAuth
	req := auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepEpisode(), Download: true})
	inner := req.AuthorizeSelect
	req.AuthorizeSelect = func(ctx context.Context, sel KeepSelection) error {
		s.keepAdds.set(false, "realdebrid")
		return inner(ctx, sel)
	}
	r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, req)
	if len(a.selects()) != 0 || err == nil || r.Outcome != KeepInterrupted {
		t.Fatalf("switched off during AuthorizeSelect: selects %v, receipt %+v, %v", a.selects(), r, err)
	}
}

// The selection's checks run before its callback too: a Service that
// starts closing after the add left (which the lane does not read) stops
// the selection without calling AuthorizeSelect.
func TestKeepSelectChecksBeforeAuthorize(t *testing.T) {
	a := newRDSelect(t, false, false, "/Show.S01E01.mkv", "/Show.S01E02.mkv")
	var s *Service
	intercept(t, a.f, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/torrents/info/77" {
			s.Close() // the add has left
		}
		return a.serve(w, r)
	})
	s = keepAll(a.f.service(nil, nil))
	var auth keepAuth
	r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepEpisode(), Download: true}))
	_, sel := auth.counts()
	if len(a.selects()) != 0 || len(sel) != 0 || !errors.Is(err, ErrKeepDenied) || !errors.Is(err, errKeepClosed) || r.Outcome != KeepInterrupted || a.f.adds.Load() != 1 {
		t.Fatalf("closing before AuthorizeSelect: selects %v, AuthorizeSelect %v, receipt %+v, %v", a.selects(), sel, r, err)
	}
}

// The ticket is bound to its account and hash: its context, used for
// another hash or on another account, mutates nothing; the binding
// refuses it (not the add gate).
func TestKeepTicketBoundToOperation(t *testing.T) {
	t.Run("another hash", func(t *testing.T) {
		a := newRDSelect(t, false, false, "/Film.mkv")
		s := keepAll(a.f.service(nil, nil))
		e := s.active()[0]
		ctx := keepTicketFor(t.Context(), e.config().ID, e.accountFP(), testHash, e.api, false)
		_, err := s.acquireOn(ctx, e, Payload{InfoHash: otherHash, Magnet: bareMagnet(otherHash)}, acquireReq(false).Choose, true, false)
		if tk := keepTicketOf(ctx); a.f.adds.Load() != 0 || !errors.Is(err, ErrKeepDenied) || !errors.Is(tk.denied, errKeepOtherOp) {
			t.Fatalf("the ticket on another hash: %d adds, %v (cause %v)", a.f.adds.Load(), err, tk.denied)
		}
	})
	t.Run("another account", func(t *testing.T) {
		own := newRDSelect(t, false, false, "/Film.mkv")
		other := newRDSelect(t, true, false, "/Film.mkv")
		s := keepAll(own.f.service(nil, nil))
		so := keepAll(other.f.service(nil, nil))
		e := s.active()[0]
		ctx := keepTicketFor(t.Context(), e.config().ID, e.accountFP(), testHash, e.api, false)
		_, err := so.acquireOn(ctx, so.active()[0], Payload{InfoHash: testHash, Magnet: bareMagnet(testHash)}, acquireReq(false).Choose, true, false)
		if tk := keepTicketOf(ctx); other.f.adds.Load() != 0 || len(other.selects()) != 0 || !errors.Is(err, ErrKeepDenied) || !errors.Is(tk.denied, errKeepOtherOp) {
			t.Fatalf("the ticket on another account: %d adds, selects %v, %v (cause %v)", other.f.adds.Load(), other.selects(), err, tk.denied)
		}
	})
}

// replayTransport replays a request the way the HTTP/2 transport does
// when it may (a body it can rewind): a second connection, a second send.
// With always set it replays whatever the body, as a transport retrying
// on a fresh connection may; with sameConn it rewinds the body and sends
// again without reporting a new connection.
type replayTransport struct {
	sends            atomic.Int32
	always, sameConn bool
}

func (rt *replayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	trace := httptrace.ContextClientTrace(req.Context())
	for attempt := 0; attempt < 2; attempt++ {
		if attempt == 1 && req.GetBody == nil && !rt.always {
			break
		}
		if trace != nil && trace.GotConn != nil && (attempt == 0 || !rt.sameConn) {
			trace.GotConn(httptrace.GotConnInfo{})
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		rt.sends.Add(1)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}}, nil
}

// One departure per Keep mutation at the transport too, paced or not.
func TestKeepMutationNotReplayed(t *testing.T) {
	for _, row := range []string{"torbox", "offcloud", "debridge", "unpaced"} {
		t.Run(row, func(t *testing.T) {
			kind := row
			if row == "unpaced" {
				kind = "premiumize"
			}
			f := newLifecycle(t, kind, "ready")
			s := f.service(nil, nil)
			r := apiRequest{method: http.MethodPost, path: "/torrents/createtorrent", body: strings.NewReader("x")}
			switch row {
			case "offcloud":
				r.path = "/cloud"
			case "debridge":
				r.path = "/v1/streams"
			}
			if row == "unpaced" {
				r.path = "/transfer/create"
			} else {
				r.pace = s.active()[0].api
			}
			for _, rt := range []*replayTransport{{}, {always: true}, {sameConn: true}} {
				body := r
				body.body = strings.NewReader("x")
				_, _, err := call(bindTicket(keepAdmitted(t.Context()), s, testHash), &http.Client{Transport: rt}, "http://provider.invalid", body, nil)
				// A replay the transport tries on a new connection is
				// interrupted as a transport error; without one, the one
				// send answers.
				if rt.sends.Load() != 1 || errors.Is(err, ErrTransport) != rt.always || !rt.always && err != nil {
					t.Fatalf("Keep mutation sent %d times (always %t, same connection %t): %v", rt.sends.Load(), rt.always, rt.sameConn, err)
				}
			}
		})
	}
}

// Authorize runs before the sent claim is written: while it runs, the
// shared claim does not say sent, and a claim taken meanwhile by another
// node stops the add.
func TestKeepAuthorizeBeforeSentClaim(t *testing.T) {
	for _, kind := range []string{"realdebrid", "alldebrid"} {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			a, _ := f.nodes(true)
			keepAll(a)
			var during string
			auth := keepAuth{onAdd: func() {
				_ = a.db.QueryRow(`SELECT claimed_by FROM debrid_torrents WHERE info_hash=?`, testHash).Scan(&during)
				if _, err := a.db.Exec(`UPDATE debrid_torrents SET claimed_by='reconcile/b/x' WHERE info_hash=?`, testHash); err != nil {
					t.Error(err)
				}
			}}
			r, err := a.AcquireForKeep(t.Context(), a.active()[0].config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			if adds, _ := auth.counts(); adds != 1 || !strings.HasPrefix(during, "keep/") || f.adds.Load() != 0 || r.Sent || r.Outcome != KeepUnsent {
				t.Fatalf("Authorize ran %d times, claim during it %q, %d adds after a takeover, receipt %+v, %v", adds, during, f.adds.Load(), r, err)
			}
		})
	}
}

// The boundary's refusal wins over how the acquisition classifies it
// later: an Authorize that says no while another node takes the claim
// returns the denial and its cause, whatever the takeover check makes of
// the add after it.
func TestKeepDenialSurvivesTakeover(t *testing.T) {
	for _, kind := range []string{"realdebrid", "alldebrid"} {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			a, _ := f.nodes(true)
			keepAll(a)
			cause := errors.New("the job withdrew it")
			auth := keepAuth{addErr: cause, onAdd: func() {
				if _, err := a.db.Exec(`UPDATE debrid_torrents SET claimed_by='reconcile/b/x' WHERE info_hash=?`, testHash); err != nil {
					t.Error(err)
				}
			}}
			r, err := a.AcquireForKeep(t.Context(), a.active()[0].config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			if f.adds.Load() != 0 || r.Sent || !errors.Is(err, ErrKeepDenied) || !errors.Is(err, cause) {
				t.Fatalf("refused while taken over: %d adds, receipt %+v, %v", f.adds.Load(), r, err)
			}
		})
	}
}

// A panicking callback is a refusal: nothing escapes, nothing leaks.
func TestKeepAuthorizePanicLeaksNothing(t *testing.T) {
	for _, kind := range keepAdding {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			a, _ := f.nodes(true)
			keepAll(a)
			e := a.active()[0]
			var panicked any
			var r KeepReceipt
			var err error
			func() {
				defer func() { panicked = recover() }()
				req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true})
				req.Authorize = func(context.Context, KeepDispatch) error { panic("boom") }
				r, err = a.AcquireForKeep(t.Context(), e.config().ID, req)
			}()
			e.api.mu.Lock()
			background := e.api.background
			e.api.mu.Unlock()
			st, _ := a.readKeepState(t.Context(), e)
			var sent int
			_ = a.db.QueryRow(`SELECT COUNT(*) FROM debrid_torrents WHERE claimed_by LIKE 'sent/%'`).Scan(&sent)
			if panicked != nil || !errors.Is(err, ErrKeepDenied) || r.Sent || background != 0 || len(st.Sends)+len(st.Uncached) != 0 || sent != 0 || f.adds.Load() != 0 {
				t.Fatalf("panic %v, %v, receipt %+v, background %d, allowance %d/%d, sent claims %d, adds %d", panicked, err, r, background, len(st.Sends), len(st.Uncached), sent, f.adds.Load())
			}
		})
	}
}

// A refused Authorize gives back the add's place in the account's minute
// window: four refusals leave AllDebrid's background add share free.
func TestKeepRefusalReturnsPacerShares(t *testing.T) {
	t.Run("alldebrid", func(t *testing.T) {
		f := newLifecycle(t, "alldebrid", "ready")
		s := keepAll(f.service(nil, nil))
		id := s.active()[0].config().ID
		for range 4 {
			auth := keepAuth{addErr: errors.New("not now")}
			if _, err := s.AcquireForKeep(t.Context(), id, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true})); !errors.Is(err, ErrKeepDenied) {
				t.Fatal(err)
			}
		}
		r, err := s.AcquireForKeep(t.Context(), id, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
		if err != nil || f.adds.Load() != 1 || !r.Sent {
			t.Fatalf("after four refusals: %v, %d adds, receipt %+v", err, f.adds.Load(), r)
		}
	})
}

// A cancellation during Authorize stops the add as a cancel, not as a
// refusal: whether the callback then says yes or returns the cancel it
// saw.
func TestKeepCancelledDuringAuthorize(t *testing.T) {
	for _, kind := range keepAdding {
		for _, answer := range []error{nil, context.Canceled} {
			t.Run(fmt.Sprintf("%s/%v", kind, answer), func(t *testing.T) {
				f := newLifecycle(t, kind, "ready")
				s := keepAll(f.service(nil, nil))
				ctx, cancel := context.WithCancel(t.Context())
				auth := keepAuth{onAdd: cancel, addErr: answer}
				r, err := s.AcquireForKeep(ctx, s.active()[0].config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: keepDownload(kind)}))
				if r.Sent || f.adds.Load() != 0 || !errors.Is(err, context.Canceled) || errors.Is(err, ErrKeepDenied) {
					t.Fatalf("cancelled during Authorize: receipt %+v, %d adds, %v", r, f.adds.Load(), err)
				}
			})
		}
	}
}

// A refused selection is the boundary's, not the provider's: the item the
// add created is named and the outcome is not a provider failure. So is a
// selection refused on an item found by reconciliation.
func TestKeepLocalStopIsNotFailure(t *testing.T) {
	t.Run("selection refused", func(t *testing.T) {
		a := newRDSelect(t, false, false, "/Show.S01E01.mkv", "/Show.S01E02.mkv")
		s := keepAll(a.f.service(nil, nil))
		auth := keepAuth{selErr: context.DeadlineExceeded}
		r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepEpisode(), Download: true}))
		if r.Outcome != KeepInterrupted || r.ItemID != "77" || !r.Sent || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("refused selection: receipt %+v, %v", r, err)
		}
	})
	t.Run("reconciled item", func(t *testing.T) {
		a := newRDSelect(t, false, false, "/Show.S01E01.mkv", "/Show.S01E02.mkv")
		intercept(t, a.f, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/torrents/addMagnet" {
				// The add made item 77, then the connection dropped.
				a.f.adds.Add(1)
				a.mu.Lock()
				a.listed = true
				a.mu.Unlock()
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return true
			}
			return a.serve(w, r)
		})
		s := keepAll(a.f.service(nil, nil))
		r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepEpisode(), Download: true}))
		if r.Outcome != KeepInterrupted || r.ItemID != "77" || !r.Sent || len(a.selects()) != 0 {
			t.Fatalf("reconciled item: receipt %+v, selects %v, %v", r, a.selects(), err)
		}
	})
}

// A Service that closes while a Keep add waits in its Recheck stops the
// add when the callback returns: no add request leaves.
func TestKeepClosedDuringRecheck(t *testing.T) {
	f := newLifecycle(t, "offcloud", "ready")
	s := keepAll(f.service(nil, nil))
	e := s.active()[0]
	closed, entered := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true,
			Recheck: func(context.Context) error {
				close(entered)
				<-closed
				return nil
			}}))
		done <- err
	}()
	<-entered
	s.Close()
	close(closed)
	if err := <-done; !errors.Is(err, errKeepClosed) || f.adds.Load() != 0 {
		t.Fatalf("closed during Recheck: %v, %d adds", err, f.adds.Load())
	}
}

// Two requests holding one ticket: while the first is inside Authorize,
// the second is refused at once (it does not wait for the first), and
// Authorize runs once.
func TestKeepOneAddConcurrent(t *testing.T) {
	sw := &keepSwitch{}
	sw.set(true, "")
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	tk := newKeepTicket("rd", "", testHash, nil, false)
	tk.purpose, tk.sw = KeepPurposeNew, sw
	tk.authorize = func(context.Context, KeepDispatch) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return nil
	}
	ctx := context.WithValue(core.WithKeepAdd(t.Context()), keepTicketKey{}, tk)
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- guardDispatch(ctx) }()
	<-entered
	go func() { second <- guardDispatch(ctx) }()
	var err2 error
	select {
	case err2 = <-second:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the second request waited for the first one's Authorize")
	}
	close(release)
	if err1 := <-first; err1 != nil || !errors.Is(err2, ErrKeepDenied) || !errors.Is(tk.denied, errKeepSecondAdd) || calls.Load() != 1 {
		t.Fatalf("one ticket, two requests: %v, %v (cause %v), Authorize ran %d times", err1, err2, tk.denied, calls.Load())
	}
}

// The slot is taken before the checks that precede Authorize: a second
// request arriving while the first is still in those checks is refused at
// once, and the first goes on to its add.
func TestKeepOneAddBeforeChecks(t *testing.T) {
	sw := &keepSwitch{}
	sw.set(true, "")
	entered, release := make(chan struct{}), make(chan struct{})
	var checks, calls atomic.Int32
	tk := newKeepTicket("rd", "", testHash, nil, false)
	tk.purpose, tk.sw = KeepPurposeNew, sw
	tk.waiting = func() bool {
		if checks.Add(1) == 1 {
			close(entered)
			<-release
		}
		return false
	}
	tk.authorize = func(context.Context, KeepDispatch) error { calls.Add(1); return nil }
	ctx := context.WithValue(core.WithKeepAdd(t.Context()), keepTicketKey{}, tk)
	first := make(chan error, 1)
	go func() { first <- guardDispatch(ctx) }()
	<-entered
	err2 := guardDispatch(ctx)
	close(release)
	if err1 := <-first; err1 != nil || !errors.Is(err2, ErrKeepDenied) || !errors.Is(tk.denied, errKeepSecondAdd) || calls.Load() != 1 {
		t.Fatalf("second request during the first's checks: %v, %v (cause %v), Authorize ran %d times", err1, err2, tk.denied, calls.Load())
	}
}

// A dispatch refused before Authorize gives its one-add slot back: in a
// cluster whose earlier send cannot be confirmed, without an add claim,
// and at a failed check.
func TestKeepRefusalBeforeAuthorizeFreesSlot(t *testing.T) {
	db := store.OpenTest(t)
	for _, row := range []string{"unconfirmed", "no claim", "check"} {
		t.Run(row, func(t *testing.T) {
			sw := &keepSwitch{}
			sw.set(true, "")
			var calls atomic.Int32
			tk := newKeepTicket("rd", "", testHash, nil, false)
			tk.purpose, tk.sw = KeepPurposeNew, sw
			tk.authorize = func(context.Context, KeepDispatch) error { calls.Add(1); return nil }
			ctx := context.WithValue(core.WithKeepAdd(t.Context()), keepTicketKey{}, tk)
			switch row {
			case "unconfirmed":
				ctx = context.WithValue(ctx, keepGuardKey{}, &keepGuard{db: db, provider: "rd", hash: testHash, token: "reconcile/nobody"})
			case "no claim":
				ctx = context.WithValue(ctx, keepGuardKey{}, &keepGuard{db: db, provider: "rd", hash: testHash})
			case "check":
				tk.waiting = func() bool { return true }
			}
			err := guardDispatch(ctx)
			tk.mu.Lock()
			slot := tk.slot
			tk.mu.Unlock()
			if err == nil || slot != keepSlotFree || calls.Load() != 0 {
				t.Fatalf("refused before Authorize: %v, slot %v, Authorize ran %d times", err, slot, calls.Load())
			}
		})
	}
}

// Authorize and AuthorizeSelect are given the request as the operation
// describes it.
func TestKeepCallbackContract(t *testing.T) {
	a := newRDSelect(t, false, false, "/Show.S01E01.mkv", "/Show.S01E02.mkv")
	s := keepAll(a.f.service(store.OpenTest(t), nil))
	e := s.active()[0]
	var auth keepAuth
	r, err := s.AcquireForKeep(t.Context(), e.config().ID, auth.req(KeepAdd{Purpose: KeepPurposeRestore, Release: keepEpisode(), Download: true}))
	auth.mu.Lock()
	dispatches, selections := slices.Clone(auth.dispatches), slices.Clone(auth.selections)
	auth.mu.Unlock()
	wantD := KeepDispatch{ProviderID: e.config().ID, CredentialFP: e.accountFP(), ClaimID: r.ClaimID, InfoHash: testHash, Purpose: KeepPurposeRestore}
	wantS := KeepSelection{ProviderID: e.config().ID, CredentialFP: e.accountFP(), InfoHash: testHash, ItemID: "77", FileIDs: []string{"2", "1"}}
	if err != nil || r.ClaimID == "" || len(dispatches) != 1 || dispatches[0] != wantD || len(selections) != 1 || fmt.Sprint(selections[0]) != fmt.Sprint(wantS) {
		t.Fatalf("callbacks saw %+v and %+v; receipt %+v, %v", dispatches, selections, r, err)
	}
}

// The cheap local checks run before Authorize: an add already pre-empted
// when it reaches its boundary does not spend the callback. AllDebrid
// lists the account under the hash lock and the claim before its add.
func TestKeepPreemptedBeforeAuthorize(t *testing.T) {
	for _, row := range []string{"hash taken", "claim taken"} {
		t.Run(row, func(t *testing.T) {
			f := newLifecycle(t, "alldebrid", "ready")
			var a *Service
			var done atomic.Bool
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				if f.adds.Load() == 0 && !done.Load() && preemptRow(t, row, a) {
					done.Store(true)
				}
				return false
			})
			a, _ = f.nodes(true)
			keepAll(a)
			e := a.active()[0]
			var auth keepAuth
			r, err := a.AcquireForKeep(t.Context(), e.config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			adds, _ := auth.counts()
			if !done.Load() || adds != 0 || f.adds.Load() != 0 || r.Sent || err == nil {
				t.Fatalf("pre-empted: Authorize %d, %d adds, %d requests, receipt %+v, %v", adds, f.adds.Load(), f.requests.Load(), r, err)
			}
		})
	}
}

// preemptRow takes the hash or the claim from under the Keep add once it
// holds them; it reports whether it did.
func preemptRow(t *testing.T, row string, a *Service) bool {
	e := a.active()[0]
	switch row {
	case "hash taken":
		e.api.mu.Lock()
		defer e.api.mu.Unlock()
		if e.api.acquiring[testHash] == nil {
			return false
		}
		e.api.acquiring[testHash] = &hashOwner{p: e.api, hash: testHash, done: make(chan struct{})}
		return true
	default:
		res, err := a.db.Exec(`UPDATE debrid_torrents SET claimed_by='reconcile/b/x' WHERE info_hash=? AND claimed_by LIKE 'keep/%'`, testHash)
		if err != nil {
			t.Error(err)
			return false
		}
		n, _ := res.RowsAffected()
		return n == 1
	}
}

// A Keep request paced by another account than its ticket's is refused
// before it leaves.
func TestKeepRequestOnOtherAccount(t *testing.T) {
	f := newLifecycle(t, "torbox", "ready")
	s := f.service(nil, nil)
	other := newLifecycle(t, "torbox", "ready").service(nil, nil)
	r := apiRequest{method: http.MethodPost, path: "/torrents/createtorrent", body: strings.NewReader("x"), pace: other.active()[0].api}
	rt := &replayTransport{}
	_, _, err := call(bindTicket(keepAdmitted(t.Context()), s, testHash), &http.Client{Transport: rt}, "http://provider.invalid", r, nil)
	if rt.sends.Load() != 0 || !errors.Is(err, ErrKeepDenied) {
		t.Fatalf("sent %d on another account: %v", rt.sends.Load(), err)
	}
}

// A selection refused or panicking at its boundary gives back its place
// in the account's window, as an add does: the window holds only the
// requests that left.
func TestKeepRefusedSelectionReturnsWindow(t *testing.T) {
	for _, mode := range []string{"allowed", "refused", "panic", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			a := newRDSelect(t, false, false, "/Film.mkv")
			s := keepAll(a.f.service(nil, nil))
			e := s.active()[0]
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true})
			req.AuthorizeSelect = func(context.Context, KeepSelection) error {
				switch mode {
				case "panic":
					panic("boom")
				case "cancelled":
					cancel()
					return nil
				case "allowed":
					return nil
				}
				return errors.New("not now")
			}
			r, err := s.AcquireForKeep(ctx, e.config().ID, req)
			e.api.mu.Lock()
			other := len(e.api.other)
			e.api.mu.Unlock()
			left := int(a.f.requests.Load()) - int(a.f.adds.Load())
			sent := mode == "allowed"
			if other != left || (len(a.selects()) == 1) != sent || (err == nil) != sent || sent != (r.Outcome == KeepReady) || !sent && r.Outcome != KeepInterrupted {
				t.Fatalf("window holds %d, requests that left (not adds) %d, selects %v, receipt %+v, %v", other, left, a.selects(), r, err)
			}
		})
	}
}

// A panic in Recheck is the job's refusal: the allowance it reserved is
// given back and nothing leaves. The panic is not passed on: the job's
// re-check runs inside the add's own frames, which hold its slots.
func TestKeepRecheckPanicReleases(t *testing.T) {
	for _, kind := range []string{"realdebrid", "torbox", "offcloud"} {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			s := keepAll(f.service(nil, nil))
			e := s.active()[0]
			r, err := s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: keepDownload(kind), Hinted: kind == "realdebrid",
				Recheck: func(context.Context) error { panic("boom") }}))
			st, serr := s.readKeepState(t.Context(), e)
			if serr != nil || len(st.Sends)+len(st.Uncached) != 0 || f.adds.Load() != 0 || r.Sent || !errors.Is(err, ErrKeepVetoed) {
				t.Fatalf("after a Recheck panic: allowance %d/%d %v, adds %d, receipt %+v, %v", len(st.Sends), len(st.Uncached), serr, f.adds.Load(), r, err)
			}
		})
	}
}

// A ticket not made for an account and a hash passes no boundary.
func TestKeepUnboundTicketRefused(t *testing.T) {
	sw := &keepSwitch{}
	sw.set(true, "")
	auth := keepAuthorized(KeepAdd{})
	tk := &keepTicket{purpose: KeepPurposeNew, sw: sw, authorize: auth.Authorize, authorizeSelect: auth.AuthorizeSelect}
	ctx := context.WithValue(core.WithKeepAdd(t.Context()), keepTicketKey{}, tk)
	if err := guardDispatch(ctx); !errors.Is(err, ErrKeepDenied) || !errors.Is(tk.denied, errKeepUnbound) {
		t.Fatalf("an unbound ticket at the dispatch guard: %v (cause %v)", err, tk.denied)
	}
	// A selection on the item its add created: only the binding refuses it.
	tk = &keepTicket{purpose: KeepPurposeNew, sw: sw, authorize: auth.Authorize, authorizeSelect: auth.AuthorizeSelect,
		adds: []*claimAttempt{{itemID: "77", itemKind: itemTorrent, origin: originCreated}}}
	ctx = context.WithValue(core.WithKeepAdd(t.Context()), keepTicketKey{}, tk)
	if err := guardSelect(ctx, apiRequest{method: http.MethodPost, path: "/torrents/selectFiles/77"}); !errors.Is(err, ErrKeepDenied) || !errors.Is(tk.denied, errKeepUnbound) {
		t.Fatalf("an unbound ticket at the selection guard: %v (cause %v)", err, tk.denied)
	}
}

// In a cluster an admitted add leaves only under its own add claim: a
// request with no claim (a remembered id, a plugin) is refused.
func TestKeepDispatchNeedsClusterClaim(t *testing.T) {
	db := store.OpenTest(t)
	f := newLifecycle(t, "realdebrid", "ready")
	s := f.service(nil, nil)
	ctx := bindTicket(keepAdmitted(t.Context()), s, testHash)
	ctx = context.WithValue(ctx, keepGuardKey{}, &keepGuard{db: db, provider: s.active()[0].config().ID, hash: testHash})
	if err := guardDispatch(ctx); !errors.Is(err, ErrKeepDenied) || !errors.Is(keepTicketOf(ctx).denied, errKeepNoClaim) {
		t.Fatalf("a dispatch without a cluster claim: %v", err)
	}
}

// The callbacks get a context without the ticket: an acquisition a
// callback starts with it is not the admitted add's, so the lane refuses
// its add.
func TestKeepCallbackCannotUseTicket(t *testing.T) {
	f := newLifecycle(t, "realdebrid", "ready")
	s := keepAll(f.service(nil, nil))
	e := s.active()[0]
	nested := errors.New("not run")
	_, _ = s.AcquireForKeep(t.Context(), e.config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true,
		Recheck: func(ctx context.Context) error {
			_, nested = s.acquireOn(ctx, e, Payload{InfoHash: testHash, Magnet: bareMagnet(otherHash)}, acquireReq(false).Choose, true, false)
			return errors.New("vetoed")
		}}))
	if f.adds.Load() != 0 || nested == nil {
		t.Fatalf("an acquisition started in Recheck sent %d adds (%v)", f.adds.Load(), nested)
	}
}

// Close and the last checks: a Service that closes while a Keep add waits in
// Authorize, or after its sent claim is written and before the final
// check, stops the add (no add request leaves, the claim is released). One
// that closes after the final check, as the request leaves, does not stop
// it. A Service closed before the add is reserved refuses it at once.
var errNoLongerWanted = errors.New("no longer wanted")

func TestKeepClosedAtBoundary(t *testing.T) {
	for _, row := range []string{"recheck", "recheck refuses", "authorize allows", "authorize refuses", "before send", "past the last check"} {
		t.Run(row, func(t *testing.T) {
			f := newLifecycle(t, "realdebrid", "ready")
			a, _ := f.nodes(true)
			keepAll(a)
			e := a.active()[0]
			in, out := make(chan struct{}), make(chan struct{})
			req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true})
			ctx := t.Context()
			switch row {
			case "recheck", "recheck refuses":
				// The job's re-check, at the first add gate.
				req.Recheck = func(context.Context) error {
					close(in)
					<-out
					if row == "recheck refuses" {
						return errNoLongerWanted
					}
					return nil
				}
			case "before send":
				// After the sent claim's write, before the final check.
				a.keepBeforeSend = func() { close(in); <-out }
			case "past the last check":
				// Between the final check and the request leaving.
				var once sync.Once
				ctx = core.WithBackgroundSpendObserver(ctx, func(resource, _ string, _ int64) {
					if resource == "account_add" {
						once.Do(func() { close(in); <-out })
					}
				})
			default:
				req.Authorize = func(context.Context, KeepDispatch) error {
					close(in)
					<-out
					if row == "authorize refuses" {
						return errors.New("not now")
					}
					return nil
				}
			}
			var wg sync.WaitGroup
			var r KeepReceipt
			var err error
			wg.Go(func() { r, err = a.AcquireForKeep(ctx, e.config().ID, req) })
			<-in
			a.Close()
			close(out)
			wg.Wait()
			if row == "past the last check" {
				// Past the last check the add leaves, as before.
				if f.adds.Load() != 1 || !r.Sent {
					t.Fatalf("closed past the last check: %d adds, receipt %+v, %v", f.adds.Load(), r, err)
				}
				return
			}
			// A refusing callback's own cause comes first.
			want := errKeepClosed
			switch row {
			case "authorize refuses":
				want = ErrKeepDenied
			case "recheck", "recheck refuses":
				// Stopped at the gate as the job's own withdrawal, before
				// the dispatch guard; a refusing re-check keeps its cause.
				if row == "recheck refuses" {
					want = errNoLongerWanted
				}
				if !errors.Is(err, ErrKeepVetoed) || errors.Is(err, ErrKeepDenied) {
					t.Fatalf("closed during Recheck: %v", err)
				}
			}
			released := f.released(a)
			if strings.HasPrefix(row, "recheck") {
				// The re-check runs before any add claim is taken.
				var held int
				_ = a.db.QueryRow(`SELECT COUNT(*) FROM debrid_torrents WHERE claimed_by<>''`).Scan(&held)
				released = held == 0
			}
			if f.adds.Load() != 0 || r.Sent || !errors.Is(err, want) || !released {
				t.Fatalf("closed at the boundary: %d adds, receipt %+v, %v, claim released %t", f.adds.Load(), r, err, released)
			}
		})
	}
	t.Run("before reservation", func(t *testing.T) {
		f := newLifecycle(t, "realdebrid", "ready")
		db := store.OpenTest(t)
		s := keepAll(f.service(db, nil))
		e := s.active()[0]
		s.Close()
		var auth keepAuth
		r, err := s.AcquireForKeep(t.Context(), e.config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
		adds, _ := auth.counts()
		if f.requests.Load() != 0 || adds != 0 || r.Sent || !errors.Is(err, errKeepClosed) {
			t.Fatalf("closed before the add: %d requests, Authorize %d, receipt %+v, %v", f.requests.Load(), adds, r, err)
		}
	})
}

// Selections only on the created item, at most keepSelectCap of them: a
// third on the same item and any on another id are refused, each before
// AuthorizeSelect.
func TestKeepSelectionCap(t *testing.T) {
	f := newLifecycle(t, "realdebrid", "ready")
	s := keepAll(f.service(nil, nil))
	ctx := bindTicket(keepAdmitted(t.Context()), s, testHash)
	tk := keepTicketOf(ctx)
	var auth keepAuth
	tk.authorizeSelect = auth.req(KeepAdd{}).AuthorizeSelect
	tk.adds = []*claimAttempt{{itemID: "77", itemKind: itemTorrent, origin: originCreated}}
	sel := func(id string) error {
		return guardSelect(ctx, apiRequest{method: http.MethodPost, path: "/torrents/selectFiles/" + id})
	}
	other := sel("78")
	first, second, third := sel("77"), sel("77"), sel("77")
	_, ids := auth.counts()
	if !errors.Is(other, ErrKeepDenied) || first != nil || second != nil || !errors.Is(third, ErrKeepDenied) || !slices.Equal(ids, []string{"77", "77"}) {
		t.Fatalf("selections: other %v, then %v, %v, %v; AuthorizeSelect on %v", other, first, second, third, ids)
	}
}

// A cached-only add leaves only as a cached-only request: a claim that
// would record a download is another operation.
func TestKeepCachedOnlyTicketNeedsCachedOnlyClaim(t *testing.T) {
	f := newLifecycle(t, "realdebrid", "ready")
	s := f.service(nil, nil)
	e := s.active()[0]
	for _, claimCachedOnly := range []bool{true, false} {
		ctx := keepTicketFor(t.Context(), e.config().ID, e.accountFP(), testHash, e.api, true)
		tk := keepTicketOf(ctx)
		scope := s.claimScope(e, testHash, !claimCachedOnly, claimCachedOnly)
		scope.purpose = tk.purpose
		ctx = scope.begin().bind(ctx)
		err := guardDispatch(ctx)
		if claimCachedOnly != (err == nil) || !claimCachedOnly && !errors.Is(tk.denied, errKeepOtherOp) {
			t.Fatalf("cached-only ticket, cached-only claim %t: %v (cause %v)", claimCachedOnly, err, tk.denied)
		}
	}
}

// One ticket sends at most one add. The guard runs before any claim
// write, and the caller's Authorize runs once.
func TestKeepOneAddPerTicket(t *testing.T) {
	t.Run("guard", func(t *testing.T) {
		f := newLifecycle(t, "realdebrid", "ready")
		s := keepAll(f.service(nil, nil))
		calls, lastChecks := 0, 0
		e := s.active()[0]
		tk := newKeepTicket(e.config().ID, e.accountFP(), testHash, e.api, false)
		tk.class, tk.purpose, tk.sw = "realdebrid", KeepPurposeNew, &s.keepAdds
		tk.authorize = func(context.Context, KeepDispatch) error { calls++; return nil }
		tk.beforeSend = func() { lastChecks++ }
		ctx := context.WithValue(core.WithKeepAdd(t.Context()), keepTicketKey{}, tk)
		first, second := guardDispatch(ctx), guardDispatch(ctx)
		// The second is refused at the guard's start, before the claim
		// writes and the last check.
		if first != nil || !errors.Is(second, ErrKeepDenied) || !errors.Is(tk.denied, errKeepSecondAdd) || calls != 1 || lastChecks != 1 {
			t.Fatalf("one ticket at the add guard twice: %v, %v (cause %v), Authorize ran %d times, last checks %d", first, second, tk.denied, calls, lastChecks)
		}
		// Play (no ticket) passes as before, however often.
		for range 2 {
			if err := guardDispatch(t.Context()); err != nil {
				t.Fatalf("Play met the Keep add guard: %v", err)
			}
		}
	})
	// A plugin may add even when handed an item id, and the re-add after a
	// gone item adds again: the second add is refused at the guard.
	t.Run("plugin readd", func(t *testing.T) {
		f := newLifecycle(t, "plugin", "ready")
		s := f.service(nil, nil)
		p := &keepAddingPlugin{}
		s.RegisterPluginProvider("fixture", "fixture", p)
		keepAll(s)
		var auth keepAuth
		r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
		adds, _ := auth.counts()
		if p.adds.Load() != 1 || adds != 1 || !r.Sent || !errors.Is(err, ErrKeepDenied) || !errors.Is(err, errKeepSecondAdd) {
			t.Fatalf("plugin re-add: %d adds, Authorize %d, receipt %+v, %v", p.adds.Load(), adds, r, err)
		}
	})
	// Each provider Keep can switch on, from a remembered item that is gone:
	// the re-add sends one add, after one Authorize.
	for _, kind := range keepAdding {
		t.Run("readd/"+kind, func(t *testing.T) {
			state, stale := "invisible", "77"
			if kind == "realdebrid" {
				state, stale = "ready", "88"
			}
			f := newLifecycle(t, kind, state)
			s := keepAll(f.service(nil, nil))
			e := s.active()[0]
			e.api.writeAnswer(t.Context(), answerKey{hash: testHash}, learnedAnswer{verdict: answerPending, torrentID: stale}, f.clock.now())
			var auth keepAuth
			r, err := s.AcquireForKeep(t.Context(), e.config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: keepDownload(kind)}))
			adds, _ := auth.counts()
			if f.adds.Load() != 1 || adds != 1 || !r.Sent || r.ClaimID == "" {
				t.Fatalf("re-add: %d adds, Authorize %d, receipt %+v, %v", f.adds.Load(), adds, r, err)
			}
		})
	}
}

// An add the caller authorized and that is then stopped before it leaves
// (a Play waiting, the switch turned off, the hash taken) sends nothing,
// gives the allowance back and leaves no claim of a send. A refusing
// Authorize does the same whatever its cause wraps: the cause never
// reaches the adapters or the answer cache, so it marks nothing for Play
// or for Keep.
func TestKeepAuthorizedThenStopped(t *testing.T) {
	for _, kind := range keepAdding {
		for _, c := range []struct {
			name  string
			cause error
		}{
			{"play waiting", nil}, {"switched off", nil}, {"hash taken", nil},
			{"refused transport", fmt.Errorf("x: %w", ErrTransport)}, {"refused gone", fmt.Errorf("x: %w", ErrGone)},
			{"refused not cached", fmt.Errorf("x: %w", core.ErrNotCached)}, {"refused add", fmt.Errorf("x: %w", ErrAddRefused)},
			{"refused blocked", fmt.Errorf("x: %w", ErrBlocked)}, {"refused cancelled", context.Canceled},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				f := newLifecycle(t, kind, "ready")
				db := store.OpenTest(t)
				s := keepAll(f.service(db, nil))
				e := s.active()[0]
				before := playState(t, s, f.clock.now(), testHash)
				auth := keepAuth{addErr: c.cause}
				auth.onAdd = func() {
					switch c.name {
					case "play waiting":
						e.sem.mu.Lock()
						e.sem.waiting++
						e.sem.mu.Unlock()
					case "switched off":
						s.keepAdds.set(false, keepClass(kind))
					case "hash taken":
						e.api.mu.Lock()
						e.api.acquiring[testHash] = &hashOwner{p: e.api, hash: testHash, done: make(chan struct{})}
						e.api.mu.Unlock()
					}
				}
				r, err := s.AcquireForKeep(t.Context(), e.config().ID, auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: keepDownload(kind)}))
				adds, _ := auth.counts()
				st, serr := s.readKeepState(t.Context(), e)
				flushClaims(t, s.claims)
				var sentClaims int
				if qerr := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM debrid_claims WHERE state NOT IN ('not-added','refused')`).Scan(&sentClaims); qerr != nil {
					t.Fatal(qerr)
				}
				if f.adds.Load() != 0 || adds != 1 || r.Sent || r.Outcome != KeepUnsent || err == nil || serr != nil || len(st.Sends)+len(st.Uncached)+len(st.Marks) != 0 || sentClaims != 0 || unresolvedSends(e, testHash) != 0 {
					t.Fatalf("stopped after Authorize: %v, %d adds, Authorize %d, receipt %+v, allowance %d/%d marks %d %v, claims %d, sends %d",
						err, f.adds.Load(), adds, r, len(st.Sends), len(st.Uncached), len(st.Marks), serr, sentClaims, unresolvedSends(e, testHash))
				}
				if c.cause != nil && (!errors.Is(err, ErrKeepDenied) || !errors.Is(err, c.cause)) {
					t.Errorf("the cause is not joined at the top: %v", err)
				}
				if after := playState(t, s, f.clock.now(), testHash); after != before {
					t.Errorf("Play's state changed:\n before %s\n after  %s", before, after)
				}
			})
		}
	}
}

// A Keep add cancelled at its Real-Debrid selection, inside AuthorizeSelect
// or just before it, ends as a cancel at the selection request does on the
// unchanged code: a cached-only trial is removed and leaves no answer; a
// download-allowed add stays pending. The wanted values were captured on
// the unchanged code with this fixture (a cancel at the selection request).
func TestKeepSelectCancelAsBefore(t *testing.T) {
	for _, mode := range []string{"before the callback", "in the callback"} {
		for _, c := range []struct {
			download         bool
			verdict, torrent string
			removes          int32
		}{{true, "pending", "77", 0}, {false, "", "", 1}} {
			t.Run(fmt.Sprintf("%s/download=%t", mode, c.download), func(t *testing.T) {
				keepWaitForClaims(t)
				f := newLifecycle(t, "realdebrid", "cleanup")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var selected atomic.Bool
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.URL.Path == "/torrents/selectFiles/77":
						selected.Store(true)
						w.WriteHeader(http.StatusNoContent)
					case r.URL.Path == "/torrents/info/77" && !selected.Load():
						if mode == "before the callback" {
							cancel()
						}
						fmt.Fprintf(w, `{"id":"77","hash":"%s","status":"waiting_files_selection","files":[{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":0}],"links":[]}`, f.cur())
					default:
						return false
					}
					return true
				})
				s := keepAll(f.service(store.OpenTest(t), nil))
				var auth keepAuth
				req := auth.req(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: c.download})
				if mode == "in the callback" {
					inner := req.AuthorizeSelect
					req.AuthorizeSelect = func(ctx context.Context, sel KeepSelection) error { cancel(); return inner(ctx, sel) }
				}
				r, err := s.AcquireForKeep(ctx, s.active()[0].config().ID, req)
				s.Close()
				a := s.active()[0].api.answer(t.Context(), answerKey{hash: testHash}, f.clock.now())
				_, sel := auth.counts()
				if selected.Load() || a.verdict != c.verdict || a.torrentID != c.torrent || f.removes.Load() != c.removes ||
					!errors.Is(err, context.Canceled) || errors.Is(err, ErrKeepDenied) || !r.Sent || r.Outcome != KeepInterrupted ||
					(mode == "in the callback") != (len(sel) == 1) {
					t.Fatalf("cancelled at the selection: answer %q/%q, %d removes, AuthorizeSelect %v, receipt %+v, %v; the unchanged code: %q/%q, %d removes",
						a.verdict, a.torrentID, f.removes.Load(), sel, r, err, c.verdict, c.torrent, c.removes)
				}
			})
		}
	}
}

// Every comparison the boundary makes between the admitted ticket and the
// operation in hand refuses on its own: one row per comparison, each with
// only that one thing changed, and the row with nothing changed passes.
func TestKeepTicketBinding(t *testing.T) {
	f := newLifecycle(t, "realdebrid", "ready")
	s := f.service(nil, nil)
	e := s.active()[0]
	other := &accountPacer{kind: "realdebrid"}
	type op struct {
		ticketProvider, tHash     string
		ownerPacer                *accountPacer
		ownerHash                 string
		scopeProvider, scopeFP    string
		scopeHash                 string
		ticketCached, scopeCached bool
		guardProvider, gHash      string
	}
	ok := op{ticketProvider: e.config().ID, tHash: testHash, ownerPacer: e.api, ownerHash: testHash,
		scopeProvider: e.config().ID, scopeFP: e.accountFP(), scopeHash: testHash, ticketCached: true, scopeCached: true,
		guardProvider: e.config().ID, gHash: testHash}
	for _, c := range []struct {
		name   string
		change func(*op)
		want   error
	}{
		{"admitted", func(*op) {}, nil},
		{"ticket without account", func(o *op) { o.ticketProvider = "" }, errKeepUnbound},
		{"ticket without hash", func(o *op) { o.tHash = "" }, errKeepUnbound},
		{"hash lock on another account", func(o *op) { o.ownerPacer = other }, errKeepOtherOp},
		{"hash lock on another hash", func(o *op) { o.ownerHash = otherHash }, errKeepOtherOp},
		{"claim on another provider", func(o *op) { o.scopeProvider = "other" }, errKeepOtherOp},
		{"claim on another credential", func(o *op) { o.scopeFP = "other" }, errKeepOtherOp},
		{"claim on another hash", func(o *op) { o.scopeHash = otherHash }, errKeepOtherOp},
		{"claim that may download", func(o *op) { o.scopeCached = false }, errKeepOtherOp},
		{"download ticket, cached-only claim", func(o *op) { o.ticketCached = false }, nil},
		{"cluster claim on another provider", func(o *op) { o.guardProvider = "other" }, errKeepOtherOp},
		{"cluster claim on another hash", func(o *op) { o.gHash = otherHash }, errKeepOtherOp},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := ok
			c.change(&o)
			tk := newKeepTicket(o.ticketProvider, e.accountFP(), o.tHash, e.api, o.ticketCached)
			ctx := context.WithValue(core.WithKeepAdd(t.Context()), keepTicketKey{}, tk)
			ctx = context.WithValue(ctx, hashOwnerKey{}, &hashOwner{p: o.ownerPacer, hash: o.ownerHash})
			scope := s.claimScope(e, o.scopeHash, !o.scopeCached, o.scopeCached)
			scope.providerID, scope.accountFP = o.scopeProvider, o.scopeFP
			ctx = scope.begin().bind(ctx)
			ctx = context.WithValue(ctx, keepGuardKey{}, &keepGuard{provider: o.guardProvider, hash: o.gHash})
			if err := tk.admittedHere(ctx); !errors.Is(err, c.want) || (c.want == nil) != (err == nil) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
}

// A selection refused at its boundary (by AuthorizeSelect, a panic in it,
// or the switch turned off meanwhile) ends as a failed selection request
// does on the unchanged code: the item stays on the account and is
// pending. The wanted values were captured on the unchanged code with a
// selection request that fails (a dropped connection, a 503).
func TestKeepSelectRefusalAsBefore(t *testing.T) {
	for _, download := range []bool{true, false} {
		for _, mode := range []string{"refused", "switched off", "panic"} {
			t.Run(fmt.Sprintf("%s/download=%t", mode, download), func(t *testing.T) {
				keepWaitForClaims(t)
				a := newRDSelect(t, false, false, "/Film.mkv")
				a.f.state.Store("cleanup")
				s := keepAll(a.f.service(store.OpenTest(t), nil))
				req := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: download})
				req.AuthorizeSelect = func(context.Context, KeepSelection) error {
					switch mode {
					case "switched off":
						s.keepAdds.set(false, "realdebrid")
						return nil
					case "panic":
						panic("boom")
					}
					return errors.New("not now")
				}
				r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, req)
				s.Close()
				ans := s.active()[0].api.answer(t.Context(), answerKey{hash: testHash}, a.f.clock.now())
				if len(a.selects()) != 0 || ans.verdict != answerPending || ans.torrentID != "77" || a.f.removes.Load() != 0 ||
					r.Outcome != KeepInterrupted || r.ItemID != "77" || !errors.Is(err, ErrKeepDenied) {
					t.Fatalf("refused selection: selects %v, answer %q/%q, %d removes, receipt %+v, %v; the unchanged code: pending/77, 0 removes",
						a.selects(), ans.verdict, ans.torrentID, a.f.removes.Load(), r, err)
				}
			})
		}
	}
}

// parityRefuse makes the add request of a parity row refused at its last
// check: its Authorize says no (keep_parity_test.go). The check it returns
// wants Authorize called once and the add's error to be the denial with
// that cause.
var parityRefuse = func(_ *Service, req *KeepAdd) func(error) error {
	var calls atomic.Int32
	cause := errors.New("withdrawn by the job")
	req.Authorize = func(context.Context, KeepDispatch) error { calls.Add(1); return cause }
	return func(err error) error {
		if n := calls.Load(); n != 1 || !errors.Is(err, ErrKeepDenied) || !errors.Is(err, cause) {
			return fmt.Errorf("refused add: Authorize ran %d times, %v", n, err)
		}
		return nil
	}
}

// The checks before a callback, in their order: a Keep cluster claim no
// longer this node's refuses (with the caller's own cancellation when it
// has one); another acquisition's claim (a reconciliation) is not this
// check's; the caller's cancellation comes before every other refusal;
// and Authorize runs only on the slot this request holds.
func TestKeepLocalChecksOrder(t *testing.T) {
	db := store.OpenTest(t)
	ticket := func() *keepTicket {
		sw := &keepSwitch{}
		sw.set(true, "")
		tk := newKeepTicket("rd", "", testHash, nil, false)
		tk.purpose, tk.sw = KeepPurposeNew, sw
		return tk
	}
	gone := func(token string) context.Context {
		return context.WithValue(t.Context(), keepGuardKey{}, &keepGuard{db: db, provider: "rd", hash: testHash, token: token})
	}
	cancelled := func(ctx context.Context) context.Context {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return ctx
	}
	for _, c := range []struct {
		name string
		ctx  context.Context
		edit func(*keepTicket)
		want error // nil: passes
	}{
		{"keep claim gone", gone("keep/other"), nil, core.ErrBudgetExhausted},
		{"keep claim gone, caller gone", cancelled(gone("keep/other")), nil, context.Canceled},
		{"reconciliation claim", gone("reconcile/other"), nil, nil},
		{"caller gone, adds off", cancelled(t.Context()), func(tk *keepTicket) { tk.sw.set(false, "") }, context.Canceled},
		{"caller gone, closing", cancelled(t.Context()), func(tk *keepTicket) { tk.closing = func() bool { return true } }, context.Canceled},
		{"caller gone, Play waiting", cancelled(t.Context()), func(tk *keepTicket) { tk.waiting = func() bool { return true } }, context.Canceled},
	} {
		t.Run(c.name, func(t *testing.T) {
			tk := ticket()
			if c.edit != nil {
				c.edit(tk)
			}
			err := tk.localChecks(c.ctx)
			if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("localChecks: %v, want %v", err, c.want)
			}
			if errors.Is(c.want, context.Canceled) && (errors.Is(err, ErrKeepAddsOff) || errors.Is(err, errKeepClosed) || errors.Is(err, errKeepPlayWaiting)) {
				t.Fatalf("localChecks: %v, want the caller's cancellation alone", err)
			}
		})
	}
	t.Run("authorize without the slot", func(t *testing.T) {
		tk := ticket()
		var calls atomic.Int32
		tk.authorize = func(context.Context, KeepDispatch) error { calls.Add(1); return nil }
		if err := tk.authorizeAdd(t.Context(), KeepDispatch{}); err == nil || calls.Load() != 0 {
			t.Fatalf("authorizeAdd on a free slot: %v, Authorize ran %d times", err, calls.Load())
		}
	})
}
