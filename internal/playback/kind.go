package playback

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

var _ core.KindPlayback = (*Manager)(nil)

// kindIdentity names the synthetic release a plugin kind item opens under when
// no concrete candidate release is supplied.
func kindIdentity(in core.KindInput) string {
	if in.SourceID != "" {
		return "kind:" + in.SourceID
	}
	if in.Title != nil {
		return "kind:" + in.Title.Key.String()
	}
	return "kind:item"
}

// PrepareKind opens a non-catalogue plugin item through the same session,
// decision and stream-limit machinery as a catalogue title (spec §15.1). The
// item's bytes come from KindInput.OpenCandidate (or KindInput.Open);
// everything after that — probe, direct-play/remux/transcode decision,
// HLS/DASH output, mid-stream failover across plugin candidates, stream limits
// and session accounting — is the shared pipeline.
func (m *Manager) PrepareKind(ctx context.Context, user *core.User, in core.KindInput, caps core.ClientCaps) (*core.PlaySession, error) {
	return m.prepareKind(ctx, user, in, caps, "")
}

func (m *Manager) PrepareKindVersionSwitch(ctx context.Context, user *core.User, in core.KindInput, caps core.ClientCaps, active string) (*core.PlaySession, error) {
	return m.prepareKind(ctx, user, in, caps, active)
}

func (m *Manager) prepareKind(ctx context.Context, user *core.User, in core.KindInput, caps core.ClientCaps, reuseID string) (*core.PlaySession, error) {
	if user == nil {
		return nil, core.ErrUnauthorized
	}
	if in.Title == nil || (in.Open == nil && in.OpenCandidate == nil) {
		return nil, core.ErrNotAvailable
	}
	prefer := in.PreferSourceID
	if isAutoVersionSelector(prefer) {
		prefer = ""
	}
	exact := in.Exact && prefer != ""
	deferSupersession := in.DeferSupersession
	id := identity{userID: user.ID, clientID: caps.ClientID, key: in.Title.Key, surface: m.playbackSurface(string(caps.Protocol)), staticRead: caps.StaticRead, discNavigation: core.DiscNavigation(ctx), automaticVersion: exact && core.AutomaticVersion(ctx)}
	if deferSupersession {
		id.variant, id.exact = prefer, exact
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("playback: shutting down")
	}
	// Reuse a live session for the same viewer, client, item and selection.
	// If the existing session does not fit the requested version or a newer
	// remembered choice, stop it (for non-deferred callers) and open fresh.
	if s := m.byIdent[id]; s != nil && !s.closed {
		fits := m.sessionFitsSelection(ctx, s, caps, prefer, exact)
		if fits && prefer == "" {
			if g := s.current(); g != nil && !m.rememberedChoiceAllows(s, g.releaseID()) {
				fits = false
			}
		}
		if fits {
			s.setNoVideoTranscode(caps.NoVideoTranscode)
			m.admitForegroundWarmLocked(id)
			s.warmForeground = true
			m.mu.Unlock()
			s.touch(m.now())
			return s.snapshot(m.now()), nil
		}
		evictID := s.id
		m.mu.Unlock()
		m.Stop(evictID)
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errors.New("playback: shutting down")
		}
	}
	fk := flightKey{id: id, reuseID: reuseID, prefer: prefer, exact: exact, deferSupersession: deferSupersession, noVideoTranscode: caps.NoVideoTranscode, clientCopyOnly: core.ClientConversionDisabled(ctx)}
	m.admitForegroundWarmLocked(id)
	f := m.flights[fk]
	if f == nil {
		parent := context.WithoutCancel(ctx)
		wctx, cancel := context.WithTimeout(parent, m.opts.PrepareTimeout)
		wctx, markPlay := core.WithExplicitPlayLatch(wctx)
		kindCopy := in
		kindCopy.PreferSourceID = prefer
		kindCopy.Exact = exact
		kindCopy.DeferSupersession = deferSupersession
		f = &flight{sources: newSourceLifetime(user.ID, string(caps.Protocol), caps.ClientID), done: make(chan struct{}), cancel: cancel, kind: &kindCopy, play: markPlay}
		m.flights[fk] = f
		u := *user
		go m.runFlight(wctx, f, fk, &u, caps)
	}
	if f.play != nil && core.ExplicitPlay(ctx) {
		f.play()
	}
	f.waiters++
	f.playRequest = true
	f.warmForeground = true
	if f.playAt.IsZero() {
		f.playAt = m.now()
	}
	f.noteAttempt(ctx, caps, true, m.now())
	m.mu.Unlock()

	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		if f.reused != nil {
			return f.reused, ctx.Err()
		}
		ps, _, err := m.snapshotForAdmission(ctx, f.sess, caps, time.Now(), 0)
		return ps, err
	case <-ctx.Done():
		m.mu.Lock()
		if f.waiters--; f.waiters == 0 && !f.detached {
			f.noteCancellation(ctx.Err(), m.now())
			m.abandonFlightLocked(fk, f)
		}
		m.mu.Unlock()
		return nil, ctx.Err()
	}
}

// SessionForKind finds the live kind session for a viewer, client and item.
func (m *Manager) SessionForKind(userID int64, clientID string, key core.RatingKey) (*core.PlaySession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// The unscoped adapter owns the default lookup; otherwise require a unique
	// match so a kind key on another surface cannot pick an arbitrary source.
	if s := m.byIdent[identity{userID: userID, clientID: clientID, key: key}]; s != nil && s.isKind() {
		return s.snapshot(m.now()), true
	}
	var match *session
	for _, s := range m.byIdent {
		if s != nil && s.isKind() && s.ident.userID == userID && s.ident.clientID == clientID && s.ident.key == key {
			if match != nil && match != s {
				return nil, false
			}
			match = s
		}
	}
	if match != nil {
		return match.snapshot(m.now()), true
	}
	return nil, false
}

// openKindCandidate opens the next non-excluded candidate of a plugin kind
// session and probes it into a generation.
func (m *Manager) openKindCandidate(ctx context.Context, s *session, exclude []string, fallback func(int64) core.MediaInfo) (*generation, *core.Resolution, error) {
	if !s.isKind() {
		return nil, nil, fmt.Errorf("playback: session %s is not a kind session", s.id)
	}
	ctx = observeUsenetOpen(ctx)
	var (
		src core.MediaSource
		rel core.Release
		err error
	)
	if s.kindOpenCandidate != nil {
		src, rel, err = s.kindOpenCandidate(core.WithSearchClient(ctx, s.ident.clientID), exclude)
	} else {
		defaultID := kindIdentity(core.KindInput{SourceID: s.kindSourceID, Title: s.title})
		if slices.Contains(exclude, defaultID) {
			return nil, nil, core.ErrNotAvailable
		}
		src, err = s.kindOpen(ctx)
		if err == nil && src != nil {
			rel = core.Release{
				ID:       defaultID,
				Name:     displayTitle(s.title),
				Protocol: core.ProtocolHTTP,
				Size:     src.Size(),
				PubDate:  m.now(),
			}
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("playback: open kind source: %w", err)
	}
	if src == nil {
		return nil, nil, errors.New("playback: kind source returned no media")
	}
	if src.Size() <= 0 {
		_ = src.Close()
		return nil, nil, errors.New("playback: kind source is empty")
	}
	if rel.ID == "" {
		if id := src.ReleaseID(); id != "" {
			rel.ID = id
		} else {
			rel.ID = kindIdentity(core.KindInput{SourceID: s.kindSourceID, Title: s.title})
		}
	}
	if slices.Contains(exclude, rel.ID) {
		_ = src.Close()
		return nil, nil, core.ErrNotAvailable
	}
	if rel.Name == "" {
		rel.Name = displayTitle(s.title)
	}
	if rel.Protocol == "" {
		rel.Protocol = core.ProtocolHTTP
	}
	if rel.Size <= 0 {
		rel.Size = src.Size()
	}
	if rel.PubDate.IsZero() {
		rel.PubDate = m.now()
	}
	finish := func(closeErr error) { _ = src.Close() }
	res := &core.Resolution{
		Title:          s.ident.key,
		ResolvedAt:     m.now(),
		HealthVerified: true,
		Release:        rel,
	}
	if m.titleReleaseRejected(ctx, s.ident.key, rel) {
		_ = src.Close()
		return nil, res, core.ErrReleaseRejected
	}
	var cached *probeCache
	if local, ok := src.(interface{ StoredMedia() *core.MediaInfo }); ok {
		if info := local.StoredMedia(); info != nil {
			cached = &probeCache{releaseID: rel.ID, info: *info, points: indexPointsOf(info.Keyframes), pointsSource: info.KeyframesSource, needsAugment: true}
		}
	}
	if cached == nil && rel.GrantedLocalFile() {
		cached = m.externalProbeCache(s.title, rel, src.Size(), "")
	}
	g, err := m.probeGeneration(ctx, s, res, src, finish, fallback, cached)
	if err != nil {
		return nil, res, err
	}
	return g, res, nil
}

// openKindInitial opens a plugin item's initial candidate and probes it into a
// generation.
func (m *Manager) openKindInitial(ctx context.Context, s *session, admit func(*generation) error) (*generation, error) {
	if !s.isKind() {
		return nil, fmt.Errorf("playback: session %s is not a kind session", s.id)
	}
	m.recordTimeline(s, TimelineEvent{
		Kind:    "resolve",
		Level:   "info",
		Message: "Opening plugin stream",
		Detail:  s.kindSourceID,
	})
	fallback := func(size int64) core.MediaInfo {
		info := EstimateInfo(s.title, s.caps, m.selectProfile(s.caps, &s.user, s.ident.key))
		info.Size = size
		return info
	}
	// A copy the resolver already blocked (for example after a mid-stream
	// read failure) is rejected after it opens; retry with it excluded so the
	// next candidate opens, as the offline download path does.
	var (
		g        *generation
		res      *core.Resolution
		err      error
		excluded []string
		limitErr error
	)
	for attempt := 0; attempt < core.MaxVariants && ctx.Err() == nil; attempt++ {
		g, res, err = m.openKindCandidate(ctx, s, excluded, fallback)
		if err == nil {
			err = admit(g)
			if err != nil {
				m.dropGeneration(g)
			}
		}
		if errors.Is(err, core.ErrStreamLimit) {
			limitErr = err
		}
		if err == nil || s.exact || res == nil || !(errors.Is(err, core.ErrReleaseRejected) || errors.Is(err, core.ErrStereoRequiresVersion) || errors.Is(err, core.ErrStreamLimit)) {
			break
		}
		excluded = append(excluded, res.Release.ID)
	}
	if err != nil {
		if limitErr != nil && ctx.Err() == nil && searchExhausted(err) {
			err = limitErr
		}
		if ctx.Err() == nil {
			if errors.Is(err, core.ErrPreparing) {
				m.recordTimeline(s, TimelineEvent{
					Kind:    "candidate",
					Level:   "info",
					Message: "Plugin stream is still preparing",
					Detail:  s.kindSourceID,
				})
			} else if errors.Is(err, core.ErrJobsBusy) {
				m.recordTimeline(s, TimelineEvent{
					Kind:    "candidate",
					Level:   "info",
					Message: "Plugin preparation jobs are all busy",
					Detail:  core.JobsBusyMessage(err),
				})
			} else {
				m.recordTimeline(s, TimelineEvent{
					Kind:    "candidate",
					Level:   "warn",
					Failing: true,
					Message: "Plugin stream failed to open",
					Detail:  OwnerError(err),
				})
			}
		}
		return nil, err
	}
	if g != nil && res != nil {
		message := "Opened plugin stream " + displayTitle(s.title)
		if res.Release.Indexer != "" {
			message = "Resolved " + releaseLabel(res.Release) + " via " + res.Release.Indexer
		}
		m.recordTimeline(s, TimelineEvent{
			Kind:    "candidate",
			Level:   "info",
			Message: message,
			Detail:  timelineOpenedDetail(g.infoSnapshot(), res.Release, g.src.Size()),
		})
	}
	return g, nil
}
