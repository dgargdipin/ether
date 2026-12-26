package localmedia

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

const (
	playbackRootProbeInterval = 3 * time.Second
	playbackRootProbeTimeout  = 300 * time.Millisecond
)

type playbackRootProbe struct {
	mu   sync.Mutex
	next time.Time
}

func playbackCanProbeRoot(ctx context.Context) bool {
	return (core.ExplicitPlay(ctx) || core.IsPlaybackDelivery(ctx)) &&
		!core.PrerollPreparation(ctx) && !core.IsPlaybackProbe(ctx) && !core.IsBackgroundAnalysis(ctx)
}

func deferArrOpen(ctx context.Context, file File) bool {
	return file.ArrManaged() && !playbackCanProbeRoot(ctx) &&
		(core.IsBackgroundFileProbe(ctx) || core.IsWarmExtras(ctx))
}

func (s *Service) playbackFilePath(ctx context.Context, fileID int64) (string, Root, File, error) {
	full, root, file, err := s.libraryFilePath(ctx, fileID)
	if errors.Is(err, ErrRootOffline) && playbackCanProbeRoot(ctx) && s.reprobePlaybackRoot(ctx, root.ID) {
		return s.libraryFilePath(ctx, fileID)
	}
	return full, root, file, err
}

// RecheckOfflineFileForSearch probes only offline roots with a matching file
// the viewer can play. A successful probe lets the caller retry discovery.
func (s *Service) RecheckOfflineFileForSearch(ctx context.Context, req core.SearchRequest) bool {
	probeCtx, cancel := context.WithTimeout(ctx, playbackRootProbeTimeout)
	defer cancel()
	for _, rootID := range s.offlineRootsForSearch(probeCtx, req) {
		if s.reprobePlaybackRoot(probeCtx, rootID) {
			return true
		}
	}
	return false
}

func (s *Service) reprobePlaybackRoot(ctx context.Context, rootID int64) bool {
	if rootID == 0 || ctx.Err() != nil {
		return false
	}
	value, _ := s.playbackProbes.LoadOrStore(rootID, &playbackRootProbe{})
	probe := value.(*playbackRootProbe)
	if !probe.mu.TryLock() {
		return false
	}
	now := s.now()
	if now.Before(probe.next) {
		probe.mu.Unlock()
		return false
	}
	probe.next = now.Add(playbackRootProbeInterval)

	probeCtx, cancel := context.WithTimeout(ctx, playbackRootProbeTimeout)
	defer cancel()
	done := make(chan bool, 1)
	// Filesystem calls may not observe a context deadline on a remote mount.
	// The waiter can leave while this root's single probe remains in flight.
	go func() {
		online := s.checkPlaybackRoot(probeCtx, rootID)
		probe.mu.Unlock()
		done <- online
	}()
	select {
	case online := <-done:
		if online {
			reqmemo.ForgetPrefix(ctx, fmt.Sprintf("localmedia:online-roots:%p", s.db))
		}
		return online
	case <-probeCtx.Done():
		return false
	}
}

func (s *Service) checkPlaybackRoot(ctx context.Context, rootID int64) bool {
	root, err := s.GetRoot(ctx, rootID)
	if err != nil || root.Online {
		return err == nil
	}
	status, online := scan.ProbeRoot(scan.Root{ID: strconv.FormatInt(rootID, 10), Path: root.Path}, scan.RootRecord{
		Device: root.DeviceID, Network: root.Network, FileCount: max(1, root.FileCount), DirTimesUnreliable: root.DirTimesUnreliable,
	})
	if !online || ctx.Err() != nil {
		return false
	}

	lock := s.rootLock(rootID)
	if !lock.TryLock() {
		return false // The scanner already owns the binding.
	}
	defer lock.Unlock()
	_, err = s.applyRootStatus(ctx, root, scanStatusToLocal(status), false, 0)
	return err == nil
}
