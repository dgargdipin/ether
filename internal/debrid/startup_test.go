package debrid

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

type resumeLinkProvider struct {
	Provider
	link func(context.Context, Handle) (DirectLink, error)
}

func (p resumeLinkProvider) Link(ctx context.Context, h Handle) (DirectLink, error) {
	return p.link(ctx, h)
}

func TestWarmExistingTorBoxLinkReusesOnlyTheRememberedFile(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	payload := Payload{
		Key: "release", ReleaseID: "release", Provider: "tb", Kind: config.DebridTorBox,
		InfoHash: testHash, TorrentID: "123", FileID: "0", Path: "movie.mkv", Size: 128,
		URL: "https://edge.tb-cdn.pw/dld/old", Expires: now.Add(-time.Hour),
	}
	const warmURL = "https://edge.tb-cdn.pw/dld/prepared"
	cfg := config.Debrid{DirectToClient: true, Providers: []config.DebridProvider{{ID: "tb", Kind: config.DebridTorBox, Enabled: true, APIKey: "test-key"}}}
	var svc *Service
	var concurrentPayload *Payload
	calls := 0
	svc = NewService(cfg, Options{DB: store.OpenTest(t), Now: func() time.Time { return now }, NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) {
		return resumeLinkProvider{link: func(ctx context.Context, h Handle) (DirectLink, error) {
			calls++
			if !lowPriority(ctx) || h.TorrentID != payload.TorrentID || h.FileID != payload.FileID || h.Path != payload.Path || h.Size != payload.Size {
				t.Fatalf("unexpected link request for %+v", h)
			}
			if concurrentPayload != nil {
				svc.savePayload(ctx, *concurrentPayload)
			}
			return DirectLink{URL: warmURL, Size: payload.Size, Expires: now.Add(time.Hour)}, nil
		}}, nil
	}})
	svc.savePayload(ctx, payload)

	wrong := payload
	wrong.FileID = "1"
	svc.WarmExistingTorBoxLink(ctx, wrong.Encode())
	svc.entryByID("tb").sem.resize(1)
	svc.WarmExistingTorBoxLink(ctx, payload.Encode())
	if calls != 0 {
		t.Fatal("warming spent capacity on the wrong file or last provider slot")
	}
	svc.entryByID("tb").sem.resize(4)
	svc.WarmExistingTorBoxLink(ctx, payload.Encode())
	svc.WarmExistingTorBoxLink(ctx, payload.Encode())
	got, err := svc.Refresh(ctx, payload, false)
	if err != nil || got.URL != warmURL || calls != 1 {
		t.Fatalf("expected the foreground refresh to use the one prepared link, link calls=%d err=%v", calls, err)
	}

	newer := payload
	newer.URL, newer.Expires = "https://edge.tb-cdn.pw/dld/foreground", now.Add(time.Hour)
	concurrentPayload = &newer
	svc.savePayload(ctx, payload)
	svc.WarmExistingTorBoxLink(ctx, payload.Encode())
	got, ok := svc.storedPayload(ctx, payload.Key)
	if !ok || got.URL != newer.URL || calls != 2 {
		t.Fatal("the in-flight warm-up overwrote the current foreground link")
	}
}
