package animemap

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The map can expire after load returned it and before a miss is answered.
// The refresh that the miss starts must still give the generation of the
// snapshot that answered.
func TestKeepGenerationAfterExpiryDuringLookup(t *testing.T) {
	const feed = `[{"type":"TV","anilist_id":1,"anidb_id":23,"themoviedb_id":{"tv":30991},"season":{"tmdb":1}}]`
	base := time.Unix(1800000000, 0)
	var calls atomic.Int32 // clock reads in this lookup; -1 means no switch
	calls.Store(-1)
	now := func() time.Time {
		// load reads the clock twice for a current, checked map; every
		// later read sees the map expired.
		if n := calls.Load(); n >= 0 && calls.Add(1) > 2 {
			return base.Add(24 * time.Hour)
		}
		return base
	}
	var fetches atomic.Int32
	s := New(Options{URL: "https://map.invalid/f", TTL: 24 * time.Hour, Now: now, Client: &http.Client{Transport: mapTransport(func(*http.Request) (*http.Response, error) {
		fetches.Add(1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(feed))}, nil
	})}})
	keep := core.WithKeptBackground(t.Context())
	if _, _, gen, ok, err := s.LookupWithGeneration(keep, ep(30991, 1, 1, 1), AniList); !ok || err != nil || gen == 0 {
		t.Fatal("setup", ok, err, gen)
	}
	before := fetches.Load()
	calls.Store(0)
	ctx, cov := core.WithSearchCoverage(keep)
	_, _, gen, ok, err := s.LookupWithGeneration(ctx, ep(40001, 1, 1, 1), AniList)
	if fetches.Load() != before+1 {
		t.Fatal("the miss did not refresh the expired map", fetches.Load()-before)
	}
	if ok || err != nil || cov.MissingEvidence() || gen == 0 || gen != s.KeepGeneration() {
		t.Fatalf("ok %v err %v gap %v generation %d, current %d", ok, err, cov.MissingEvidence(), gen, s.KeepGeneration())
	}
}
