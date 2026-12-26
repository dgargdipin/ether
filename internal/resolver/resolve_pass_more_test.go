package resolver

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type splitRescueIndexer struct {
	*fakeIndexer
	rescue []core.Release
}

func (s *splitRescueIndexer) SearchRescue(context.Context, core.SearchRequest) ([]core.Release, error) {
	return append([]core.Release(nil), s.rescue...), nil
}

// One round checks a bounded number of files. When the lower qualities, or a
// rescue, hit that bound, Play must hear that more remain.
func TestLowerQualityAndRescueReportMoreCandidates(t *testing.T) {
	many := func(name string, n int) (out []core.Release) {
		for i := range n {
			out = append(out, rel(fmt.Sprintf("bad%02d", i), fmt.Sprintf(name, i), int64(4000-i)))
		}
		return out
	}
	top := rel("badtop", "The.Signal.1999.1080p.BluRay.x264-TOP", 9500)
	low := many("The.Signal.1999.480p.DVDRip.x264-G%02d", maxHealthAttempts+8)
	for _, race := range []int{0, 2} {
		for _, tc := range []struct {
			name           string
			search, rescue []core.Release
			more           bool
		}{
			{"lower quality", append([]core.Release{top}, low...), nil, true},
			{"rescue", []core.Release{top}, many("The.Signal.1999.1080p.WEB-DL.x264-G%02d", 4*maxHealthAttempts), true}, // some are checked while the first copy is,
			{"everything checked", append([]core.Release{top}, low[:3]...), nil, false},
		} {
			t.Run(fmt.Sprintf("%s/race %d", tc.name, race), func(t *testing.T) {
				cfg := testCfg()
				cfg.Resolver.HealthRace = race
				ix := &splitRescueIndexer{fakeIndexer: &fakeIndexer{releases: tc.search}, rescue: tc.rescue}
				svc := New(ix, fakeHealth{unhealthy: map[string]bool{"bad": true}}, nil, cfg, Options{})
				defer svc.Close()
				ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
				_, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
				if err == nil || errors.Is(err, core.ErrMoreCandidates) != tc.more {
					t.Fatalf("err = %v, more candidates = %t, want %t", err, errors.Is(err, core.ErrMoreCandidates), tc.more)
				}
			})
		}
	}
}

// The copies of one title: many are dead, some fail in a way that may pass,
// and the only good one lies beyond the first round's limit.
func TestPlayReachesACopyBeyondTheLimit(t *testing.T) {
	for _, tc := range []struct {
		name, preference string
		fault            error
	}{
		{"all dead", "", nil},
		{"some fail temporarily", "", errors.New("connection reset")},
		{"some fail temporarily, Usenet first", PreferUsenet, errors.New("connection reset")},
		{"some are the wrong title", "", core.ErrReleaseIdentity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Resolver.SourcePreference = tc.preference
			pool := []core.Release{rel("badtop", "The.Signal.1999.1080p.BluRay.x264-TOP", 9500)}
			faulty := map[string]bool{}
			for i := range maxHealthAttempts + 4 {
				id := fmt.Sprintf("bad%02d", i)
				if tc.fault != nil && i%4 == 0 {
					id = fmt.Sprintf("fault%02d", i)
					faulty[id] = true
				}
				pool = append(pool, rel(id, fmt.Sprintf("The.Signal.1999.480p.DVDRip.x264-G%02d", i), int64(4000-i)))
			}
			pool = append(pool, rel("good", "The.Signal.1999.480p.DVDRip.x264-ZZZ", 1500))
			ix := &faultIndexer{fakeIndexer: &fakeIndexer{releases: pool}, faulty: faulty, err: tc.fault}
			svc := New(ix, fakeHealth{unhealthy: map[string]bool{"bad": true}}, nil, cfg, Options{})
			defer svc.Close()
			ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
			// Playback runs further passes while more copies remain.
			var previous *core.ValidationContinuation
			for pass := 1; pass <= 8; pass++ {
				res, err := svc.Resolve(core.WithValidationPass(ctx, previous, false), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
				if err == nil {
					if res.Release.ID != "good" {
						t.Fatalf("played %s", res.Release.ID)
					}
					t.Logf("played on pass %d", pass)
					return
				}
				if !errors.Is(err, core.ErrMoreCandidates) {
					t.Fatalf("pass %d gave up: %v", pass, err)
				}
				previous = nil
				errors.As(err, &previous)
			}
			t.Fatal("never reached the good copy")
		})
	}
}

type faultIndexer struct {
	*fakeIndexer
	faulty map[string]bool
	err    error
}

func (f *faultIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if f.faulty[r.ID] {
		return nil, f.err
	}
	return f.fakeIndexer.FetchNZB(ctx, r)
}

// A round that hits the limit must not keep Play from what it can play now,
// nor send it round again to check the same copies.
func TestMoreCandidatesNeedProgressAndYieldToOtherSources(t *testing.T) {
	reset := errors.New("connection reset")
	usenet := func(dead int) (out []core.Release, faulty map[string]bool) {
		out, faulty = []core.Release{rel("badtop", "The.Signal.1999.1080p.BluRay.x264-TOP", 9500)}, map[string]bool{}
		for i := range maxHealthAttempts + 8 {
			id := fmt.Sprintf("fault%02d", i)
			if i < dead {
				id = fmt.Sprintf("bad%02d", i)
			} else {
				faulty[id] = true
			}
			out = append(out, rel(id, fmt.Sprintf("The.Signal.1999.480p.DVDRip.x264-G%02d", i), int64(4400-60*i))) // no reposts of each other
		}
		return out, faulty
	}
	torrent := rel("torrent", "The.Signal.1999.480p.WEB-DL.x264-TTT", 1500)
	torrent.Protocol, torrent.InfoHash = core.ProtocolTorrent, "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct {
		name    string
		dead    int
		torrent bool
		want    string
		more    bool
	}{
		{"every check fails for now, a torrent plays", 0, true, "torrent", false},
		{"one copy is dead, a torrent plays", 1, true, "torrent", false},
		{"every check fails for now, nothing else", 0, false, "", false},
		{"one copy is dead, nothing else", 1, false, "", true},
	} {
		for _, preference := range []string{"", PreferUsenet} {
			for _, race := range []int{0, 2} {
				t.Run(fmt.Sprintf("%s/%s/race %d", tc.name, preference, race), func(t *testing.T) {
					cfg := testCfg()
					cfg.Resolver.SourcePreference, cfg.Resolver.HealthRace = preference, race
					pool, faulty := usenet(tc.dead)
					if tc.torrent {
						pool = append(pool, torrent)
					}
					ix := &faultIndexer{fakeIndexer: &fakeIndexer{releases: pool}, faulty: faulty, err: reset}
					svc := New(ix, fakeHealth{unhealthy: map[string]bool{"bad": true}}, nil, cfg, Options{})
					defer svc.Close()
					svc.SetSourceSignals(positiveHashCache{})
					ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
					res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
					got := ""
					if res != nil {
						got = res.Release.ID
					}
					if got != tc.want || errors.Is(err, core.ErrMoreCandidates) != tc.more {
						t.Fatalf("played %q, err %v; want %q, more candidates %t", got, err, tc.want, tc.more)
					}
				})
			}
		}
	}
}

// Reposts share a row. One behind a row whose leader was checked still counts.
func TestLeftUncheckedSeesRepostsAndProgress(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	reset := errors.New("connection reset")
	slate := func(checked int) (*resolvePass, []candidate) {
		pass := &resolvePass{s: svc, ctx: t.Context()}
		row := func(i int) candidate {
			id := fmt.Sprintf("r%02d", i)
			pass.trace.Candidates = append(pass.trace.Candidates, CandidateTrace{ReleaseID: id, Attempted: i < checked})
			return candidate{rel: rel(id, fmt.Sprintf("The.Signal.1999.480p.DVDRip.x264-Q%02d", i), int64(1000+i)), trace: i}
		}
		var rows []candidate
		for i := range maxHealthAttempts {
			rows = append(rows, row(i))
		}
		rows[len(rows)-1].fallbacks = []candidate{row(maxHealthAttempts)}
		return pass, rows
	}
	pass, rows := slate(maxHealthAttempts)
	if pass.leftUnchecked(rows, reset) {
		t.Fatal("no copy was ruled out, so another round would repeat this one")
	}
	svc.noteFailedHealth("r00")
	if !pass.leftUnchecked(rows, reset) {
		t.Fatal("the unchecked repost was not seen")
	}
	if pass, rows = slate(maxHealthAttempts + 1); pass.leftUnchecked(rows, reset) {
		t.Fatal("everything was checked")
	}
}
