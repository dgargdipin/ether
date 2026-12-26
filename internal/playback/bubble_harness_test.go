package playback

import (
	"context"
	"net"
	"net/http"
	"sync"
	"testing"
)

// newBubbleHarness is newHarness for a test running inside synctest.Test.
// The Manager's deadlines then run on the bubble's clock, which moves only
// when every goroutine in the bubble is blocked: a deadline expires because
// the work it bounds is stalled, never because the machine is slow.
//
// A goroutine waiting on a real socket is never durably blocked, so the
// bubble clock could not move while the TCP loopback server listened. The
// harness serves the same loopback handler over an in-memory listener
// instead, and the fake ffprobe dials it, so preparation still probes the
// real source bytes through HTTP.
func newBubbleHarness(t *testing.T, rels []*fakeRelease, ids []string, opts ...harnessOpt) *harness {
	t.Helper()
	h := newHarness(t, rels, ids, opts...)
	h.serveInBubble()
	return h
}

// serveInBubble moves a harness built inside synctest.Test onto the
// in-memory loopback described at newBubbleHarness.
func (h *harness) serveInBubble() {
	t := h.t
	t.Helper()
	if err := h.m.srv.Close(); err != nil {
		t.Fatal(err)
	}
	// h.m.srv stays the closed TCP server: New's serve goroutine reads it
	// when it starts, and must find it closed.
	ln := newPipeListener()
	srv := &http.Server{Handler: h.m.srv.Handler, ErrorLog: h.m.srv.ErrorLog}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(ln)
	}()
	h.tr.client = &http.Client{
		Timeout: h.tr.client.Timeout,
		Transport: &http.Transport{
			DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return ln.dial(ctx) },
			DisableKeepAlives: true,
		},
	}
	// Runs before the harness closes the Manager: every bubble goroutine
	// must have exited when the test function returns.
	t.Cleanup(func() {
		_ = srv.Close()
		<-served
	})
}

// pipeListener is a net.Listener whose connections are in-memory pipes.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(ctx context.Context) (net.Conn, error) {
	server, client := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }
