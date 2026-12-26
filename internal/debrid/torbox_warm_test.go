package debrid

import (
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
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestTorBoxWarmAccountChange(t *testing.T) {
	for _, suffix := range []string{"rotate-slot", "delete-slot", "rotate-signature", "delete-signature"} {
		t.Run(suffix, func(t *testing.T) {
			const key = "fixture-account-1848-synthetic-key"
			const size = 1 << 20
			var api, media atomic.Int32
			var logs bytes.Buffer
			var changed atomic.Bool
			cfg := config.DebridProvider{Kind: config.DebridTorBox, ID: "fixture-1848", APIKey: key, Enabled: true}
			s := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}, ReadAheadChunks: -1}, Options{ProviderOptions: ProviderOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("fixture: remint unavailable") })}}, ProviderLinkKey: []byte("synthetic provider proof fixture"), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			defer s.Close()
			ent := s.entryByID(cfg.ID)
			if ent == nil {
				t.Fatal("no test account")
			}
			tb := ent.p.(*torBox)
			host := "node.tb-cdn.io"
			sig := key
			if strings.HasSuffix(suffix, "signature") {
				sig = "synthetic-signed-media"
			}
			link := "https://" + host + "/dl/77/file.mkv?file_id=1&token=" + sig + "&id=77"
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
				if changed.Load() {
					t.Errorf("reused original host after account change (empty=%t oldsignature=%t accountkey=%t)", req.URL.Query().Get("token") == "", req.URL.Query().Get("token") == "synthetic-signed-media", req.URL.Query().Get("token") == key)
				}
				if !changed.Load() && (req.URL.Hostname() != host || req.URL.Scheme != "https" || req.URL.Query().Get("token") != sig || req.Header.Get("Authorization") != "" || req.Header.Get("Referer") != "") {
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
				return &http.Response{StatusCode: 206, Header: h, ContentLength: int64(b - a + 1), Request: req, Body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{0x39}, b-a+1)))}, nil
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
			for i := 0; i < 1; i++ {
				if d, ok := f.DirectURL(); ok || strings.Contains(d.URL, key) {
					t.Fatal("server-only URL returned from DirectURL")
				}
				buf := make([]byte, 4096)
				if n, err := f.ReadAtContext(ctx, buf, int64(i*size/2)); err != nil || n != len(buf) || buf[0] != 0x39 {
					t.Fatalf("missing media, API calls=%d media calls=%d", api.Load(), media.Load())
				}
			}
			if media.Load() == 0 {
				t.Fatal("no media calls")
			}
			changed.Store(true)
			if strings.HasPrefix(suffix, "rotate") {
				cfg.APIKey = "synthetic-rotated-credential"
				s.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{cfg}, ReadAheadChunks: -1})
			} else {
				s.UpdateConfig(config.Debrid{})
			}
			before := media.Load()
			if n, err := f.ReadAtContext(ctx, make([]byte, 4096), size/2); err == nil || n != 0 || media.Load() != before {
				t.Fatal("an open source used the old route for a new range")
			}
			second, err := e.Open(ctx, "torbox-fixture", raw)
			if err != nil {
				t.Log("refused at open")
				return
			}
			defer second.Close()
			f2 := second.(*httpSource)
			t.Logf("reused file=%t", f2.f == f.f)
			if n, err := f2.ReadAtContext(ctx, make([]byte, 4096), size/2); err == nil && n > 0 {
				t.Error("server accepted stale route")
			}
			status, _ := json.Marshal(s.Status())
			if strings.Contains(logs.String()+string(status), key) {
				t.Fatal("exposed key in status or log")
			}
			t.Logf("relayed ranges, API=%d media=%d", api.Load(), media.Load())
		})
	}
}
