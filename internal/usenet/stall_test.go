package usenet

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// net.Pipe returns a bare deadline error. Give it the same operation metadata
// as TCP so the deterministic fixture exercises read-timeout classification.
type stallTestConn struct{ net.Conn }

func (c stallTestConn) Read(buf []byte) (int, error) {
	n, err := c.Conn.Read(buf)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = readTimeoutErr()
	}
	return n, err
}

func stallTestProvider(id string, backfill bool) config.UsenetProvider {
	return config.UsenetProvider{ID: id, Host: id + ".test", Port: 119, Connections: 1, Enabled: true, Backfill: backfill}
}

func stallTestDial(active *atomic.Int32, reply func(addr string) string) func(context.Context, string, string) (net.Conn, error) {
	return func(_ context.Context, _, addr string) (net.Conn, error) {
		client, server := net.Pipe()
		active.Add(1)
		go func() {
			defer active.Add(-1)
			defer server.Close()
			_, _ = io.WriteString(server, "200 test\r\n")
			r := bufio.NewReader(server)
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if !strings.HasPrefix(line, "BODY ") {
					return
				}
				if _, err := io.WriteString(server, reply(addr)); err != nil {
					return
				}
			}
		}()
		return stallTestConn{client}, nil
	}
}

func TestStalledBodyBackfillsAndTripsBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reply := pipelineReply(t, "movie")
		var active, bodies atomic.Int32
		dial := stallTestDial(&active, func(addr string) string {
			if addr == "p.test:119" {
				bodies.Add(1)
				return ""
			}
			return reply
		})
		f := newFetcher(t, []config.UsenetProvider{stallTestProvider("p", false), stallTestProvider("b", true)}, Options{
			DialContext: dial, IdleReadTimeout: 30 * time.Millisecond, BackoffMin: time.Minute, Retries: 4, FailThreshold: 2,
		})
		for i := 1; i <= 4; i++ {
			data, err := f.Body(t.Context(), "a@x", nil, core.PriorityLive)
			if err != nil || string(data) != "movie" {
				t.Fatalf("backfill: %q %v", data, err)
			}
			if got := bodies.Load(); got != int32(min(i, 3)) {
				t.Fatalf("after fetch %d: %d primary BODY requests, want %d", i, got, min(i, 3))
			}
			want := StateOK
			if i >= 3 {
				want = StateBackoff
			}
			if st := statsFor(f, "p"); st.State != want {
				t.Fatalf("after fetch %d: primary state = %q, want %q", i, st.State, want)
			}
		}
	})
}

func TestIdleDeadlineRenewsWithProgress(t *testing.T) {
	// Fake time: the 20 ms progress writes and the 80 ms idle window are
	// exact, so a slow runner cannot stretch a gap past the idle timeout.
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		c := &idleReadConn{Conn: a, idle: 80 * time.Millisecond}
		c.SetDeadline(time.Now().Add(2 * time.Second))
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer b.Close()
			for i := 0; i < 6; i++ {
				time.Sleep(20 * time.Millisecond)
				if _, err := b.Write([]byte{1}); err != nil {
					return
				}
			}
		}()
		data, err := io.ReadAll(c)
		// A read timeout can leave the peer blocked in Write. Close this end
		// before joining the writer, rather than deferring the close past the join.
		a.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("progress writer did not stop after closing the reader")
		}
		// net.Pipe reports io.ErrClosedPipe when its peer closes, unlike a TCP
		// socket's EOF. That is a normal end after all six progress bytes; the
		// regression this test guards against is an idle timeout before them.
		if (err != nil && !errors.Is(err, io.ErrClosedPipe)) || len(data) != 6 {
			t.Fatalf("healthy progress timed out: %d %v", len(data), err)
		}
	})
}

func TestHungBodyStatusTripsBreakerAtDefaultTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var active atomic.Int32
		opts := Options{MinIdle: -1, KeepAlive: -1, DialContext: stallTestDial(&active, func(string) string {
			return ""
		})}
		opts.withDefaults()
		p := newPool("test", stallTestProvider("test", false), &opts, opts.Logger, -1, nil)
		defer p.close()
		for i := 1; i <= minCommandSocketFailures; i++ {
			_, _, err := p.body(t.Context(), "slow@test", nil, core.PriorityLive, nil)
			if !errors.Is(err, errBodyResponseTimeout) || !isTimeoutError(err) {
				t.Fatalf("BODY error = %v", err)
			}
			want := StateOK
			if i == minCommandSocketFailures {
				want = StateBackoff
			}
			if state := stateOf(p); state != want {
				t.Fatalf("breaker after %d hung BODY commands = %s, want %s", i, state, want)
			}
		}
	})
}
