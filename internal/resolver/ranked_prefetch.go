package resolver

import (
	"context"
	"path"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// While the ranked window holds a healthy backup behind the lead's grace,
// the backup's opening (and an MKV's tail, where Cues and Tags live) is
// pulled into the segment cache, so a backup that does win starts from
// warm bytes. A backup that loses leaves only cached bytes behind.
const (
	readyBackupOpeningBytes = 4 << 20
	readyBackupTailBytes    = 2 << 20
	readyBackupPrefetchTime = 15 * time.Second
)

// rangePrefetcher is the stream engine's background range warm-up
// (core.Engine.Prefetch), reached through the health checker the resolver
// was built with.
type rangePrefetcher interface {
	Prefetch(ctx context.Context, releaseID string, nzb []byte, offset, length int64) error
}

// prefetchReadyBackup starts a bounded background prefetch of rel's opening
// bytes and returns its cancel, or nil when nothing was started.
func (s *Service) prefetchReadyBackup(rel core.Release, payload []byte) context.CancelFunc {
	pf, ok := s.health.(rangePrefetcher)
	if !ok || rel.ID == "" || len(payload) == 0 || rel.OpensOnDemand() {
		return nil
	}
	s.bgMu.Lock()
	if s.bgClosed {
		s.bgMu.Unlock()
		return nil
	}
	s.bgWG.Add(1)
	s.bgMu.Unlock()
	ctx, cancel := context.WithTimeout(s.bgCtx, readyBackupPrefetchTime)
	ctx = core.WithReadOrigin(ctx, "resolver.ranked_wait", "healthy backup")
	go func() {
		defer s.bgWG.Done()
		defer cancel()
		// From offset 0 a debrid payload also pulls its file's tail.
		if err := pf.Prefetch(ctx, rel.ID, payload, 0, readyBackupOpeningBytes); err != nil || ctx.Err() != nil {
			return
		}
		// A Usenet opening prefetch does not; its plan is built now, so a
		// probe open only reads the main video's name and size.
		opener, ok := s.health.(core.NZBProbeOpener)
		if !ok {
			return
		}
		src, err := opener.OpenForProbe(ctx, rel.ID, payload)
		if err != nil {
			return
		}
		size, name := src.Size(), src.Name()
		_ = src.Close()
		if !strings.EqualFold(path.Ext(name), ".mkv") || size <= readyBackupOpeningBytes+readyBackupTailBytes {
			return
		}
		_ = pf.Prefetch(ctx, rel.ID, payload, size-readyBackupTailBytes, readyBackupTailBytes)
	}()
	return cancel
}
