package availability

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVersionCandidatePageMatchesSingleTitleReads(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	movie := core.Title{Key: core.MovieKey(1)}
	episode := core.Title{Key: core.EpisodeKey(2, 1, 1)}
	missing := core.Title{Key: core.MovieKey(3)}
	outside := core.Title{Key: core.MovieKey(4)}
	policy, now := x.s.policy(), x.now.Unix()
	insert := func(key core.RatingKey, id, source, generation, state, stamp, protocol string, firstSeen, verified int64) {
		t.Helper()
		release := x.release(id)
		release.Protocol = protocol
		payload, err := x.s.encode(release)
		if err != nil {
			t.Fatal(err)
		}
		if id == "bad-payload" {
			payload = "{"
		}
		_, err = x.s.db.ExecContext(ctx, `INSERT INTO availability_releases
			(rating_key,id,source_id,generation,state,policy,protocol,first_seen,last_seen,verified_at,payload,title,name)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,'Film','Film')`,
			key, id, source, generation, state, stamp, protocol, firstSeen, now, verified, payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := range versionCandidateLimit {
		insert(movie.Key, fmt.Sprintf("verified-%02d", i), "f", "one", "verified", policy, core.ProtocolUsenet, 3, now)
	}
	insert(movie.Key, "bad-payload", "f", "one", "verified", policy, core.ProtocolUsenet, 2, now)
	insert(movie.Key, "different-generation", "f", "old", "verified", policy, core.ProtocolUsenet, 1, now)
	insert(movie.Key, "different-policy", "f", "one", "verified", "old", core.ProtocolUsenet, 1, now)
	insert(movie.Key, "unverified", "f", "one", "verified", policy, core.ProtocolUsenet, 1, 0)
	insert(movie.Key, "cached", "f", "one", "observed", policy, core.ProtocolTorrent, 1, 0)
	insert(movie.Key, "wrong-source", "f", "one", "observed", policy, core.ProtocolTorrent, 1, 0)
	insert(movie.Key, "wrong-title", "f", "one", "observed", policy, core.ProtocolTorrent, 1, 0)
	insert(movie.Key, "expired", "f", "one", "observed", policy, core.ProtocolTorrent, 1, 0)
	insert(episode.Key, "probe-copy", "probe", "probe", "verified", policy, core.ProtocolUsenet, 1, now)
	insert(outside.Key, "outside", "probe", "probe", "verified", policy, core.ProtocolUsenet, 1, now)
	for _, ev := range []struct {
		key        core.RatingKey
		id, source string
		expires    int64
	}{
		{movie.Key, "cached", "f", now + 1},
		{movie.Key, "wrong-source", "probe", now + 1},
		{episode.Key, "wrong-title", "f", now + 1},
		{movie.Key, "expired", "f", now},
	} {
		if _, err := x.s.db.ExecContext(ctx, `INSERT INTO catalog_release_evidence
			(rating_key,release_id,source_id,policy,info_hash,cached,cache_until)
			VALUES (?,?,?,?,'cached-hash',1,?)`, ev.key, ev.id, ev.source, policy, ev.expires); err != nil {
			t.Fatal(err)
		}
	}
	wantMovie := x.s.VersionCandidates(ctx, &movie)
	if n := len(wantMovie); n != 23 || wantMovie[0].ID != "cached" || wantMovie[n-1].ID != "verified-21" {
		t.Fatalf("single-title ordering or limit changed: %v", wantMovie)
	}
	wantEpisode := x.s.VersionCandidates(ctx, &episode)
	if len(wantEpisode) != 1 || wantEpisode[0].ID != "probe-copy" {
		t.Fatalf("single-episode candidates: %v", wantEpisode)
	}

	countedCtx, stats := store.WithQueryStats(ctx)
	page := x.s.WithVersionCandidatePage(countedCtx, []core.RatingKey{movie.Key, episode.Key, missing.Key, movie.Key})
	for _, item := range []struct {
		title core.Title
		want  []core.Release
	}{{movie, wantMovie}, {episode, wantEpisode}, {missing, nil}, {movie, wantMovie}} {
		if got := x.s.VersionCandidates(page, &item.title); !reflect.DeepEqual(got, item.want) {
			t.Fatalf("page candidates for %s: got %v, want %v", item.title.Key, got, item.want)
		}
	}
	if stats.Queries() != 1 || stats.Rows() != versionCandidateLimit+1 {
		t.Fatalf("candidate page used %d statements and returned %d raw rows, want one statement and %d rows",
			stats.Queries(), stats.Rows(), versionCandidateLimit+1)
	}
	if got := x.s.VersionCandidates(page, &outside); len(got) != 1 || got[0].ID != "outside" || stats.Queries() != 2 {
		t.Fatalf("outside key should use the single read: %v, %d statements", got, stats.Queries())
	}

	x.now = x.now.Add(time.Second)
	wantAfterExpiry := x.s.VersionCandidates(ctx, &movie)
	if len(wantAfterExpiry) != 23 || wantAfterExpiry[0].ID != "verified-00" || wantAfterExpiry[22].ID != "verified-22" {
		t.Fatalf("single-title read failed to refill after expiry: %v", wantAfterExpiry)
	}
	if got := x.s.VersionCandidates(page, &movie); !reflect.DeepEqual(got, wantAfterExpiry) || stats.Queries() != 3 {
		t.Fatalf("expired candidate should trigger a fresh title read: %v, %d statements", got, stats.Queries())
	}
	if got := x.s.VersionCandidates(page, &episode); !reflect.DeepEqual(got, wantEpisode) || stats.Queries() != 3 {
		t.Fatalf("another title's expiry affected the episode: %v, %d statements", got, stats.Queries())
	}
	x.s.Invalidate(ctx, "probe-copy")
	if got := x.s.VersionCandidates(page, &episode); len(got) != 0 || stats.Queries() != 4 {
		t.Fatalf("invalidated candidates should trigger a fresh title read: %v, %d statements", got, stats.Queries())
	}

	page = x.s.WithVersionCandidatePage(countedCtx, []core.RatingKey{movie.Key, episode.Key})
	x.f.sources[0].Generation = "replacement"
	if got := x.s.VersionCandidates(page, &movie); len(got) != 0 || stats.Queries() != 6 {
		t.Fatalf("changed source generation should trigger a fresh title read: %v, %d statements", got, stats.Queries())
	}

	var pageKeys []core.RatingKey
	pagePolicy := x.s.policy()
	for i := range versionCandidatePageLimit {
		key := core.MovieKey(int64(100 + i))
		id := fmt.Sprintf("page-copy-%02d", i)
		insert(key, id, "probe", "probe", "verified", pagePolicy, core.ProtocolUsenet, 1, now)
		pageKeys = append(pageKeys, key)
	}
	for _, size := range []int{2, versionCandidatePageLimit} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			countedCtx, stats := store.WithQueryStats(t.Context())
			page := x.s.WithVersionCandidatePage(countedCtx, pageKeys[:size])
			for i, key := range pageKeys[:size] {
				got := x.s.VersionCandidates(page, &core.Title{Key: key})
				if len(got) != 1 || got[0].ID != fmt.Sprintf("page-copy-%02d", i) {
					t.Fatalf("candidate at position %d = %v", i, got)
				}
			}
			if stats.Queries() != 1 || stats.Rows() != int64(size) {
				t.Fatalf("%d titles used %d statements and returned %d rows", size, stats.Queries(), stats.Rows())
			}
		})
	}
}
