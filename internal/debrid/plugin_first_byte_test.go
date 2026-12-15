package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const pluginSeekOffset = 24 * testBlock

// All waits use the synctest clock, including the production watchdogs.
func TestPluginFirstByte(t *testing.T) {
	for _, tc := range []struct {
		name       string
		plugin     bool
		prefix     string
		firstDelay time.Duration
		requests   int
		wantErr    error
	}{
		{name: "slow byte on one connection", plugin: true, firstDelay: 2 * bodyStallTimeout, requests: 1},
		{name: "expired wait fails without retry", plugin: true, firstDelay: 2 * pluginFirstByteWait, requests: 1, wantErr: core.ErrSourceUnavailable},
		{name: "ordinary addon hedges", firstDelay: 2 * bodyStallTimeout, requests: 2},
		{name: "mid-body stall retries", plugin: true, prefix: "x", firstDelay: 2 * bodyStallTimeout, requests: 2},
		{name: "short body retries", plugin: true, prefix: "x", requests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := make(chan string, 16)
				src := newPluginFirstByteSource(t, tc.plugin, func(req *http.Request) (io.ReadCloser, error) {
					calls <- req.Header.Get("Range")
					if len(calls) == 1 {
						return &delayedPluginBody{ctx: req.Context(), prefix: strings.NewReader(tc.prefix), delay: tc.firstDelay}, nil
					}
					return io.NopCloser(strings.NewReader(strings.Repeat("x", 8*testBlock))), nil
				})
				buf := make([]byte, 4096)
				n, err := src.ReadAtContext(t.Context(), buf, pluginSeekOffset)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("read = %d, %v, want error %v", n, err, tc.wantErr)
				}
				if err == nil && (n != len(buf) || !bytes.Equal(buf, bytes.Repeat([]byte("x"), len(buf)))) {
					t.Fatalf("read returned %d incorrect bytes", n)
				}
				synctest.Wait()
				if got := len(calls); got != tc.requests {
					t.Fatalf("requests = %d, want %d", got, tc.requests)
				}
				if tc.wantErr != nil {
					src.f.mu.Lock()
					rerouted := !src.f.rerouteAt.IsZero()
					src.f.mu.Unlock()
					if rerouted {
						t.Fatal("first-byte timeout triggered a reroute")
					}
				}
				if n > 0 {
					if _, err := src.ReadAtContext(t.Context(), buf, pluginSeekOffset); err != nil || len(calls) != tc.requests {
						t.Fatalf("cached read made another request or failed: %v", err)
					}
				}
			})
		})
	}
}

func TestPluginFirstByteCancellation(t *testing.T) {
	for _, reason := range []string{"cancel", "deadline", "seek"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old := make(chan context.Context, 1)
				src := newPluginFirstByteSource(t, true, func(req *http.Request) (io.ReadCloser, error) {
					if strings.HasPrefix(req.Header.Get("Range"), fmt.Sprintf("bytes=%d-", pluginSeekOffset)) {
						old <- req.Context()
						return &delayedPluginBody{ctx: req.Context(), prefix: strings.NewReader(""), delay: 2 * pluginFirstByteWait}, nil
					}
					return io.NopCloser(strings.NewReader(strings.Repeat("x", 8*testBlock))), nil
				})
				var caller context.Context
				var cancel context.CancelFunc
				if reason == "deadline" {
					caller, cancel = context.WithTimeout(t.Context(), 2*bodyStallTimeout)
				} else {
					caller, cancel = context.WithCancel(t.Context())
				}
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, err := src.ReadAtContext(caller, make([]byte, 1), pluginSeekOffset)
					done <- err
				}()
				upstream := <-old
				synctest.Wait()
				wantErr := context.Canceled
				switch reason {
				case "seek":
					if _, err := src.ReadAtContext(t.Context(), make([]byte, 1), 48*testBlock); err != nil {
						t.Fatal(err)
					}
				case "cancel":
					cancel()
				case "deadline":
					<-caller.Done()
					wantErr = context.DeadlineExceeded
				}
				synctest.Wait()
				if upstream.Err() == nil || len(src.f.conns) != 0 {
					t.Fatal("abandoned request still holds a connection")
				}
				select {
				case err := <-done:
					if !errors.Is(err, wantErr) {
						t.Fatalf("abandoned read error = %v, want %v", err, wantErr)
					}
				default:
					t.Fatal("abandoned read still waiting")
				}
			})
		})
	}
}

func newPluginFirstByteSource(t *testing.T, plugin bool, body func(*http.Request) (io.ReadCloser, error)) *httpSource {
	t.Helper()
	const size = 64 * testBlock
	const url = "https://cdn.example.com/media"
	svc := NewService(config.Debrid{ReadAheadChunks: -1}, Options{})
	t.Cleanup(svc.Close)
	engine := NewEngine(svc, EngineOptions{Cache: newMemCache(), BlockSize: testBlock, HedgeDelay: time.Second})
	t.Cleanup(func() { engine.Close() })
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var start, end int64
		if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			return nil, err
		}
		rc, err := body(req)
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusPartialContent, Request: req, Body: rc,
			ContentLength: end - start + 1,
			Header:        http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", start, end, size)}},
		}, nil
	})}
	svc.direct.init()
	svc.direct.primary, svc.direct.hedge = client, client
	p := Payload{Key: "plugin-test", Kind: KindHTTP, PluginStream: plugin, URL: url, Link: url, Path: "video.mkv", Size: size}
	src, err := engine.Open(t.Context(), "plugin-test", p.Encode())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	return src.(*httpSource)
}

type delayedPluginBody struct {
	ctx    context.Context
	prefix *strings.Reader
	delay  time.Duration
}

func (b *delayedPluginBody) Read(p []byte) (int, error) {
	if b.prefix.Len() > 0 || b.delay == 0 {
		return b.prefix.Read(p)
	}
	if err := sleep(b.ctx, b.delay); err != nil {
		return 0, err
	}
	b.delay = 0
	b.prefix.Reset(strings.Repeat("x", 8*testBlock))
	return b.prefix.Read(p)
}

func (*delayedPluginBody) Close() error { return nil }
