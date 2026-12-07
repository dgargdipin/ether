package resolver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type wrongContentIndexer struct{ fakeIndexer }

func (*wrongContentIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return nil, core.ErrWrongContent
}

func TestExactTorrentFailureUpdatesVersionHealth(t *testing.T) {
	rel := movieReleases()[1]
	rel.Protocol = core.ProtocolTorrent
	idx := &wrongContentIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{rel}}}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	caps := webCaps()
	caps.Protocol = "vela"
	req := core.ResolveRequest{Title: matrixTitle(), Client: caps, Prefer: rel.ID, PreferredOnly: true}
	if got, err := svc.Resolve(t.Context(), req); !errors.Is(err, core.ErrNotAvailable) || got != nil {
		t.Fatalf("exact resolve = %+v, %v", got, err)
	}
	if !svc.VersionSourceUnavailable(req.Title.Key, rel) || svc.VersionSourceUnavailable(core.MovieKey(1), rel) {
		t.Fatal("wrong file did not mark only the exact title's version unavailable")
	}
	if !svc.recentlyFailedGrabKey(versionSourceKey(req.Title.Key, rel.ID)) {
		t.Fatal("wrong-file refusal did not enter durable version health memory")
	}
}

// A remembered healthy source belongs to playback. The resolver checks the
// explicit pick without paying to validate a fresh fallback it will discard.
func TestPreferredOnlyDoesNotValidateAutomaticFallback(t *testing.T) {
	var checks atomic.Int64
	svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{unhealthy: map[string]bool{"sd720": true}, checks: &checks}, nil, testCfg(), Options{})
	defer svc.Close()
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), Prefer: "sd720", PreferredOnly: true}
	got, err := svc.Resolve(context.Background(), req)
	if !errors.Is(err, core.ErrNotAvailable) || got != nil {
		t.Fatalf("preferred-only result %+v %v", got, err)
	}
	if checks.Load() != 1 {
		t.Fatalf("validated a fallback: checks=%d", checks.Load())
	}
	req.PreferredOnly = false
	got, err = svc.Resolve(context.Background(), req)
	if err != nil || got == nil || got.Release.ID == "sd720" {
		t.Fatalf("normal fallback contract lost %+v %v", got, err)
	}
}
