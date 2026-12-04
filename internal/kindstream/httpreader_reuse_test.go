package kindstream

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/safefetch"
)

func TestParallelRangeClientUsesOwnHTTP1Pool(t *testing.T) {
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	defer origin.Close()

	base := origin.Client()
	rangeClient, closeIdle := safefetch.CloneRangeHTTPClient(base, 3)
	defer closeIdle()
	for _, tc := range []struct {
		client *http.Client
		major  int
	}{{rangeClient, 1}, {base, 2}} {
		response, err := tc.client.Get(origin.URL)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.ProtoMajor != tc.major {
			t.Fatalf("got %s, want HTTP/%d", response.Proto, tc.major)
		}
	}
}

type delayedFirstReadListener struct {
	net.Listener
	delay   time.Duration
	accepts atomic.Int32
}

func (l *delayedFirstReadListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.accepts.Add(1)
	return &delayedFirstReadConn{Conn: conn, delay: l.delay}, nil
}

type delayedFirstReadConn struct {
	net.Conn
	delay time.Duration
	once  sync.Once
}

func (c *delayedFirstReadConn) Read(p []byte) (int, error) {
	c.once.Do(func() { time.Sleep(c.delay) })
	return c.Conn.Read(p)
}

func TestParallelRangeWindowsReuseConnectionsAndFinalURL(t *testing.T) {
	const (
		connections = 6
		window      = 4 << 20
		windows     = 12
	)
	payload := make([]byte, window*windows)
	for i := range payload {
		payload[i] = byte(i ^ (i >> 11))
	}
	var leakedSecret atomic.Bool

	storage := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leakedSecret.Store(true)
		}
		var start, end int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil ||
			start < 0 || end < start || end >= len(payload) {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("ETag", `"stable"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	delayed := &delayedFirstReadListener{Listener: storage.Listener, delay: 300 * time.Millisecond}
	storage.Listener = delayed
	storage.Start()
	defer storage.Close()

	var redirects atomic.Int32
	var probeHadSecret atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirects.Add(1)
		if r.Header.Get("Authorization") == "Bearer probe-only" {
			probeHadSecret.Store(true)
		}
		http.Redirect(w, r, storage.URL+"/media.bin", http.StatusFound)
	}))
	defer origin.Close()

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = connections
	client := &http.Client{Transport: transport}
	t.Cleanup(client.CloseIdleConnections)
	tmpl, err := ParseURLTemplate(origin.URL+"/redirect", nil)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := newHTTPReaderAt(context.Background(), httpReaderConfig{
		Connections:      connections,
		Template:         tmpl,
		Headers:          map[string]string{"Authorization": "Bearer probe-only"},
		SecretHeaderKeys: []string{"Authorization"},
		Client:           client,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	started := time.Now()
	got := make([]byte, len(payload))
	for off := 0; off < len(got); off += window {
		if _, err := reader.ReadAt(got[off:off+window], int64(off)); err != nil {
			t.Fatalf("window at %d: %v", off, err)
		}
	}
	elapsed := time.Since(started)
	t.Logf("12 windows: redirects=%d storage_connections=%d elapsed=%s", redirects.Load(), delayed.accepts.Load(), elapsed)
	if !bytes.Equal(got, payload) {
		t.Fatal("relayed bytes differ from origin")
	}
	if !probeHadSecret.Load() || leakedSecret.Load() {
		t.Fatalf("redirect header policy: probe had secret=%v storage leaked secret=%v", probeHadSecret.Load(), leakedSecret.Load())
	}
	if n := redirects.Load(); n != 1 {
		t.Errorf("redirect endpoint requests = %d, want only the probe", n)
	}
	if n := delayed.accepts.Load(); n > connections {
		t.Errorf("storage connections = %d, want at most %d reused across windows (elapsed %s)", n, connections, elapsed)
	}
}

func TestReadAheadOverlapsNextParallelWindow(t *testing.T) {
	const window = seqBufMaxWindow
	payload := make([]byte, 2*window)
	for i := range payload {
		payload[i] = byte(i ^ (i >> 11))
	}
	nextStarted := make(chan struct{})
	var nextOnce sync.Once
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil ||
			start < 0 || end < start || end >= len(payload) {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if start >= window {
			nextOnce.Do(func() { close(nextStarted) })
		}
		w.Header().Set("ETag", `"stable"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	defer origin.Close()
	tmpl, err := ParseURLTemplate(origin.URL+"/media.bin", nil)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := newHTTPReaderAt(context.Background(), httpReaderConfig{
		Connections: 2,
		Template:    tmpl,
		Client:      origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	first := make([]byte, window)
	if _, err := reader.ReadAt(first, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	buffered := newSeqBufferedReaderAt(ctx, reader, int64(len(payload))).(*seqBufferedReaderAt)
	got := make([]byte, 32<<10)
	if _, err := buffered.ReadAt(got, window/2); err != nil {
		t.Fatal(err)
	}
	if buffered.prefetch != nil {
		t.Fatal("a fresh seek started a speculative range request")
	}
	buffered.buf = first
	buffered.bufOff = 0
	buffered.window = window
	if _, err := buffered.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload[:len(got)]) {
		t.Fatal("buffered bytes differ from origin")
	}
	select {
	case <-nextStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("next window did not start while the current window was still buffered")
	}
	cancel()
	buffered.mu.Lock()
	buffered.stopPrefetch()
	buffered.mu.Unlock()
}
