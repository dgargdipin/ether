package resolver

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

type deferredDescriptorIndexer struct {
	fakeIndexer
	fetches atomic.Int32
}

func (ix *deferredDescriptorIndexer) FetchNZB(_ context.Context, rel core.Release) ([]byte, error) {
	if rel.ID == "torrent" && ix.fetches.Add(1) == 1 {
		return nil, debrid.ErrTorrentDescriptorDeferred
	}
	return []byte("nzb:" + rel.ID), nil
}

func TestAutoSlateRetriesDescriptorOnlyWithoutHealthyBackup(t *testing.T) {
	for _, tc := range []struct {
		name          string
		backupMissing bool
		winner        int
		torrentCalls  int32
	}{
		{"healthy prepared backup", false, 1, 1},
		{"prepared backup is missing articles", true, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ix := &deferredDescriptorIndexer{}
			h := windowHealth(func(_ context.Context, id string) (bool, error) {
				if id == "backup" && tc.backupMissing {
					return false, core.ErrArticleMissing
				}
				return true, nil
			})
			s := New(ix, h, nil, testCfg(), Options{})
			defer s.Close()
			cs, tr := windowCandidates("torrent", "backup")
			cs[0].rel.Protocol = core.ProtocolTorrent
			cs[1].rel.Protocol = core.ProtocolUsenet
			ctx := withEquivalentGrace(t.Context(), time.Time{})
			ctx = context.WithValue(ctx, preparedAutoKey{}, &core.Resolution{
				Release: cs[1].rel, NZB: []byte("nzb:backup"),
			})
			winner, _, err := s.validateAutoSlate(ctx, cs, tr, 1)
			if err != nil || winner != tc.winner || ix.fetches.Load() != tc.torrentCalls {
				t.Fatalf("winner=%d torrent checks=%d err=%v", winner, ix.fetches.Load(), err)
			}
			if !tr.Candidates[winner].HealthChecked || !tr.Candidates[winner].Healthy ||
				tr.Candidates[1].Rejected != tc.backupMissing {
				t.Fatalf("unexpected health results: %+v", tr.Candidates)
			}
		})
	}
}

func TestReadySourceWinsWithinBudget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		score float64
		want  time.Duration
	}{
		{"equal rank", 100, 200 * time.Millisecond},
		{"better preferred score", 90, readySourceBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fallbackFinished := make(chan struct{})
				h := windowHealth(func(ctx context.Context, id string) (bool, error) {
					if id == "unneeded" {
						t.Error("unneeded candidate was checked")
					}
					delay := 200 * time.Millisecond
					if id == "usenet" {
						delay = 7600 * time.Millisecond
					}
					select {
					case <-time.After(delay):
					case <-ctx.Done():
						return false, ctx.Err()
					}
					if id == "usenet" {
						close(fallbackFinished)
						return false, core.ErrArticleMissing
					}
					return true, nil
				})
				s := New(&fakeIndexer{}, h, nil, testCfg(), Options{})
				defer s.Close()
				s.SetSourceSignals(cachedSet{"cached": true})
				ids := []string{"usenet"}
				for range maxHealthAttempts {
					ids = append(ids, "unneeded")
				}
				ids = append(ids, "debrid")
				cs, tr := windowCandidates(ids...)
				peer := len(cs) - 1
				cs[0].rel.Protocol = core.ProtocolUsenet
				cs[peer].rel.Protocol, cs[peer].rel.InfoHash, cs[peer].rel.Score = core.ProtocolTorrent, "cached", tc.score
				start := time.Now()
				winner, _, err := s.validateCandidates(context.Background(), cs, tr, 1)
				if err != nil || winner != peer {
					t.Fatalf("winner=%d err=%v", winner, err)
				}
				if elapsed := time.Since(start); elapsed != tc.want {
					t.Fatalf("decision took %s, want %s", elapsed, tc.want)
				}
				select {
				case <-fallbackFinished:
					t.Fatal("Play waited for fallback sampling")
				default:
				}
				time.Sleep(8 * time.Second)
				synctest.Wait()
				if !s.recentlyFailedHealth("usenet") {
					t.Fatal("background missing articles were not remembered")
				}
				if !tr.Candidates[peer].Healthy {
					t.Fatal("winner was not health verified")
				}
			})
		})
	}
}
