package resolver

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Stored aliases are shared with Play. Neither ranking entry point
// rechecks an unexpired alias, even after the metadata source changes.
func TestKeepAliasAfterRestart(t *testing.T) {
	for _, mode := range []string{"control-no-alias", "unavailable", "corrected", "conflicting-ids", "expired-after-queued-write"} {
		t.Run(mode, func(t *testing.T) {
			db := store.OpenTest(t)
			now := time.Unix(1_800_000_000, 0)
			clock := &fakeClock{t: now}
			cfg := testCfg()
			title := metadataEpisode()
			req := searchRequestFor(title)
			alias := withParsed(rel("alias", "Los Simpsons - Temporada 7 [HDTV][Cap.703][Castellano]", 1500))

			if mode != "control-no-alias" {
				verifiedIDs := core.IDs{TMDB: 456, IMDB: "tt0096697", TVDB: 71663}
				s1 := New(&fakeIndexer{}, fakeHealth{}, db, cfg, Options{Now: clock.now,
					ReleaseTitleIDs: func(context.Context, core.MediaType, string) (core.IDs, error) {
						return verifiedIDs, nil
					}})
				play := core.WithExplicitPlay(t.Context())
				if mode == "expired-after-queued-write" {
					// Resolve queues foreground bookkeeping. Close drains it before restart.
					play = context.WithValue(play, requestBookkeepingKey{}, true)
				}
				s1.prepareReleaseTitles(play, title, req, []core.Release{alias})
				matched := s1.metadataTitleMatches(alias, req)
				if err := s1.Close(); err != nil {
					t.Fatalf("close Play resolver: %v", err)
				}
				if !matched {
					t.Fatal("setup: Play alias missing from memory")
				}
				key := s1.releaseTitleKey(alias, req)
				var stored core.IDs
				var expires int64
				var movieVerified bool
				if err := db.QueryRowContext(t.Context(), `SELECT tmdb_id, imdb_id, tvdb_id, expires_at, movie_name_verified
					FROM resolver_release_titles WHERE media_type=? AND language=? AND normalized_title=?`,
					string(key.kind), key.language, key.title).Scan(&stored.TMDB, &stored.IMDB, &stored.TVDB, &expires, &movieVerified); err != nil {
					t.Fatalf("read Play alias after close: %v", err)
				}
				if stored != verifiedIDs || expires != now.Add(releaseTitleTTL).Unix() || movieVerified {
					t.Fatalf("stored series alias: IDs %+v, expiry %d, movie verified %t", stored, expires, movieVerified)
				}
			}
			if mode == "expired-after-queued-write" {
				clock.add(releaseTitleTTL)
			} else {
				clock.add(time.Hour)
			}
			if mode == "conflicting-ids" {
				// Matching TMDB alone cannot override a contradictory IMDb ID.
				title.ShowIDs.IMDB = "tt9999999"
			}

			var calls atomic.Int32
			s2 := New(&fakeIndexer{}, fakeHealth{}, db, cfg, Options{Now: clock.now,
				SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil },
				ReleaseTitleIDs: func(context.Context, core.MediaType, string) (core.IDs, error) {
					calls.Add(1)
					if mode == "corrected" {
						return core.IDs{TMDB: 999}, nil
					}
					return core.IDs{}, errors.New("source unavailable")
				}})
			defer s2.Close()
			ctx, cov := core.WithSearchCoverage(core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), core.IndexerPurposeKeep))
			_, reason, err := s2.FeedCandidate(ctx, title, alias)
			idx := s2.SearchEvidenceCandidate(ctx, title, []core.Release{alias})
			wantIndex := -1
			reasonOK := strings.HasPrefix(reason, "title mismatch")
			if mode == "unavailable" || mode == "corrected" {
				wantIndex = 0
				reasonOK = reason == ""
			}
			if err != nil || !reasonOK || idx != wantIndex || cov.MissingEvidence() || calls.Load() != 0 {
				t.Fatalf("reason %q, index %d, err %v, gap %t, calls %d", reason, idx, err, cov.MissingEvidence(), calls.Load())
			}
		})
	}
}
