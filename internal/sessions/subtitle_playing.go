package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// PlayingSubtitleSession identifies an authenticated playback session. It carries
// no media capability, provider secret or mutable source handle.
type PlayingSubtitleSession struct {
	Access                       frontend.SessionAccess
	ID, SourceID, SourceRevision string
	Item                         core.RatingKey
	Options                      core.DecideOptions
	ManualSubtitle               bool
	OnStartTrack                 func(core.StreamInfo)
	// AwaitPublication, when set, must return nil before a startup track is
	// published. A worker begun at Open waits here for StartStream to finish.
	AwaitPublication func(context.Context) error
	requireCurrent   bool
}

// CurrentSubtitleSession revalidates viewer/session policy and gets the current
// selected options. Call it from a worker, never while holding a database fence.
func (b *Broker) CurrentSubtitleSession(ctx context.Context, a frontend.SessionAccess, id string) (PlayingSubtitleSession, error) {
	return b.currentSubtitleSession(ctx, a, id, false, false)
}

// RevalidateSubtitleSession preserves the original worker's admission phase.
func (b *Broker) RevalidateSubtitleSession(ctx context.Context, start PlayingSubtitleSession) (PlayingSubtitleSession, error) {
	return b.currentSubtitleSession(ctx, start.Access, start.ID, start.OnStartTrack != nil, start.requireCurrent)
}

func (b *Broker) currentSubtitleSession(ctx context.Context, a frontend.SessionAccess, id string, atStart, requireCurrent bool) (PlayingSubtitleSession, error) {
	s, v, err := b.access(ctx, a, id)
	if err != nil {
		return PlayingSubtitleSession{}, err
	}
	if v.ID != s.public.ViewerID || !b.currentMediaPolicy(ctx, v, s) {
		return PlayingSubtitleSession{}, core.ErrUnauthorized
	}
	if requireCurrent && !b.isCurrentStartedSource(s) {
		return PlayingSubtitleSession{}, core.ErrSourceChanged
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.UserID != v.ID || ps.Key != s.public.Item || (ps.ViewerState != "playing" && !(atStart && ps.ViewerState == "")) {
		return PlayingSubtitleSession{}, core.ErrSourceChanged
	}
	revision := core.SourceRevision(ps)
	if revision == "" {
		return PlayingSubtitleSession{}, core.ErrSourceChanged
	}
	return PlayingSubtitleSession{Access: frontend.SessionAccess{Viewer: v, Device: s.public.Device, Protocol: s.public.Protocol}, ID: id, SourceID: s.playID, SourceRevision: revision, Item: s.public.Item, Options: s.opts, ManualSubtitle: s.manualSubtitle, requireCurrent: requireCurrent}, nil
}

// isCurrentStartedSource checks a session snapshot against the current owner.
func (b *Broker) isCurrentStartedSource(s *brokerSession) bool {
	return !s.live && !s.queued && !s.outgoing && s.format != "" &&
		b.owners.isCurrent(s.ownerSurface(), s.public.ViewerID, s.clientID, s.public.Item, s.playbackID, s.playID)
}

func (s *brokerSession) matchesMediaSource(handle string, defaultSource bool) bool {
	if defaultSource {
		return s.versionHandle == "" && s.detailSource == ""
	}
	if handle == "" {
		return true
	}
	handle = normalizeVersionHandle(handle)
	return handle != "" && (handle == s.versionHandle || handle == s.detailSource)
}

// enqueueSubtitleWork performs no network or SQL. It runs once per source generation of a broker
// session after accepted playing telemetry; a full worker window defers to the
// next report. Source lifetime fencing belongs to the worker's exact lease.
func (b *Broker) enqueueSubtitleWork(s *brokerSession) {
	b.abandonEarlyStartup(s.public.ID)
	b.startSubtitleWork(s, frontend.SessionAccess{Viewer: &core.Viewer{ID: s.public.ViewerID}, Device: s.public.Device, Protocol: s.public.Protocol}, "", nil, nil)
}

const startupSubtitleWait = 300 * time.Millisecond

// PreferredSubtitleAtStart waits briefly for the shared worker. The worker
// keeps its own session lifetime and quota if the response has to leave first.
// A worker StartPreferredSubtitle began at Open is claimed here: its lookup
// already ran beside StartStream, and it publishes only once this opens its
// gate, after StartStream, under the same checks as a worker started here.
func (b *Broker) PreferredSubtitleAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) (core.StreamInfo, bool) {
	waitStarted := time.Now()
	early := b.takeEarlyStartup(id)
	if ctx.Err() != nil || a.Viewer == nil || a.Device.ID == "" || revision == "" || b.deps.OpenSubtitle == nil {
		b.abortEarlyStartup(early)
		return core.StreamInfo{}, false
	}
	b.mu.Lock()
	live := b.sessions[id]
	var s brokerSession
	if live != nil && !live.live && !live.queued && !live.manualSubtitle && live.format != "" &&
		live.public.ViewerID == a.Viewer.ID && live.public.Device.ID == a.Device.ID && live.public.Protocol == a.Protocol {
		s = *live
	}
	b.mu.Unlock()
	if s.autoSubtitleIdentity == nil {
		b.abortEarlyStartup(early)
		return core.StreamInfo{}, false
	}
	var result chan struct{}
	if early != nil {
		if b.openEarlyStartup(early, &s, revision) {
			early.stopWatching()
			result = early.result
		} else {
			b.abortEarlyStartup(early)
		}
	}
	if track, ok := b.advertiseStartupSubtitle(&s, revision); ok {
		b.logStartupWait(a, waitStarted, result != nil, "track")
		return track, true
	}
	budget := b.deps.StartupSubtitleWait
	if budget <= 0 {
		budget = startupSubtitleWait
	}
	wait, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if result == nil {
		if early != nil {
			// The source or session changed since Open. The early worker
			// published nothing; let it leave the session's worker slot so
			// a worker for the current source can start as it did before.
			select {
			case <-early.result:
			case <-wait.Done():
			}
		}
		result = make(chan struct{}, 1)
		if !b.startSubtitleWork(&s, a, revision, result, nil) {
			// The existing worker may have published after the first check.
			track, ok := b.advertiseStartupSubtitle(&s, revision)
			b.logStartupWait(a, waitStarted, false, startupWaitOutcome(ok))
			return track, ok
		}
		early = nil
	}
	select {
	case <-result:
		if wait.Err() != nil {
			b.logStartupWait(a, waitStarted, early != nil, "timeout")
			return core.StreamInfo{}, false
		}
		track, ok := b.advertiseStartupSubtitle(&s, revision)
		b.logStartupWait(a, waitStarted, early != nil, startupWaitOutcome(ok))
		return track, ok
	case <-wait.Done():
		b.logStartupWait(a, waitStarted, early != nil, "timeout")
		return core.StreamInfo{}, false
	}
}

type startupSubtitle struct {
	revision string
	track    core.StreamInfo
}

func (b *Broker) advertiseStartupSubtitle(s *brokerSession, revision string) (core.StreamInfo, bool) {
	epoch := b.subtitleSourceEpoch(s.playID)
	b.mu.Lock()
	defer b.mu.Unlock()
	live := b.sessions[s.public.ID]
	if live == nil || live.autoSubtitleIdentity != s.autoSubtitleIdentity || live.playID != s.playID || live.manualSubtitle ||
		epoch == 0 || live.subtitleStartEpoch != epoch || live.startupSubtitle == nil || live.startupSubtitle.revision != revision {
		return core.StreamInfo{}, false
	}
	track := copyStream(live.startupSubtitle.track)
	live.startupSubtitleID = track.ExternalURL
	track.ExternalURL = ""
	// Keep any subtitle already burned into the video.
	if !live.decision.BurnSubtitles {
		track.Default = true
		// The client's echo of the answer's default is routine telemetry.
		live.opts.SubtitleStream = track.Index
	}
	return track, true
}

func (b *Broker) subtitleSourceEpoch(playID string) uint64 {
	if source, ok := b.deps.Playback.(interface{ SubtitleSourceEpoch(string) uint64 }); ok {
		return source.SubtitleSourceEpoch(playID)
	}
	return 1
}

// startSubtitleWork admits one worker for the session. A startup worker has a
// result channel; an early one (begun at Open) also holds its publication
// until the wait point, which then records the startup epoch.
func (b *Broker) startSubtitleWork(s *brokerSession, access frontend.SessionAccess, revision string, result chan struct{}, early *earlyStartupSubtitle) bool {
	if b.deps.OnActualPlaying == nil {
		return false
	}
	atStart := result != nil
	epoch := b.subtitleSourceEpoch(s.playID)
	b.mu.Lock()
	current := b.sessions[s.public.ID]
	if b.closed || current == nil || current.autoSubtitleIdentity == nil || current.autoSubtitleIdentity != s.autoSubtitleIdentity || current.playID != s.playID || current.public.StartedAt != s.public.StartedAt || current.autoSubtitleQueued || epoch == 0 || current.autoSubtitleEpoch == epoch || (atStart && current.subtitleStartEpoch == epoch) || b.autoSubtitleRunning >= 2 {
		b.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	current.autoSubtitleQueued = true
	if early != nil {
		early.session, early.epoch, early.cancel = current, epoch, cancel
		current.startupEarly = early
	} else if atStart {
		current.subtitleStartEpoch = epoch
		current.startupSubtitle = nil
	} else {
		current.autoSubtitleEpoch = epoch
	}
	current.autoSubtitleCancel = cancel
	b.autoSubtitleRunning++
	b.autoSubtitleWG.Add(1)
	b.mu.Unlock()
	go func() {
		defer b.autoSubtitleWG.Done()
		if atStart {
			defer close(result)
		}
		defer cancel()
		defer func() {
			b.mu.Lock()
			b.autoSubtitleRunning--
			if live := b.sessions[s.public.ID]; live == current {
				live.autoSubtitleQueued = false
			}
			b.mu.Unlock()
		}()
		if early != nil {
			defer func() {
				if ctx.Err() != nil {
					early.finished(b, "cancelled")
				} else {
					early.finished(b, "no_track")
				}
			}()
		}
		snapshot, err := b.currentSubtitleSession(ctx, access, s.public.ID, atStart, !atStart && revision != "")
		if err == nil && snapshot.SourceID == s.playID && (revision == "" || snapshot.SourceRevision == revision) {
			if atStart {
				snapshot.OnStartTrack = func(track core.StreamInfo) {
					b.mu.Lock()
					if live := b.sessions[s.public.ID]; live == current && live.autoSubtitleIdentity == s.autoSubtitleIdentity && live.playID == s.playID && !live.manualSubtitle {
						live.startupSubtitle = &startupSubtitle{revision: revision, track: copyStream(track)}
					}
					b.mu.Unlock()
					result <- struct{}{}
				}
				if early != nil {
					snapshot.AwaitPublication = early.awaitPublication(b)
				}
			}
			b.deps.OnActualPlaying(ctx, b, snapshot)
		}
	}()
	return true
}
