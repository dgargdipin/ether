package usenet

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func newFetcher(t *testing.T, providers []config.UsenetProvider, o Options) *Fetcher {
	t.Helper()
	if o.Logger == nil {
		o.Logger = quiet
	}
	// Tests assert exact lazy dial/idle counts, so the warm floor is opt-in
	// here: a test that wants it sets MinIdle explicitly.
	if o.MinIdle == 0 {
		o.MinIdle = -1
	}
	if o.DialTimeout == 0 {
		o.DialTimeout = 2 * time.Second
	}
	if o.CommandTimeout == 0 {
		o.CommandTimeout = 5 * time.Second
	}
	f := New(providers, o)
	t.Cleanup(func() { f.Close() })
	return f
}

func addSeg(t *testing.T, s *nntptest.Server, id string, data []byte) {
	t.Helper()
	if _, err := s.AddYenc(id, data, yenc.EncodeOptions{Name: "f.bin", Part: 1, Total: 1, FileSize: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
}

func statsFor(f *Fetcher, id string) ProviderStats {
	for _, st := range f.Stats() {
		if st.ID == id {
			return st
		}
	}
	return ProviderStats{}
}

func poolFor(t *testing.T, f *Fetcher, id string) *pool {
	t.Helper()
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, p := range f.pools {
		if p.cfg.ID == id {
			return p
		}
	}
	t.Fatalf("no pool %q", id)
	return nil
}

func TestFetchPostedFileTLSAuth(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p", TLS: true})
	file := randData(10, 2_500_000)
	post, err := s.Post(map[string][]byte{"Movie.2024.mkv": file}, 768_000, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("primary", 4)}, Options{TLSConfig: s.ClientTLSConfig()})
	var got []byte
	segs := post.Files[0].Segments
	for _, sg := range segs {
		data, part, err := f.BodyPart(context.Background(), sg.MessageID, []string{"alt.binaries.test"}, core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		want := core.ArticlePart{Name: "Movie.2024.mkv", FileSize: int64(len(file)), Part: sg.Number, Total: len(segs), Begin: sg.Begin, End: sg.End}
		if part != want {
			t.Fatalf("part %+v, want %+v", part, want)
		}
		got = append(got, data...)
	}
	if !bytes.Equal(got, file) {
		t.Fatal("file mismatch")
	}
	st := statsFor(f, "primary")
	if st.Articles != int64(len(segs)) || st.Bytes < int64(len(file)) || st.State != StateOK || st.Dials != 1 {
		t.Fatalf("stats %+v", st)
	}
	if st.LiveConnections != 1 || st.IdleConnections != 1 {
		t.Fatalf("stats %+v", st)
	}
	// Body is BodyPart without the header.
	data, err := f.Body(context.Background(), "<"+segs[0].MessageID+">", nil, core.PriorityReadahead)
	if err != nil || !bytes.Equal(data, file[:768_000]) {
		t.Fatalf("Body: %v", err)
	}
}

func TestSinglePartArticlePart(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	_, _ = s.AddYenc("single@x", []byte("hello"), yenc.EncodeOptions{Name: "h.txt"})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{})
	_, part, err := f.BodyPart(context.Background(), "single@x", nil, core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	if part != (core.ArticlePart{Name: "h.txt", FileSize: 5, Part: 1, Total: 1, Begin: 1, End: 5}) {
		t.Fatalf("part %+v", part)
	}
}

func TestPriorityAndBackfill(t *testing.T) {
	primary := nntptest.Start(t, nntptest.Options{})
	secondary := nntptest.Start(t, nntptest.Options{})
	block := nntptest.Start(t, nntptest.Options{})
	a, b, c := randData(1, 1000), randData(2, 1000), randData(3, 1000)
	addSeg(t, primary, "a@x", a)
	addSeg(t, secondary, "a@x", a)
	addSeg(t, block, "a@x", a)
	addSeg(t, secondary, "b@x", b)
	addSeg(t, block, "b@x", b)
	addSeg(t, block, "c@x", c)

	pp := primary.Provider("primary", 2)
	sp := secondary.Provider("secondary", 2)
	sp.Priority = 1
	bp := block.Provider("block", 2)
	bp.Backfill = true
	bp.Priority = -5 // backfill is always last, whatever its priority
	f := newFetcher(t, []config.UsenetProvider{bp, sp, pp}, Options{})

	ctx := context.Background()
	if got, err := f.Body(ctx, "a@x", nil, core.PriorityLive); err != nil || !bytes.Equal(got, a) {
		t.Fatalf("a: %v", err)
	}
	if secondary.BodyRequests("a@x") != 0 || block.BodyRequests("a@x") != 0 {
		t.Fatal("primary has a; others must not be asked")
	}
	if got, err := f.Body(ctx, "b@x", nil, core.PriorityLive); err != nil || !bytes.Equal(got, b) {
		t.Fatalf("b: %v", err)
	}
	if primary.BodyRequests("b@x") != 1 || block.BodyRequests("b@x") != 0 {
		t.Fatal("b should come from secondary without touching backfill")
	}
	if got, err := f.Body(ctx, "c@x", nil, core.PriorityLive); err != nil || !bytes.Equal(got, c) {
		t.Fatalf("c: %v", err)
	}
	if primary.BodyRequests("c@x") != 1 || secondary.BodyRequests("c@x") != 1 || block.BodyRequests("c@x") != 1 {
		t.Fatal("c should be tried on every provider in order")
	}
	// Remembered misses: fetching c again skips primary and secondary.
	if _, err := f.Body(ctx, "c@x", nil, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	if primary.BodyRequests("c@x") != 1 || secondary.BodyRequests("c@x") != 1 || block.BodyRequests("c@x") != 2 {
		t.Fatal("miss cache not used")
	}
	if st := statsFor(f, "primary"); st.Misses != 2 {
		t.Fatalf("primary misses %d", st.Misses)
	}
}

func TestMissingEverywhere(t *testing.T) {
	s1 := nntptest.Start(t, nntptest.Options{})
	s2 := nntptest.Start(t, nntptest.Options{})
	p2 := s2.Provider("b", 1)
	p2.Backfill = true
	f := newFetcher(t, []config.UsenetProvider{s1.Provider("a", 1), p2}, Options{})
	_, err := f.Body(context.Background(), "gone@x", nil, core.PriorityLive)
	if !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v", err)
	}
	_, err = f.Body(context.Background(), "gone@x", nil, core.PriorityLive)
	if !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v", err)
	}
	if s1.BodyRequests("gone@x") != 1 || s2.BodyRequests("gone@x") != 1 {
		t.Fatal("retry re-hammered providers")
	}
	ok, err := f.Stat(context.Background(), "gone@x")
	if err != nil || ok {
		t.Fatalf("stat %v %v", ok, err)
	}
	if s1.Stats().Commands["STAT"] != 0 {
		t.Fatal("stat should use the miss cache")
	}
}

func TestMissCacheExpires(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("a", 1)}, Options{MissTTL: 30 * time.Millisecond})
	data := randData(5, 100)
	if _, err := f.Body(context.Background(), "late@x", nil, core.PriorityLive); !errors.Is(err, core.ErrArticleMissing) {
		t.Fatal(err)
	}
	addSeg(t, s, "late@x", data)
	time.Sleep(50 * time.Millisecond)
	if got, err := f.Body(context.Background(), "late@x", nil, core.PriorityLive); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("after expiry: %v", err)
	}
}

func TestDownProviderIsNotMissing(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	down := config.UsenetProvider{ID: "down", Host: "127.0.0.1", Port: port, Connections: 1, Enabled: true}
	s := nntptest.Start(t, nntptest.Options{})
	bp := s.Provider("block", 1)
	bp.Backfill = true
	f := newFetcher(t, []config.UsenetProvider{down, bp}, Options{BackoffMin: time.Hour, FailThreshold: 1})
	_, err := f.Body(context.Background(), "x@y", nil, core.PriorityLive)
	if err == nil || errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("an unreachable provider might have it: err = %v", err)
	}
	if st := statsFor(f, "down"); st.State != StateBackoff || st.LastError == "" || st.Errors == 0 {
		t.Fatalf("stats %+v", st)
	}
	// While backing off it is skipped without dialling but still counts.
	_, err = f.Body(context.Background(), "x@y", nil, core.PriorityLive)
	if !errors.Is(err, ErrProviderBackoff) || errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v", err)
	}
	// Articles the backfill has are still served.
	addSeg(t, s, "have@y", []byte("ok"))
	if got, err := f.Body(context.Background(), "have@y", nil, core.PriorityLive); err != nil || string(got) != "ok" {
		t.Fatalf("backfill: %v", err)
	}
}

func TestAuthFailureDisablesUntilConfigChanges(t *testing.T) {
	bad := nntptest.Start(t, nntptest.Options{Username: "u", Password: "right"})
	good := nntptest.Start(t, nntptest.Options{})
	addSeg(t, bad, "a@x", []byte("from-bad"))
	addSeg(t, good, "b@x", []byte("from-good"))
	bp := bad.Provider("bad", 2)
	bp.Password = "wrong"
	gp := good.Provider("good", 2)
	gp.Priority = 1
	f := newFetcher(t, []config.UsenetProvider{bp, gp}, Options{})

	if got, err := f.Body(context.Background(), "b@x", nil, core.PriorityLive); err != nil || string(got) != "from-good" {
		t.Fatalf("b: %v", err)
	}
	if st := statsFor(f, "bad"); st.State != StateAuthFail {
		t.Fatalf("state %q", st.State)
	}
	fails := bad.Stats().AuthFailures
	// Locked-out providers cannot answer, so a 430 from the rest is final,
	// and the bad provider is not dialled again.
	if _, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v", err)
	}
	if bad.Stats().AuthFailures != fails {
		t.Fatal("disabled provider was dialled again")
	}
	// Same config again keeps the lockout.
	f.Update([]config.UsenetProvider{bp, gp})
	if st := statsFor(f, "bad"); st.State != StateAuthFail {
		t.Fatalf("state after identical update %q", st.State)
	}
	// Fixing the password re-enables it.
	bp.Password = "right"
	f.Update([]config.UsenetProvider{bp, gp})
	if st := statsFor(f, "bad"); st.State != StateOK {
		t.Fatalf("state after fix %q", st.State)
	}
	if got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); err != nil || string(got) != "from-bad" {
		t.Fatalf("a after fix: %v", err)
	}
}

func TestOnlyProviderAuthFails(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	p := s.Provider("only", 1)
	p.Password = "nope"
	f := newFetcher(t, []config.UsenetProvider{p}, Options{})
	_, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive)
	if !errors.Is(err, ErrNoProviders) || errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v", err)
	}
}

func TestNoProviders(t *testing.T) {
	f := newFetcher(t, []config.UsenetProvider{{Host: "x", Enabled: false}}, Options{})
	if _, err := f.Body(context.Background(), "a@b", nil, core.PriorityLive); !errors.Is(err, ErrNoProviders) {
		t.Fatalf("err = %v", err)
	}
	if _, err := f.Body(context.Background(), "a b", nil, core.PriorityLive); !errors.Is(err, ErrInvalidMessageID) {
		t.Fatalf("err = %v", err)
	}
	if len(f.Stats()) != 0 || f.MaxConnections() != 0 {
		t.Fatal("disabled provider listed")
	}
}

func TestConnectionLimit(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{Latency: 5 * time.Millisecond})
	for i := 0; i < 40; i++ {
		addSeg(t, s, fmt.Sprintf("s%d@x", i), randData(int64(i), 20_000))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 3)}, Options{})
	var wg sync.WaitGroup
	var failures atomic.Int32
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			prio := core.Priority(i % 3)
			if _, err := f.Body(context.Background(), fmt.Sprintf("s%d@x", i), nil, prio); err != nil {
				failures.Add(1)
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if failures.Load() != 0 {
		t.FailNow()
	}
	st := s.Stats()
	if st.MaxActive > 3 || st.Rejected != 0 {
		t.Fatalf("server saw %d concurrent connections (limit 3), %d rejected", st.MaxActive, st.Rejected)
	}
	if ps := statsFor(f, "p"); ps.LiveConnections > 3 || ps.ActiveConnections != 0 || ps.Articles != 40 {
		t.Fatalf("stats %+v", ps)
	}
}

// Cancellation releases the connection slot and discards the interrupted
// socket. Fake time and explicit events order the steps: the live BODY is on
// the wire before the prefetch queues behind it, and the prefetch is waiting
// for the slot (not on a socket of its own) when its caller cancels. The
// checks run once every goroutine has settled, so the scheduler's
// asynchronous cancellation join has finished rather than raced a deadline.
func TestCancellationReleasesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reply := pipelineReply(t, "a")
		var open atomic.Int32 // upstream sockets still open
		var slow atomic.Bool
		bodySent := make(chan string, 4) // BODY lines the server got while slow
		dial := func(_ context.Context, _, _ string) (net.Conn, error) {
			client, server := net.Pipe()
			open.Add(1)
			go func() {
				defer open.Add(-1)
				defer server.Close()
				_, _ = io.WriteString(server, "200 test\r\n")
				r := bufio.NewReader(server)
				for {
					line, err := r.ReadString('\n')
					if err != nil || !strings.HasPrefix(line, "BODY ") {
						return
					}
					if slow.Load() {
						// Never answer: only the client closing the socket
						// ends this read.
						bodySent <- line
						continue
					}
					if _, err := io.WriteString(server, reply); err != nil {
						return
					}
				}
			}()
			return stallTestConn{client}, nil
		}
		f := newFetcher(t, []config.UsenetProvider{stallTestProvider("p", false)}, Options{DialContext: dial})
		// Warm a connection, then make the server stop answering.
		if _, err := f.Body(t.Context(), "a@x", nil, core.PriorityLive); err != nil {
			t.Fatal(err)
		}
		slow.Store(true)

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		inflight := make(chan error, 1)
		go func() {
			_, err := f.Body(ctx, "a@x", nil, core.PriorityLive)
			inflight <- err
		}()
		<-bodySent // the live BODY holds the only slot

		// A queued request behind it, cancelled while waiting.
		ctx2, cancel2 := context.WithCancel(t.Context())
		queued := make(chan error, 1)
		go func() {
			_, err := f.Body(ctx2, "a@x", nil, core.PriorityPrefetch)
			queued <- err
		}()
		synctest.Wait()
		if st := statsFor(f, "p"); st.ActiveConnections != 1 || st.WaitingPrefetch != 1 || st.LiveConnections != 1 {
			t.Fatalf("prefetch did not queue behind the live BODY: %+v", st)
		}
		cancel2()
		if err := <-queued; !errors.Is(err, context.Canceled) {
			t.Fatalf("queued err = %v", err)
		}
		if err := <-inflight; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("inflight err = %v", err)
		}
		// Caller cancellation returns immediately; the scheduler joins the
		// socket cancellation asynchronously so independent pipelined callers
		// can survive. Wait for that join, without letting time pass.
		synctest.Wait()
		st := statsFor(f, "p")
		if st.ActiveConnections != 0 || st.WaitingPrefetch != 0 || st.LiveConnections != 0 || open.Load() != 0 {
			t.Fatalf("slots not released / broken conn kept (%d upstream sockets open): %+v", open.Load(), st)
		}
		if st.Errors != 0 {
			t.Fatalf("cancellation counted as provider error: %+v", st)
		}
		if n := len(bodySent); n != 0 {
			t.Fatalf("%d more BODY commands reached the server after the live one", n)
		}
		slow.Store(false)
		if _, err := f.Body(t.Context(), "a@x", nil, core.PriorityLive); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPrefetchYieldsToLive(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{Latency: 60 * time.Millisecond})
	for i := 0; i < 6; i++ {
		addSeg(t, s, fmt.Sprintf("p%d@x", i), []byte("x"))
	}
	addSeg(t, s, "live@x", []byte("live"))
	// Two connections; prefetch may hold at most one of them.
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{PrefetchFraction: 0.5})

	var mu sync.Mutex
	var order []string
	record := func(name string) {
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := f.Body(context.Background(), fmt.Sprintf("p%d@x", i), nil, core.PriorityPrefetch); err != nil {
				t.Error(err)
			}
			record("prefetch")
		}(i)
	}
	deadline := time.Now().Add(2 * time.Second)
	for statsFor(f, "p").WaitingPrefetch < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("prefetch not queued: %+v", statsFor(f, "p"))
		}
		time.Sleep(time.Millisecond)
	}
	if st := statsFor(f, "p"); st.PrefetchActive != 1 {
		t.Fatalf("prefetch active %d, want 1", st.PrefetchActive)
	}
	// A live request gets the free connection immediately rather than
	// queueing behind five prefetches.
	if _, err := f.Body(context.Background(), "live@x", nil, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	record("live")
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	pos := -1
	for i, n := range order {
		if n == "live" {
			pos = i
		}
	}
	if pos > 2 {
		t.Fatalf("live finished at position %d: %v", pos, order)
	}
	if s.Stats().MaxActive > 2 {
		t.Fatal("connection limit exceeded")
	}
}

func TestCorruptArticleFallsThrough(t *testing.T) {
	s1 := nntptest.Start(t, nntptest.Options{})
	s2 := nntptest.Start(t, nntptest.Options{})
	data := randData(8, 30_000)
	addSeg(t, s1, "c@x", data)
	addSeg(t, s2, "c@x", data)
	if err := s1.Corrupt("c@x"); err != nil {
		t.Fatal(err)
	}
	p2 := s2.Provider("two", 1)
	p2.Priority = 1
	f := newFetcher(t, []config.UsenetProvider{s1.Provider("one", 1), p2}, Options{})
	got, err := f.Body(context.Background(), "c@x", nil, core.PriorityLive)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("err = %v", err)
	}
	if s1.BodyRequests("c@x") != 1 {
		t.Fatal("corrupt article should not be retried on the same provider")
	}
	if st := statsFor(f, "one"); st.Errors != 1 || st.LiveConnections != 1 {
		t.Fatalf("stats %+v (connection should survive a corrupt article)", st)
	}

	// Corrupt everywhere: ErrCorrupt, not missing.
	_ = s2.Corrupt("c@x")
	_, err = f.Body(context.Background(), "c@x", nil, core.PriorityLive)
	if !errors.Is(err, ErrCorrupt) || errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v", err)
	}
}

func TestReconnectAfterServerDrop(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("alpha"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		Retries: -1, KeepAlive: -1, IdleTimeout: time.Hour,
	})
	// Explicitly warm several sockets: duplicate BODY requests now coalesce.
	if err := f.Warm(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	before := statsFor(f, "p")
	if before.IdleConnections != 4 || before.LiveConnections != 4 || before.Dials != 4 {
		t.Fatalf("warm: %+v", before)
	}
	p := f.pools[0]
	p.mu.Lock()
	idle := append([]*Conn(nil), p.idle...)
	p.mu.Unlock()
	s.DropConnections()
	// Wait for each peer close on the transport without retiring the socket
	// in the pool. This guarantees the stale siblings can be identified.
	deadline := time.Now().Add(5 * time.Second)
	for _, c := range idle {
		wire := c.wireConn.Conn
		if err := wire.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		var b [1]byte
		if n, err := wire.Read(b[:]); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("waiting for peer close: read %d bytes, err = %v", n, err)
		}
		if err := wire.SetReadDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive)
	if err != nil || string(got) != "alpha" {
		t.Fatalf("after drop: %q, %v", got, err)
	}
	st := statsFor(f, "p")
	if st.LiveConnections != 1 || st.IdleConnections != 1 || st.State != StateOK || st.Dials != before.Dials+1 {
		t.Fatalf("stale idle connections not discarded: %+v", st)
	}
}

func TestTransientErrorsRetried(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("alpha"))
	var n atomic.Int32
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd != "BODY" {
			return nntptest.Fault{}
		}
		switch n.Add(1) {
		case 1:
			return nntptest.Fault{Drop: true}
		case 2:
			return nntptest.Fault{Truncate: true}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{Retries: 2, FailThreshold: 3})
	got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive)
	if err != nil || string(got) != "alpha" {
		t.Fatalf("err = %v", err)
	}
	if n.Load() != 3 {
		t.Fatalf("attempts %d", n.Load())
	}

	// Persistent protocol errors exhaust retries and move on, then report
	// a transient (not missing) error.
	n.Store(0)
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" {
			n.Add(1)
			return nntptest.Fault{Code: 503, Text: "program fault"}
		}
		return nntptest.Fault{}
	})
	_, err = f.Body(context.Background(), "a@x", nil, core.PriorityLive)
	if got := n.Load(); got != 3 {
		t.Fatalf("failed attempts = %d, want 3", got)
	}
	var pe *ProtocolError
	if !errors.As(err, &pe) || pe.Code != 503 || errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v", err)
	}
}

func TestStat(t *testing.T) {
	s1 := nntptest.Start(t, nntptest.Options{})
	s2 := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s2, "b@x", []byte("b"))
	p2 := s2.Provider("two", 1)
	p2.Backfill = true
	f := newFetcher(t, []config.UsenetProvider{s1.Provider("one", 1), p2}, Options{})
	ok, err := f.Stat(context.Background(), "b@x")
	if err != nil || !ok {
		t.Fatalf("stat b: %v %v", ok, err)
	}
	ok, err = f.Stat(context.Background(), "nope@x")
	if err != nil || ok {
		t.Fatalf("stat nope: %v %v", ok, err)
	}
	s1.Close()
	s2.Close()
	_, err = f.Stat(context.Background(), "other@x")
	if err == nil {
		t.Fatal("stat against dead servers should fail")
	}
}

func TestStatManyPipelinesAndFallsBackToBlockProvider(t *testing.T) {
	s1 := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	s2 := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s1, "primary@x", []byte("p"))
	addSeg(t, s1, "taken@x", []byte("primary takedown"))
	addSeg(t, s2, "block@x", []byte("b"))
	addSeg(t, s2, "taken@x", []byte("secondary copy"))
	s1.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && arg == "taken@x" {
			return nntptest.Fault{Code: 451, Text: "0 <taken@x>"}
		}
		return nntptest.Fault{}
	})
	p2 := s2.Provider("block", 2)
	p2.Backfill = true
	f := newFetcher(t, []config.UsenetProvider{s1.Provider("primary", 4), p2}, Options{})
	if err := f.Warm(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if got := s1.Stats().Accepted; got < 2 {
		t.Fatalf("warm opened %d connections, want at least 2", got)
	}
	got, err := f.StatMany(context.Background(), []string{"primary@x", "block@x", "gone@x", "taken@x"})
	if err != nil {
		t.Fatal(err)
	}
	if !got["primary@x"] || !got["block@x"] || got["gone@x"] || !got["taken@x"] {
		t.Fatalf("results %v", got)
	}
	stats := f.Stats()
	if stats[0].STATBatches == 0 {
		t.Fatalf("primary did not pipeline STATs: %+v", stats[0])
	}
}

func TestPooledStatManyThenBodyAndTimeoutRecovery(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{Username: "user", Password: "pass"})
	addSeg(t, s, "present@x", []byte("stream body"))
	p := s.Provider("primary", 1)
	f := New([]config.UsenetProvider{p}, Options{CommandTimeout: 40 * time.Millisecond, Retries: 0})
	t.Cleanup(func() { _ = f.Close() })
	if err := f.Warm(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	got, err := f.StatMany(context.Background(), []string{"present@x", "missing@x"})
	if err != nil || !got["present@x"] || got["missing@x"] {
		t.Fatalf("STAT result=%v err=%v", got, err)
	}
	body, _, err := f.BodyPart(context.Background(), "present@x", nil, core.PriorityLive)
	if err != nil || string(body) != "stream body" {
		t.Fatalf("BODY=%q err=%v", body, err)
	}
	if dials := f.Stats()[0].Dials; dials != 1 {
		t.Fatalf("STAT->BODY should reuse one pooled connection, dials=%d", dials)
	}

	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "STAT" {
			return nntptest.Fault{Delay: 150 * time.Millisecond}
		}
		return nntptest.Fault{}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	_, err = f.StatMany(ctx, []string{"present@x", "missing@x", "present@x"})
	cancel()
	if err == nil {
		t.Fatal("expected STAT pipeline timeout")
	}
	s.SetFault(nil)
	time.Sleep(180 * time.Millisecond) // let the fake server drain the abandoned pipeline
	body, _, err = f.BodyPart(context.Background(), "present@x", nil, core.PriorityLive)
	if err != nil || string(body) != "stream body" {
		t.Fatalf("BODY after pipeline timeout=%q err=%v", body, err)
	}
	if dials := f.Stats()[0].Dials; dials != 3 {
		t.Fatalf("both failed STAT sockets should be retired before BODY; dials=%d want 3", dials)
	}
}

func TestStatManyFallsBackToSequentialOnMidPipelineDrop(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{Username: "user", Password: "pass"})
	addSeg(t, s, "a@x", []byte("a"))
	addSeg(t, s, "b@x", []byte("b"))
	addSeg(t, s, "c@x", []byte("c"))
	addSeg(t, s, "d@x", []byte("d"))
	// Simulate a server that drops mid-pipeline on the second article the first
	// time it sees a pipelined batch, then answers sequential STATs cleanly.
	var droppedOnce atomic.Bool
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && arg == "b@x" && droppedOnce.CompareAndSwap(false, true) {
			return nntptest.Fault{Drop: true}
		}
		return nntptest.Fault{}
	})
	p := s.Provider("primary", 1)
	f := New([]config.UsenetProvider{p}, Options{CommandTimeout: 2 * time.Second, FailThreshold: 1, Retries: 0})
	t.Cleanup(func() { _ = f.Close() })

	got, err := f.StatMany(context.Background(), []string{"a@x", "b@x", "c@x", "d@x"})
	if err != nil {
		t.Fatalf("StatMany after mid-pipeline drop: %v", err)
	}
	for _, id := range []string{"a@x", "b@x", "c@x", "d@x"} {
		if !got[id] {
			t.Fatalf("expected %s present, got %v", id, got)
		}
	}
	if st := f.Stats()[0]; st.State != StateOK {
		t.Fatalf("mid-pipeline fallback should not trip breaker; state=%s lastErr=%q", st.State, st.LastError)
	}
}

func TestPrefetchStatManyCapsFanoutAndToleratesStalls(t *testing.T) {
	// 1. Verify prefetch StatMany fans out to the per-call cap and pipelines 16-deep.
	s := nntptest.Start(t, nntptest.Options{MaxConns: 12})
	const totalIDs = 512
	ids := make([]string, totalIDs)
	for i := range totalIDs {
		id := fmt.Sprintf("art-%04d@x", i)
		ids[i] = id
		addSeg(t, s, id, []byte("ok"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("primary", 10)}, Options{CommandTimeout: 2 * time.Second, PrefetchFraction: 0.8})
	// Hold the first STAT from each worker's batch until all
	// workers have acquired a connection. Fast replies can otherwise let
	// the workers reuse idle sockets and hide the actual fan-out. Workers
	// pull 16-id batches from one shared queue in order.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const workers = prefetchStatFanout
	first := make(map[string]bool, workers)
	for k := range workers {
		first[ids[k*prefetchStatPipelineLimit]] = true
	}
	var seen sync.Map
	var arrived atomic.Int32
	ready := make(chan struct{})
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && first[arg] {
			if _, duplicate := seen.LoadOrStore(arg, true); !duplicate && arrived.Add(1) == workers {
				close(ready)
			}
			select {
			case <-ready:
			case <-ctx.Done():
			}
		}
		return nntptest.Fault{}
	})
	bgCtx := core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
	got, err := f.StatMany(bgCtx, ids)
	if err != nil {
		t.Fatalf("StatMany(512): %v", err)
	}
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("missing %s in StatMany(512)", id)
		}
	}
	if active := s.Stats().MaxActive; active != workers {
		t.Fatalf("peak concurrent STAT connections = %d, want %d", active, workers)
	}

	// 2. Verify graceful step-down: one stall is tolerated, two within the
	// window step 64 -> 16.
	// A socket reset can discard unread TCP data. The buffered pipe
	// preserves replies that were already sent before the simulated drop.
	s2 := nntptest.Start(t, nntptest.Options{Pipe: true})
	const stepIDsCount = 4
	stepIDs := make([]string, stepIDsCount)
	for i := range stepIDsCount {
		id := fmt.Sprintf("step-%03d@x", i)
		stepIDs[i] = id
		addSeg(t, s2, id, []byte("ok"))
	}
	// Drop after valid replies in two separate STAT batches on distinct
	// sockets. Use short calls so the rest of a large scan cannot recover
	// the learned ceiling before it is checked here.
	var drop atomic.Bool
	s2.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && arg == stepIDs[1] && drop.CompareAndSwap(true, false) {
			return nntptest.Fault{Drop: true}
		}
		return nntptest.Fault{}
	})
	f2 := newFetcher(t, []config.UsenetProvider{s2.Provider("primary", 1)}, Options{
		DialContext:    s2.Dial,
		CommandTimeout: 2 * time.Second,
		FailThreshold:  1,
		Retries:        0,
	})
	pool := f2.pools[0]
	for _, want := range []int{defaultStatPipelineLimit, prefetchStatPipelineLimit} {
		drop.Store(true)
		got, err := pool.statMany(bgCtx, stepIDs)
		if err != nil {
			t.Fatalf("StatMany step-down: %v", err)
		}
		for _, id := range stepIDs {
			if !got[id] {
				t.Fatalf("missing %s after step-down", id)
			}
		}
		if limit := pool.statLimiter.limit(); limit != want {
			t.Fatalf("statPipeLimit = %d, want %d", limit, want)
		}
	}
	if st := f2.Stats()[0]; st.State != StateOK {
		t.Fatalf("step-down should not trip breaker; state=%s lastErr=%q", st.State, st.LastError)
	}
}

func TestConcurrentWarmDoesNotMultiplyPerProviderLimit(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{MaxConns: 8})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("primary", 8)}, Options{})
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f.Warm(context.Background(), 4); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	stats := s.Stats()
	if stats.MaxActive > 4 {
		t.Fatalf("concurrent Warm opened %d connections, limit is 4", stats.MaxActive)
	}
	if stats.Active != 4 {
		t.Fatalf("expected four warm idle connections, active=%d", stats.Active)
	}
}

func TestHotReload(t *testing.T) {
	s1 := nntptest.Start(t, nntptest.Options{})
	s2 := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s1, "a@x", []byte("one"))
	addSeg(t, s2, "a@x", []byte("two"))
	p1 := s1.Provider("p1", 2)
	f := newFetcher(t, []config.UsenetProvider{p1}, Options{})
	if got, _ := f.Body(context.Background(), "a@x", nil, core.PriorityLive); string(got) != "one" {
		t.Fatalf("got %q", got)
	}
	before := f.pools[0]

	// Identical config keeps the pool and its connections.
	f.Update([]config.UsenetProvider{p1})
	if f.pools[0] != before || statsFor(f, "p1").Articles != 1 {
		t.Fatal("unchanged provider should keep its pool")
	}

	// Slow in-flight request on p1 while it is removed: it completes.
	s1.SetLatency(150 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive)
		if err == nil && string(got) != "one" {
			err = fmt.Errorf("got %q", got)
		}
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	f.Update([]config.UsenetProvider{s2.Provider("p2", 2)})
	if got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); err != nil || string(got) != "two" {
		t.Fatalf("new provider: %q %v", got, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("in-flight request on removed provider: %v", err)
	}
	st := f.Stats()
	if len(st) != 1 || st[0].ID != "p2" {
		t.Fatalf("stats %+v", st)
	}
	deadline := time.Now().Add(2 * time.Second)
	for s1.Stats().Active != 0 {
		if time.Now().After(deadline) {
			t.Fatal("removed provider's connections not closed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if before.stats().State != StateClosed {
		t.Fatal("old pool not closed")
	}
}

func TestBackoffRecovers(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("a"))
	var fail atomic.Bool
	fail.Store(true)
	dialer := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if fail.Load() {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{
		DialContext: dialer, BackoffMin: 50 * time.Millisecond, BackoffMax: 100 * time.Millisecond, FailThreshold: 2, Retries: 3,
	})
	if _, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); err == nil {
		t.Fatal("expected failure")
	}
	if st := statsFor(f, "p"); st.State != StateBackoff {
		t.Fatalf("state %q", st.State)
	}
	fail.Store(false)
	time.Sleep(120 * time.Millisecond)
	if got, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); err != nil || string(got) != "a" {
		t.Fatalf("after backoff: %v", err)
	}
	if st := statsFor(f, "p"); st.State != StateOK {
		t.Fatalf("state %q", st.State)
	}
}

func TestSameTierSharesLoad(t *testing.T) {
	s1 := nntptest.Start(t, nntptest.Options{Latency: 20 * time.Millisecond})
	s2 := nntptest.Start(t, nntptest.Options{Latency: 20 * time.Millisecond})
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("s%d@x", i)
		addSeg(t, s1, id, []byte("x"))
		addSeg(t, s2, id, []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s1.Provider("a", 2), s2.Provider("b", 2)}, Options{})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := f.Body(context.Background(), fmt.Sprintf("s%d@x", i), nil, core.PriorityLive); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	a, b := s1.Stats().ArticlesSent, s2.Stats().ArticlesSent
	if a+b != 20 || a == 0 || b == 0 {
		t.Fatalf("load split %d/%d", a, b)
	}
	if f.MaxConnections() != 4 {
		t.Fatalf("max connections %d", f.MaxConnections())
	}
}

func TestUseGroup(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("a"))
	addSeg(t, s, "b@x", []byte("b"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{UseGroup: true})
	for _, id := range []string{"a@x", "b@x"} {
		if _, err := f.Body(context.Background(), id, []string{"alt.binaries.test"}, core.PriorityLive); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.Stats().Commands["GROUP"]; n != 1 {
		t.Fatalf("GROUP sent %d times, want 1", n)
	}
}

func TestConcurrentStressWithReload(t *testing.T) {
	s1 := nntptest.Start(t, nntptest.Options{})
	s2 := nntptest.Start(t, nntptest.Options{})
	data := map[string][]byte{}
	for i := 0; i < 30; i++ {
		id := fmt.Sprintf("m%d@x", i)
		data[id] = randData(int64(100+i), 5000+i)
		addSeg(t, s1, id, data[id])
		addSeg(t, s2, id, data[id])
	}
	p1, p2 := s1.Provider("a", 3), s2.Provider("b", 2)
	p2.Backfill = true
	f := newFetcher(t, []config.UsenetProvider{p1, p2}, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				id := fmt.Sprintf("m%d@x", (w*7+i)%30)
				got, err := f.Body(ctx, id, nil, core.Priority(i%3))
				if err != nil {
					t.Errorf("%s: %v", id, err)
					continue
				}
				if !bytes.Equal(got, data[id]) {
					t.Errorf("%s: wrong payload", id)
				}
			}
		}(w)
	}
	for i := 0; i < 5; i++ {
		time.Sleep(10 * time.Millisecond)
		p1.Connections = 2 + i%2
		f.Update([]config.UsenetProvider{p1, p2})
		_ = f.Stats()
	}
	wg.Wait()
	if st := s1.Stats(); st.MaxActive > 3 {
		t.Fatalf("too many connections across reloads: %d", st.MaxActive)
	}
}

func TestTestProvider(t *testing.T) {
	ok := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	tlsSrv := nntptest.Start(t, nntptest.Options{TLS: true})
	f := newFetcher(t, nil, Options{TLSConfig: tlsSrv.ClientTLSConfig(), DialTimeout: 300 * time.Millisecond})
	ctx := context.Background()

	if err := f.TestProvider(ctx, ok.Provider("x", 1)); err != nil {
		t.Fatalf("good provider: %v", err)
	}
	if err := f.TestProvider(ctx, tlsSrv.Provider("x", 1)); err != nil {
		t.Fatalf("tls provider: %v", err)
	}

	kind := func(err error) string {
		var pe *ProviderError
		if !errors.As(err, &pe) {
			t.Fatalf("not a ProviderError: %v", err)
		}
		if pe.Message == "" {
			t.Fatal("empty message")
		}
		return pe.Kind
	}
	bad := ok.Provider("x", 1)
	bad.Password = "wrong"
	if k := kind(f.TestProvider(ctx, bad)); k != ProblemAuth {
		t.Fatalf("bad password: %s", k)
	}
	if k := kind(f.TestProvider(ctx, config.UsenetProvider{})); k != ProblemConfig {
		t.Fatalf("empty: %s", k)
	}

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	if k := kind(f.TestProvider(ctx, config.UsenetProvider{Host: "127.0.0.1", Port: port})); k != ProblemUnreachable {
		t.Fatalf("refused: %s", k)
	}

	// SSL on against a plain server.
	plainAsTLS := ok.Provider("x", 1)
	plainAsTLS.TLS = true
	err := f.TestProvider(ctx, plainAsTLS)
	if k := kind(err); k != ProblemTLS {
		t.Fatalf("tls against plain: %s (%v)", k, err)
	}
	// SSL off against a TLS server: the server waits for a ClientHello.
	tlsAsPlain := tlsSrv.Provider("x", 1)
	tlsAsPlain.TLS = false
	err = f.TestProvider(ctx, tlsAsPlain)
	if k := kind(err); k != ProblemTimeout && k != ProblemProtocol {
		t.Fatalf("plain against tls: %s (%v)", k, err)
	}
	if !strings.Contains(err.Error(), "SSL") {
		t.Fatalf("message should hint at SSL: %v", err)
	}
	// Untrusted certificate (default roots).
	if k := kind(TestProvider(ctx, tlsSrv.Provider("x", 1))); k != ProblemTLS {
		t.Fatalf("untrusted cert: %s", k)
	}
	// Connection limit at greeting.
	full := nntptest.Start(t, nntptest.Options{MaxConns: -1})
	full.SetMaxConns(1)
	hold := dialServer(t, full)
	defer hold.Close()
	if k := kind(f.TestProvider(ctx, full.Provider("x", 1))); k != ProblemUnavailable {
		t.Fatalf("full: %s", k)
	}
	// DNS failure, via the dialer hook (no real lookups in tests).
	dnsF := newFetcher(t, nil, Options{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: network, Err: &net.DNSError{Err: "no such host", Name: "news.example.invalid", IsNotFound: true}}
	}})
	if k := kind(dnsF.TestProvider(ctx, config.UsenetProvider{Host: "news.example.invalid", Port: 563, TLS: true})); k != ProblemDNS {
		t.Fatalf("dns: %s", k)
	}
}

// greetingGate holds an already received greeting before Dial can process it.
type greetingGate struct {
	net.Conn
	received chan<- struct{}
	release  <-chan struct{}
}

func (c *greetingGate) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.received != nil {
		close(c.received)
		c.received = nil
		<-c.release
	}
	return n, err
}

// tryPoolDial attempts one additional handshake while callers hold pool sockets.
func tryPoolDial(ctx context.Context, p *pool) error {
	if err := p.sem.Acquire(ctx, core.PriorityLive); err != nil {
		return err
	}
	defer p.sem.Release(core.PriorityLive)
	c, err := p.dialNew(ctx, 0)
	if err == nil {
		p.discard(c)
	}
	return err
}

func TestServerConnectionLimitBelowConfigured(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{MaxConns: 2})
	addSeg(t, s, "a@x", []byte("x"))

	received, releaseGreeting := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseGreeting) })
	releaseQuit := make(chan struct{})
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "QUIT" {
			<-releaseQuit
		}
		return nntptest.Fault{}
	})
	var dials atomic.Int32
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		KeepAlive: -1,
		limits:    limitTiming{widen: time.Hour},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			hold := dials.Add(1) == 3
			var d net.Dialer
			c, err := d.DialContext(ctx, network, addr)
			if err == nil && hold {
				c = &greetingGate{Conn: c, received: received, release: releaseGreeting}
			}
			return c, err
		},
	})
	t.Cleanup(func() {
		release()
		close(releaseQuit)
	})

	p := poolFor(t, f, "p")
	ctx := t.Context()
	first, err := p.get(ctx, core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.get(ctx, core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}

	// Deliver the two refusals on opposite sides of a slot return. The
	// delayed refusal already happened on the server while both sockets held.
	refused := make(chan error, 1)
	go func() { refused <- tryPoolDial(ctx, p) }()
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("third dial did not receive its greeting")
	}
	if err := tryPoolDial(ctx, p); !errors.Is(err, errAtLimit) {
		t.Fatalf("fourth dial = %v, want a capacity refusal", err)
	}
	if st := p.stats(); st.MaxConnections != 2 || st.LimitRefusals != 1 {
		t.Fatalf("first refusal did not teach a cap of 2: %+v", st)
	}
	p.put(first, core.PriorityLive)
	release()
	if err := <-refused; !errors.Is(err, errAtLimit) {
		t.Fatalf("third dial = %v, want a capacity refusal", err)
	}
	p.put(second, core.PriorityLive)
	if st := p.stats(); st.State != StateOK || st.MaxConnections != 2 ||
		st.LiveConnections != 2 || st.ConfiguredConnections != 4 ||
		!st.LimitLearned || st.ServerLimit != 0 || st.LimitRefusals != 2 {
		t.Fatalf("pool did not retain both working connections: %+v", st)
	}
	if st := s.Stats(); st.MaxActive != 2 || st.Rejected != 2 {
		t.Fatalf("unexpected server capacity accounting: %+v", st)
	}

	// A successful request after each widening deadline raises the cap by
	// one. Set the deadline directly so scheduling cannot change the result.
	s.SetMaxConns(4)
	for want := 3; want <= 4; want++ {
		p.mu.Lock()
		p.limit.widenAt = time.Time{}
		p.mu.Unlock()
		if got, err := f.Body(ctx, "a@x", nil, core.PriorityLive); err != nil || string(got) != "x" {
			t.Fatalf("BODY = %q, %v", got, err)
		}
		if st := p.stats(); st.MaxConnections != want || st.LimitLearned != (want < 4) {
			t.Fatalf("wanted a cap of %d after success: %+v", want, st)
		}
	}
}

// Giganews answers taken-down articles with "451 0 <id>": the article is
// unavailable there, so the fetcher must fall through to the next provider.
func TestTakedown451FallsThrough(t *testing.T) {
	primary := nntptest.Start(t, nntptest.Options{})
	addSeg(t, primary, "gone@x", []byte("alpha"))
	primary.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" || cmd == "STAT" {
			return nntptest.Fault{Code: 451, Text: "0 <" + arg + ">"}
		}
		return nntptest.Fault{}
	})
	second := nntptest.Start(t, nntptest.Options{})
	addSeg(t, second, "gone@x", []byte("alpha"))
	p1, p2 := primary.Provider("a", 2), second.Provider("b", 2)
	p2.Priority = 1
	f := newFetcher(t, []config.UsenetProvider{p1, p2}, Options{})
	got, err := f.Body(context.Background(), "gone@x", nil, core.PriorityLive)
	if err != nil || string(got) != "alpha" {
		t.Fatalf("body = %q, %v", got, err)
	}
	if ok, err := f.Stat(context.Background(), "gone@x"); err != nil || !ok {
		t.Fatalf("stat = %v, %v", ok, err)
	}

	// Taken down everywhere reads as missing, which triggers release failover.
	only := newFetcher(t, []config.UsenetProvider{p1}, Options{})
	if _, err := only.Body(context.Background(), "gone@x", nil, core.PriorityLive); !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v, want ErrArticleMissing", err)
	}
}

// NZBs carry message-ids without angle brackets; StatMany must answer under
// the ids exactly as given, or every lookup misses and healthy releases are
// rejected.
func TestStatManyKeysByCallerID(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "here@x", []byte("alpha"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{})
	got, err := f.StatMany(context.Background(), []string{"here@x", "<here@x>", "gone@x"})
	if err != nil {
		t.Fatal(err)
	}
	if !got["here@x"] || !got["<here@x>"] || got["gone@x"] {
		t.Fatalf("got %v", got)
	}
	if _, ok := got["gone@x"]; !ok {
		t.Fatal("missing ids must be reported as false, not absent")
	}
}

func TestPrimaryIdleFloorSurvivesTimeoutWithoutRedial(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "floor@x", []byte("warm"))
	// Drive the pool directly so only this test runs a sweep. The fetcher's
	// janitor can otherwise borrow a floor connection for DATE while the
	// test counts idle sockets.
	opts := Options{MinIdle: 2, IdleTimeout: time.Hour, KeepAlive: time.Second}
	opts.withDefaults()
	p := newPool("primary", s.Provider("primary", 4), &opts, quiet, opts.MinIdle, nil)
	t.Cleanup(p.close)
	ctx := context.Background()
	if err := p.warm(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if got := len(p.idle); got != 4 {
		t.Fatalf("idle before sweep = %d, want 4", got)
	}
	expired := time.Unix(1, 0)
	for _, c := range p.idle {
		c.used = expired
		c.idleSince = expired
	}
	dates := s.Stats().Commands["DATE"]
	dials := p.stats().Dials

	p.sweep()

	if st := p.stats(); st.LiveConnections != 2 {
		t.Fatalf("warm floor: %+v", st)
	}
	p.mu.Lock()
	idle := len(p.idle)
	for _, c := range p.idle {
		if c.used.Equal(expired) {
			t.Error("floor connection was not kept alive")
		}
	}
	p.mu.Unlock()
	if idle != 2 {
		t.Fatalf("idle floor = %d, want 2", idle)
	}
	if got := s.Stats().Commands["DATE"] - dates; got != 2 {
		t.Fatalf("DATE commands during sweep = %d, want 2", got)
	}
	if _, err := p.meteredBody(ctx, "floor@x", nil, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	if p.stats().Dials != dials {
		t.Fatal("sweep or request redialled the warm floor")
	}
}

func TestTinyBodyCheckBackfillsWhenStatClaimsTakenDownArticleExists(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	addSeg(t, a, "body@x", bytes.Repeat([]byte("a"), 1<<20))
	addSeg(t, b, "body@x", bytes.Repeat([]byte("b"), 1<<20))
	a.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{Code: 451, Text: "taken down"}
		}
		return nntptest.Fault{}
	})
	pa, pb := a.Provider("p", 2), b.Provider("b", 2)
	pb.Backfill = true
	f := newFetcher(t, []config.UsenetProvider{pa, pb}, Options{})
	if ok, err := f.Stat(context.Background(), "body@x"); err != nil || !ok {
		t.Fatalf("STAT fixture: %v %v", ok, err)
	}
	if err := f.CheckBody(context.Background(), "body@x", nil, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	if statsFor(f, "b").Bytes > 2*readBufferSize {
		t.Fatal("BODY check downloaded the full article")
	}
	b.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" {
			return nntptest.Fault{Code: 451, Text: "taken down"}
		}
		return nntptest.Fault{}
	})
	if err := f.CheckBody(context.Background(), "body@x", nil, core.PriorityLive); !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("global BODY absence not detected: %v", err)
	}
}

// Warm holds every slot it takes until all its connections are up, so it
// must not ask for more slots than a server-limited semaphore has.
func TestWarmWithShrunkSemaphoreDoesNotDeadlock(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{MinIdle: -1})
	p := f.pools[0]
	p.mu.Lock()
	p.limit.cap = 1
	p.mu.Unlock()
	p.applySize()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.Warm(ctx, 4); err != nil {
		t.Fatalf("Warm = %v", err)
	}
}

func TestStatStreamLiveUsesFourWayFanout(t *testing.T) {
	const fanout = 4
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 22)
	for i := range ids {
		ids[i] = fmt.Sprintf("live-%02d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	// Four STAT workers leave one connection free for BODY.
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", fanout+1)}, Options{MinIdle: -1})
	ready, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	var arrived atomic.Int32
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "STAT" {
			if arrived.Add(1) == fanout {
				close(ready)
			}
			<-release
		}
		return nntptest.Fault{}
	})
	type result struct {
		found map[string]bool
		err   error
	}
	done := make(chan result, 1)
	go func() {
		found, err := f.StatMany(t.Context(), ids)
		done <- result{found, err}
	}()
	select {
	case <-ready:
	case got := <-done:
		t.Fatalf("StatMany returned before %d STATs were in flight: %v", fanout, got.err)
	}
	if got := f.pools[0].sem.stats().InUse; got != fanout {
		t.Fatalf("STAT connections in use = %d, want %d", got, fanout)
	}
	unblock()
	got := <-done
	if got.err != nil || len(got.found) != len(ids) {
		t.Fatalf("StatMany = (%d, %v), want %d", len(got.found), got.err, len(ids))
	}
	for _, id := range ids {
		if !got.found[id] {
			t.Errorf("STAT missed %s", id)
		}
	}
}

func TestStatManyProtocolErrorDoesNotDemotePipeline(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := []string{"ok1@x", "ok2@x", "fail@x", "ok3@x"}
	for _, id := range ids {
		addSeg(t, s, id, []byte("x"))
	}
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && arg == "fail@x" {
			return nntptest.Fault{Code: 502, Text: "service unavailable"}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{MinIdle: -1, Retries: -1})
	p := f.pools[0]
	before := p.statLimiter.limit()
	_, err := p.statMany(context.Background(), ids)
	if err == nil {
		t.Fatal("expected 502 error")
	}
	if after := p.statLimiter.limit(); after != before {
		t.Fatalf("protocol 502 error demoted statPipeLimit from %d to %d", before, after)
	}
}

func TestSequentialPrefetchYieldsToBodyOnOneConnection(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 24)
	for i := range ids {
		id := fmt.Sprintf("bg-%02d@x", i)
		ids[i] = id
		addSeg(t, s, id, []byte("x"))
	}
	addSeg(t, s, "live@x", []byte("x"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{MinIdle: -1})
	p := f.pools[0]
	p.statLimiter.learned = 1

	firstBackground := make(chan struct{})
	liveQueued := make(chan struct{})
	var bgCommands, liveAfter atomic.Int32
	var queueOnce sync.Once
	p.sem.onSaturated = func(_, _, _ int) {
		queueOnce.Do(func() { close(liveQueued) })
	}
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && arg == "live@x" {
			liveAfter.Store(bgCommands.Load())
		}
		if cmd == "STAT" && bgCommands.Add(1) == 1 {
			close(firstBackground)
			<-liveQueued
		}
		return nntptest.Fault{}
	})

	bgCtx := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
	bgDone := make(chan error, 1)
	go func() {
		_, err := f.StatMany(bgCtx, ids)
		bgDone <- err
	}()
	<-firstBackground
	body, err := f.Body(t.Context(), "live@x", nil, core.PriorityLive)
	if err != nil || string(body) != "x" {
		t.Fatalf("live BODY = (%q, %v)", body, err)
	}
	if got := liveAfter.Load(); got != statSequentialBatchSize {
		t.Fatalf("live BODY serviced after %d background commands, want %d", got, statSequentialBatchSize)
	}
	if err := <-bgDone; err != nil {
		t.Fatalf("background StatMany: %v", err)
	}
}

func TestStatManyRetriesDropBeforeFirstReplySequentially(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "present@x", []byte("present"))
	var attempts atomic.Int32
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && arg == "present@x" && attempts.Add(1) == 1 {
			return nntptest.Fault{Drop: true}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{MinIdle: -1, FailThreshold: 1, Retries: -1})
	p := f.pools[0]
	got, err := f.StatMany(context.Background(), []string{"present@x", "missing@x"})
	missing, checked := got["missing@x"]
	if err != nil || !got["present@x"] || !checked || missing {
		t.Fatalf("STAT after first reply dropped = (%v, %v)", got, err)
	}
	if n := attempts.Load(); n != 2 {
		t.Fatalf("present article queried %d times, want 2", n)
	}
	if got := p.statBatches.Load(); got != 2 {
		t.Fatalf("STAT batches = %d, want one failed pipeline and one sequential batch", got)
	}
	if got := p.statLimiter.limit(); got != defaultStatPipelineLimit {
		t.Fatalf("single drop changed the provider's pipeline limit to %d", got)
	}
}

func TestStatManyOmitsUnknownIDsWhenSequentialRetryFails(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "unchecked@x", []byte("unchecked"))
	var attempts atomic.Int32
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && arg == "unchecked@x" {
			attempts.Add(1)
			return nntptest.Fault{Drop: true}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{MinIdle: -1, FailThreshold: 1, Retries: -1})
	got, err := f.StatMany(context.Background(), []string{"<unchecked@x>", "unchecked@x", "also-unchecked@x"})
	if err == nil || len(got) != 0 {
		t.Fatalf("failed retry returned definitive results: (%v, %v)", got, err)
	}
	if n := attempts.Load(); n != 2 {
		t.Fatalf("unchecked article queried %d times, want one pipeline attempt and one sequential retry", n)
	}
}
