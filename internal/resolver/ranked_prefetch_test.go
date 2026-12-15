package resolver

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type prefetchCall struct {
	id             string
	offset, length int64
	err            error
}

// prefetchHealth is a health checker that is also a range prefetcher and
// probe opener, as the production stream engine is.
type prefetchHealth struct {
	windowHealth
	block bool // Prefetch waits for its context to end
	size  int64
	name  string

	mu    sync.Mutex
	calls []prefetchCall
}

func (h *prefetchHealth) Prefetch(ctx context.Context, releaseID string, _ []byte, offset, length int64) error {
	if h.block {
		<-ctx.Done()
	}
	h.mu.Lock()
	h.calls = append(h.calls, prefetchCall{releaseID, offset, length, ctx.Err()})
	h.mu.Unlock()
	return ctx.Err()
}

func (h *prefetchHealth) OpenForProbe(_ context.Context, releaseID string, _ []byte) (core.MediaSource, error) {
	return probeStub{id: releaseID, name: h.name, size: h.size}, nil
}

func (h *prefetchHealth) recorded() []prefetchCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]prefetchCall(nil), h.calls...)
}

type probeStub struct {
	id, name string
	size     int64
}

func (p probeStub) ReadAt([]byte, int64) (int, error) { return 0, io.EOF }
func (p probeStub) Size() int64                       { return p.size }
func (p probeStub) Name() string                      { return p.name }
func (p probeStub) ReleaseID() string                 { return p.id }
func (p probeStub) Close() error                      { return nil }

func playbackWindowCtx() context.Context {
	return core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
}

func TestRankedWindowPrefetchesHealthyBackupWhileLeadRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The backup joins as a grab hedge after defaultHealthHedgeDelay and
		// is healthy at once; the lead still answers inside its grace.
		lead := defaultHealthHedgeDelay + 300*time.Millisecond
		h := &prefetchHealth{block: true, windowHealth: func(ctx context.Context, id string) (bool, error) {
			if id == "preferred" {
				select {
				case <-time.After(lead):
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			return true, nil
		}}
		s := New(&fakeIndexer{}, h, nil, testCfg(), Options{})
		cs, tr := windowCandidates("preferred", "backup", "unneeded")
		start := time.Now()
		winner, _, err := s.validateCandidates(playbackWindowCtx(), cs, tr, 0)
		if err != nil || winner != 0 || time.Since(start) != lead {
			t.Fatalf("winner=%d err=%v elapsed=%s", winner, err, time.Since(start))
		}
		synctest.Wait()
		s.Close()
		calls := h.recorded()
		if len(calls) != 1 || calls[0].id != "backup" || calls[0].offset != 0 || calls[0].length != readyBackupOpeningBytes {
			t.Fatalf("backup opening not prefetched while the lead ran: %+v", calls)
		}
		if !errors.Is(calls[0].err, context.Canceled) {
			t.Fatalf("losing backup prefetch not cancelled: %v", calls[0].err)
		}
		if tr.Candidates[2].Attempted {
			t.Fatal("extra check launched after healthy backup")
		}
	})
}

func TestRankedWindowWinningBackupPrefetchKeepsMKVTail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 100 << 20
		h := &prefetchHealth{size: size, name: "Movie.2024.1080p.MKV", windowHealth: func(ctx context.Context, id string) (bool, error) {
			if id == "lead" {
				select {
				case <-time.After(10 * time.Second):
					return true, nil
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			return true, nil
		}}
		s := New(&fakeIndexer{}, h, nil, testCfg(), Options{})
		cs, tr := windowCandidates("lead", "backup", "extra")
		start := time.Now()
		winner, _, err := s.validateCandidates(playbackWindowCtx(), cs, tr, 0)
		if winner != 1 || err != nil || time.Since(start) != rankedSourceGrace {
			t.Fatalf("winner=%d err=%v elapsed=%s", winner, err, time.Since(start))
		}
		s.Close()
		want := []prefetchCall{
			{id: "backup", offset: 0, length: readyBackupOpeningBytes},
			{id: "backup", offset: size - readyBackupTailBytes, length: readyBackupTailBytes},
		}
		calls := h.recorded()
		if len(calls) != len(want) {
			t.Fatalf("prefetch calls = %+v, want %+v", calls, want)
		}
		for i := range want {
			if calls[i] != want[i] {
				t.Fatalf("prefetch call %d = %+v, want %+v", i, calls[i], want[i])
			}
		}
	})
}

func TestRankedWindowSkipsBackupPrefetchOutsidePlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &prefetchHealth{windowHealth: func(ctx context.Context, id string) (bool, error) {
			if strings.HasPrefix(id, "preferred") {
				select {
				case <-time.After(defaultHealthHedgeDelay + 300*time.Millisecond):
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			return true, nil
		}}
		s := New(&fakeIndexer{}, h, nil, testCfg(), Options{})
		cs, tr := windowCandidates("preferred", "backup")
		winner, _, err := s.validateCandidates(context.Background(), cs, tr, 0)
		s.Close()
		if err != nil || winner != 0 {
			t.Fatalf("winner=%d err=%v", winner, err)
		}
		if !tr.Candidates[1].Healthy {
			t.Fatal("backup was not checked while the lead ran")
		}
		if calls := h.recorded(); len(calls) != 0 {
			t.Fatalf("background resolve prefetched a backup: %+v", calls)
		}
	})
}
