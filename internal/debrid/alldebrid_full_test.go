package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

// A full AllDebrid account refuses uploads with MAGNET_TOO_MANY. That is a
// full account, not a request throttle: the account is not paused and later
// requests are still sent.
func TestAllDebridAccountFullIsNotRateLimited(t *testing.T) {
	f := &fakeAD{}
	base := f.handler(t)
	var uploads atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v4/magnet/upload" {
			uploads.Add(1)
			fmt.Fprint(w, `{"status":"error","error":{"code":"MAGNET_TOO_MANY","message":"Magnets limit reached"}}`)
			return
		}
		base.ServeHTTP(w, r)
	}))
	defer srv.Close()
	p := newAllDebrid(testKey, fastOpts(srv.URL))
	for i := range 2 {
		_, err := p.Acquire(context.Background(), acquireReq(true))
		if !errors.Is(err, core.ErrDownloadLimit) || !errors.Is(err, core.ErrStoredLimit) || errors.Is(err, ErrRateLimited) || errors.Is(err, core.ErrDebridThrottled) {
			t.Fatalf("upload %d: %v, want the download limit and no throttle", i+1, err)
		}
	}
	if uploads.Load() != 2 {
		t.Fatalf("uploads sent = %d, want 2 (the account was paused)", uploads.Load())
	}
}

// A full account is reported as stored items, not as busy download slots,
// on both the Play and the download-queue path.
func TestStoredLimitIsReportedAsStoredItems(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		metric string
		limit  int64
	}{
		{"stored", ErrStoredLimit, "stored_items", 0},
		{"active", ErrDownloadLimit, "active_downloads", 1},
	} {
		for _, path := range []string{"play", "queue"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				bus, rec := events.NewTestBus(t)
				fake := &quotaFakeProvider{Provider: newFakeProvider(config.DebridAllDebrid, nil, nil), acqErr: fmt.Errorf("alldebrid: full: %w", tc.err)}
				pc := config.DebridProvider{ID: "ad-1", Name: "AllDebrid", Kind: config.DebridAllDebrid, APIKey: "key-1", Enabled: true}
				svc := NewService(config.Debrid{Providers: []config.DebridProvider{pc}}, Options{Events: bus,
					NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return fake, nil }})
				run := svc.Acquire
				if path == "queue" {
					run = svc.QueueDownload
				}
				rel := core.Release{ID: "rel", Name: "Movie.2024.mkv", Protocol: core.ProtocolTorrent, InfoHash: testHash}
				_, runErr := run(context.Background(), rel)
				if !errors.Is(runErr, core.ErrDownloadLimit) || errors.Is(runErr, core.ErrStoredLimit) != (tc.err == ErrStoredLimit) {
					t.Fatalf("%s: %v", path, runErr)
				}
				ev := rec.WaitFor(t, events.EventProviderQuotaExhausted, time.Second)
				p, err := events.DecodePayload[events.ProviderQuotaExhaustedPayload](ev)
				if err != nil || p.Metric != tc.metric || p.Used != tc.limit || p.Limit != tc.limit {
					t.Fatalf("%s: quota event %+v %v", path, p, err)
				}
				if verr := events.NewBuiltinRegistry().ValidatePayload(ev.Type, ev.Payload); verr != nil {
					t.Fatalf("%s: quota event invalid: %v", path, verr)
				}
				if path == "queue" && tc.err == ErrStoredLimit && strings.Contains(runErr.Error(), "active-download") {
					t.Fatalf("queue error names the wrong limit: %v", runErr)
				}
			})
		}
	}
}
