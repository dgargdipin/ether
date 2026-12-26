package animemap

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The secondary feed supplies unrelated mappings even when the primary
// feed contains no usable records.
const unmappedPrimary = `[{"type":"TV","anilist_id":301,"anidb_id":401}]`
const secondaryMappings = `<anime-list>
<anime anidbid="901" tvdbid="19000" defaulttvdbseason="1" tmdbtv="9000" tmdbseason="1"><name>Unrelated</name></anime>
</anime-list>`

func noPrimaryService(dir string, now *time.Time) *Service {
	return New(Options{
		URL: "https://map.invalid/primary", AnimeListsURL: "https://map.invalid/xml",
		CacheDir: dir, TTL: 24 * time.Hour, Now: func() time.Time { return *now },
		Client: &http.Client{Transport: mapTransport(func(r *http.Request) (*http.Response, error) {
			body := unmappedPrimary
			if r.URL.Path == "/xml" {
				body = secondaryMappings
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})},
	})
}

func requireUnconfirmed(t *testing.T, s *Service) {
	t.Helper()
	ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
	_, _, ok, err := s.Lookup(ctx, ep(1000, 1, 1, 1), AniList)
	if ok || err == nil || !cov.MissingEvidence() || s.KeepGeneration() != 0 {
		t.Fatal(ok, err, cov.MissingEvidence(), s.KeepGeneration())
	}
}

func TestKeepRequiresPrimaryMappings(t *testing.T) {
	now := time.Unix(1800000000, 0)

	requireUnconfirmed(t, noPrimaryService(t.TempDir(), &now))
	dir := t.TempDir()
	s := noPrimaryService(dir, &now)
	if _, _, _, err := s.Lookup(core.WithExplicitPlay(t.Context()), ep(9000, 1, 1, 1), AniList); err != nil {
		t.Fatal(err)
	}
	if idx := s.idx.Load(); idx == nil || hasPrimaryMappings(idx) || idx.asOf.IsZero() {
		t.Fatal("expected a dated secondary-only snapshot")
	}
	requireUnconfirmed(t, s)
	requireUnconfirmed(t, noPrimaryService(dir, &now))
}

// A current snapshot without primary mappings, published by Play or restored
// from disk, must not hold Keep off for the whole TTL. Keep refreshes it under
// its own one-hour retry and recovers once the primary feed is usable.
func TestKeepRetriesSecondaryOnlySnapshot(t *testing.T) {
	const goodPrimary = `[{"type":"TV","anilist_id":301,"anidb_id":401,"themoviedb_id":{"tv":1000},"season":{"tmdb":1}}]`
	for _, source := range []string{"published", "restored"} {
		t.Run(source, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			var primary atomic.Value
			primary.Store(unmappedPrimary)
			var primaryHits atomic.Int32
			dir := t.TempDir()
			newService := func() *Service {
				return New(Options{
					URL: "https://map.invalid/primary", AnimeListsURL: "https://map.invalid/xml",
					CacheDir: dir, TTL: 24 * time.Hour, Now: func() time.Time { return now },
					Client: &http.Client{Transport: mapTransport(func(r *http.Request) (*http.Response, error) {
						body := secondaryMappings
						if r.URL.Path == "/primary" {
							primaryHits.Add(1)
							body = primary.Load().(string)
						}
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
					})},
				})
			}
			s := newService()
			if _, _, _, err := s.Lookup(core.WithExplicitPlay(t.Context()), ep(9000, 1, 1, 1), AniList); err != nil {
				t.Fatal(err)
			}
			if source == "restored" {
				s = newService()
			}
			keep := func(wantFetches int32, wantOK bool) {
				t.Helper()
				before := primaryHits.Load()
				ctx, cov := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
				id, _, ok, err := s.Lookup(ctx, ep(1000, 1, 1, 1), AniList)
				if got := primaryHits.Load() - before; got != wantFetches {
					t.Fatalf("primary fetches %d, want %d", got, wantFetches)
				}
				if wantOK {
					if !ok || err != nil || id != 301 || cov.MissingEvidence() || s.KeepGeneration() == 0 {
						t.Fatalf("id %d ok %v err %v gap %v generation %d", id, ok, err, cov.MissingEvidence(), s.KeepGeneration())
					}
				} else if ok || !errors.Is(err, ErrUnavailable) || !cov.MissingEvidence() || s.KeepGeneration() != 0 {
					t.Fatalf("want unavailable with a gap: ok %v err %v gap %v generation %d", ok, err, cov.MissingEvidence(), s.KeepGeneration())
				}
			}
			keep(1, false) // refresh at once; the primary feed is still unusable
			// The secondary-only snapshot is what the service holds, restored
			// from disk in the restored case, not an empty cold service.
			if idx := s.idx.Load(); idx == nil || idx.asOf.IsZero() || hasPrimaryMappings(idx) {
				t.Fatal("secondary-only snapshot not held after the failed refresh")
			}
			now = now.Add(30 * time.Minute)
			keep(0, false) // inside Keep's retry hour
			primary.Store(goodPrimary)
			now = now.Add(31 * time.Minute)
			keep(1, true)
			keep(0, true)
		})
	}
}
