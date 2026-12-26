package collections

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/homepublish"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestProviderPublicationFollowsResolvedRegion(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1234, 0)
	region := "ca"
	svc := &Service{db: store.OpenTest(t), now: func() time.Time { return now },
		catCfg: func() config.Catalog { return config.Catalog{Region: region} }}
	spec := core.CollectionSpec{ID: "21", MediaType: MediaMovie, Match: MatchAll}
	r := &rule{field: "watchProvider"}
	title := core.MovieKey(1)
	fingerprint := providerRuleFingerprint(spec, svc.region(r.region))
	if _, err := homepublish.Publish(ctx, svc.db, providerOutputKind, "21:0", now,
		providerOutput{Fingerprint: fingerprint, Keys: map[core.RatingKey]bool{title: true}}); err != nil {
		t.Fatal(err)
	}
	if keys, have := svc.publishedProviderSet(ctx, spec, 0, r, true, nil); !have || !keys[title] {
		t.Fatalf("region %s could not serve publication: %v, %t", region, keys, have)
	}
	region = "gb"
	if _, have := svc.publishedProviderSet(ctx, spec, 0, r, true, nil); have {
		t.Fatal("a regionless rule reused a publication from the former default region")
	}
	r.region = "ca"
	if keys, have := svc.publishedProviderSet(ctx, spec, 0, r, true, nil); !have || !keys[title] {
		t.Fatalf("explicit region did not retain its publication: %v, %t", keys, have)
	}
}

type unavailableProvider struct{ reads atomic.Int64 }

func (tmdb *unavailableProvider) GetJSON(context.Context, string, url.Values, any) error {
	tmdb.reads.Add(1)
	return errors.New("provider unavailable")
}

func TestFailedProviderRefreshRetainsPublishedSet(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(10000, 0)
	tmdb := &unavailableProvider{}
	background := &lifecycle.Group{}
	t.Cleanup(background.Close)
	svc := &Service{db: store.OpenTest(t), now: func() time.Time { return now },
		api: newTMDBAPI(tmdb, func() time.Time { return now }), background: background,
		buildBudget: time.Second, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	spec := core.CollectionSpec{ID: "21", MediaType: MediaMovie, Match: MatchAll}
	rule := &rule{field: "watchProvider", op: "is", refs: []ref{{ID: 8}}, region: "US"}
	title := core.MovieKey(1)
	fingerprint := providerRuleFingerprint(spec, svc.region(rule.region))
	at := now.Add(-2 * providerRefreshTTL)
	prior, err := homepublish.Publish(ctx, svc.db, providerOutputKind, "21:0", at,
		providerOutput{Fingerprint: fingerprint, Keys: map[core.RatingKey]bool{title: true}})
	if err != nil {
		t.Fatal(err)
	}

	if keys, have := svc.publishedProviderSet(ctx, spec, 0, rule, true, nil); !have || !keys[title] {
		t.Fatalf("stale set missing while refresh was queued: %v, %t", keys, have)
	}
	if drained := background.Idle(); drained != nil {
		select {
		case <-drained:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if got := tmdb.reads.Load(); got != 1 {
		t.Fatalf("TMDB refresh requests = %d, want 1", got)
	}
	var saved providerOutput
	stamp, err := homepublish.Read(ctx, svc.db, providerOutputKind, "21:0", 0, &saved)
	if err != nil || stamp.Revision != prior || !stamp.At.Equal(at) || !saved.Keys[title] {
		t.Fatalf("failure replaced good set: stamp=%+v output=%+v err=%v", stamp, saved, err)
	}
}
