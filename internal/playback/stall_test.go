package playback

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestStallWriterFailsNonReadingClient connects a client that sends a
// request and never reads the body: the handler's writes must error out
// shortly after the socket buffers fill instead of blocking forever.
func TestStallWriterFailsNonReadingClient(t *testing.T) {
	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w = newStallWriter(w, 200*time.Millisecond)
		buf := make([]byte, 256<<10)
		for {
			if _, err := w.Write(buf); err != nil {
				done <- err
				return
			}
		}
	}))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("write succeeded")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("handler still blocked writing to a client that stopped reading")
	}
}

// TestStallWriterKeepsSlowReader checks a client that keeps reading, if
// slowly, is never cut off, and that deadlines do not leak to the next
// request on a kept-alive connection.
func TestStallWriterKeepsSlowReader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w = newStallWriter(w, 300*time.Millisecond)
		w.Header().Set("Content-Length", "8")
		for i := 0; i < 4; i++ {
			w.Write([]byte("ab"))
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
	}))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)
	for i := 0; i < 2; i++ {
		fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		body := make([]byte, 8)
		if _, err := io.ReadFull(resp.Body, body); err != nil || string(body) != "abababab" {
			t.Fatalf("request %d body %q err %v", i, body, err)
		}
		resp.Body.Close()
		time.Sleep(400 * time.Millisecond) // past the last deadline
	}
}

type blockedRangeWriter struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	stopped chan struct{}
	session context.Context
}

func (w *blockedRangeWriter) Write([]byte) (int, error) {
	close(w.entered)
	<-w.stopped
	return 0, io.ErrClosedPipe
}

func (w *blockedRangeWriter) SetWriteDeadline(time.Time) error {
	if w.session.Err() != nil {
		close(w.stopped)
	}
	return nil
}

func TestStopInterruptsAnActiveDirectRangeWrite(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "plex-client")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Range", "bytes=0-99")
	h.m.ServeRange(httptest.NewRecorder(), req, ps.ID)

	w := &blockedRangeWriter{
		ResponseRecorder: httptest.NewRecorder(),
		entered:          make(chan struct{}),
		stopped:          make(chan struct{}),
		session:          h.m.lookup(ps.ID).stopCtx,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.m.ServeRange(w, httptest.NewRequest(http.MethodGet, "/", nil), ps.ID)
	}()
	<-w.entered
	h.m.Stop(ps.ID)
	<-done
}
