package debrid

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestTorBoxInterruptedMedia(t *testing.T) {
	for _, suffix := range []string{"io", "st"} {
		t.Run(suffix, func(t *testing.T) {
			const key = "fixture-account-1848-synthetic-key"
			const size = 1 << 20
			var api, media atomic.Int32
			var logs bytes.Buffer
			cfg := config.DebridProvider{Kind: config.DebridTorBox, ID: "fixture-1848", APIKey: key, Enabled: true}
			s := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}, ReadAheadChunks: -1}, Options{ProviderLinkKey: []byte("synthetic provider proof fixture"), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			defer s.Close()
			ent := s.entryByID(cfg.ID)
			if ent == nil {
				t.Fatal("no test account")
			}
			tb := ent.p.(*torBox)
			host := "node.tb-cdn." + suffix
			link := "https://" + host + "/dl/77/file.mkv?file_id=1&token=" + key + "&id=77"
			tb.opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/torrents/requestdl") || req.URL.Scheme != "https" || req.Header.Get("Authorization") != "Bearer "+key || req.URL.Query().Get("token") != key {
					return nil, errors.New("unexpected API request")
				}
				api.Add(1)
				raw, _ := json.Marshal(map[string]any{"success": true, "data": link})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header), Request: req}, nil
			})}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			p := Payload{Key: "movie", Provider: cfg.ID, Kind: cfg.Kind, TorrentID: "77", FileID: "1", InfoHash: testHash, Path: "Movie.mkv", Size: size}
			p, err := s.relink(ctx, ent, p)
			if err != nil {
				t.Fatalf("authenticated answer rejected, credential guard=%t API calls=%d", errors.Is(err, errProviderCredentialEcho), api.Load())
			}
			if api.Load() == 0 {
				t.Fatal("API path untested")
			}
			hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Hostname() != host || req.URL.Scheme != "https" || req.URL.Query().Get("token") != key || req.Header.Get("Authorization") != "" || req.Header.Get("Referer") != "" {
					t.Error("invalid media endpoint or headers")
					return nil, errors.New("fixture rejected media grant")
				}
				var a, b int
				if n, _ := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &a, &b); n != 2 || a < 0 || b < a || b >= size {
					return nil, errors.New("invalid range")
				}
				media.Add(1)
				h := make(http.Header)
				h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, size))
				h.Set("Content-Length", fmt.Sprint(b-a+1))
				if suffix == "st" {
					raw := fmt.Sprintf("HTTP/1.1 206 Partial Content\r\nContent-Range: bytes %d-%d/%d\r\nTransfer-Encoding: chunked\r\n\r\n4\r\ndata\r\n0\r\n%s\r\n\r\n", a, b, size, req.URL.Query().Get("token"))
					return http.ReadResponse(bufio.NewReader(strings.NewReader(raw)), req)
				}
				return &http.Response{StatusCode: 206, Header: h, ContentLength: int64(b - a + 1), Request: req, Body: io.NopCloser(io.MultiReader(strings.NewReader("data"), iotest.ErrReader(errors.New("read interrupted for "+req.URL.String()))))}, nil
			})}
			e := NewEngine(s, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: -1, BlockSize: testBlock, HTTPClient: hc, HedgeClient: hc, Logger: s.log})
			defer e.Close()
			raw := p.Encode()
			if strings.Contains(string(raw), key) {
				t.Fatal("account token persisted in internal descriptor")
			}
			src, err := e.Open(ctx, "torbox-fixture", raw)
			if err != nil {
				t.Fatalf("opening serialized descriptor failed, exposed key=%t", strings.Contains(err.Error(), key))
			}
			defer src.Close()
			f := src.(*httpSource)
			_, failure := f.ReadAtContext(ctx, make([]byte, 4096), 0)
			if media.Load() == 0 || failure == nil {
				t.Fatal("fixture did not interrupt a body")
			}
			src.Close()
			e.Close()
			s.Close()
			logLeak, errLeak := strings.Contains(logs.String(), key), strings.Contains(failure.Error(), key)
			t.Logf("credential observed in retry log=%t, playback error=%t, retry warning=%t, range warning=%t", logLeak, errLeak, strings.Contains(logs.String(), "body interrupted"), strings.Contains(logs.String(), "range failed"))
			if logLeak || errLeak {
				t.Error("credential reached diagnostic output")
			}
			t.Logf("relayed ranges, API=%d media=%d", api.Load(), media.Load())
		})
	}
}

type interruptedMediaBody struct{ err error }

func (b interruptedMediaBody) Read([]byte) (int, error) { return 0, b.err }
func (b interruptedMediaBody) Close() error             { return b.err }

func TestProtectedMediaSocketErrors(t *testing.T) {
	for kind, raw := range map[string]string{
		config.DebridTorBox:   "https://nexus-001.tb-cdn.io/movie?token=",
		config.DebridDebrider: "https://debrider.app" + debriderPath + testHash + "/movie.mkv",
	} {
		t.Run(kind, func(t *testing.T) {
			hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := interruptedMediaBody{fmt.Errorf("interrupted %s: %w", r.URL, syscall.ECONNRESET)}
				return &http.Response{StatusCode: http.StatusPartialContent, Body: body, Request: r}, nil
			})}
			e := NewEngine(nil, EngineOptions{HTTPClient: hc, HedgeClient: hc})
			defer e.Close()
			ctx := context.WithValue(t.Context(), providerMediaKey{}, mediaRoute{key: kind})
			ctx = context.WithValue(ctx, providerMediaCredentialKey{}, responseCanary)
			if kind == config.DebridTorBox {
				ctx = context.WithValue(ctx, torBoxTokenTargetKey{}, raw)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := e.doMediaRequest(hc, req)
			if err != nil {
				t.Fatal(err)
			}
			_, readErr := resp.Body.Read(make([]byte, 1))
			for _, err := range []error{readErr, resp.Body.Close()} {
				if !errors.Is(err, syscall.ECONNRESET) || providerCredentialEcho(responseCanary, err.Error()) {
					t.Fatal("the response lost its socket error type or exposed account data")
				}
			}
		})
	}
}
