package sessions

import (
	"context"
	"crypto/rand"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/uploadbudget"
)

func validPlexTranscodeID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func (b *Broker) planPlexAdmission(ctx context.Context, req frontend.PlanRequest, admit func(context.Context) (PlanAdmission, error)) (plan frontend.PlayPlan, planErr error) {
	requested := b.deps.Now()
	if !validPlexTranscodeID(req.Intent.ClientSessionID) || req.Device.ID == "" || req.Item == 0 || req.Viewer == nil {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	defer func() { b.reportPlaybackFailure(ctx, "plan", req, nil, planErr, requested) }()
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	viewerCopy := *req.Viewer
	req.Viewer = &viewerCopy
	if req.Caps.ClientID == "" {
		req.Caps.ClientID = req.Device.ID
	}
	confirmed, err := b.confirm(ctx, req.Viewer, req.Caps)
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	req.Viewer = confirmed
	if b.deps.ContentGuideDecision != nil {
		title := &core.Title{Key: req.Item}
		if b.deps.Lookup != nil {
			if found, lookupErr := b.deps.Lookup(ctx, req.Viewer, req.Device, req.Item); lookupErr == nil && found != nil {
				title = found
			}
		}
		if err := b.deps.ContentGuideDecision(ctx, req.Viewer, title); err != nil {
			return frontend.PlayPlan{}, err
		}
	}
	if !b.reservePlan(req.Viewer.ID) {
		req.Caps.Protocol = req.Protocol
		b.recordPlanLimit(ctx, req.Viewer, &core.Title{Key: req.Item}, req.Caps, requested)
		return frontend.PlayPlan{}, core.ErrStreamLimit
	}
	defer b.releasePlanReservation(req.Viewer.ID)
	unlock, err := b.gates.Acquire(ctx, "broker/owner/"+strconv.FormatInt(req.Viewer.ID, 10)+"/"+req.Caps.ClientID)
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	defer unlock()
	admitted, err := admit(ctx)
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	ps := admitted.Source
	if ps == nil || ps.ID == "" || ps.UserID != req.Viewer.ID || ps.Key != req.Item || ps.ClientID != req.Caps.ClientID {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	b.acquirePlanSource(ps.ID, true)
	stored := false
	defer func() {
		if !stored {
			b.releasePlanSource(ps.ID, false)
		}
	}()
	id := rand.Text()
	media := admitted.Media
	if len(media.Streams) == 0 && media.Container == "" {
		media = ps.Info
	}
	caps := req.Caps
	opts := req.Intent.Options
	if admitted.Caps.ClientID != "" {
		caps = admitted.Caps
		opts = admitted.Options
	}
	// A part-only client has not passed through the decision endpoint's
	// policy clamping. Apply the same current ceilings before Decide and
	// storing the plan, so Open does not mistake an omitted limit for a
	// policy violation. Open still rechecks for policy changes.
	b.stampViewerTranscoding(req.Viewer, &caps)
	caps = b.applyRuleLimits(ctx, caps, &opts, req.Viewer, nil)
	limit := b.deps.BitrateLimit(req.Viewer)
	if caps.Remote && b.deps.RemoteBitrateLimit != nil {
		if remote := b.deps.RemoteBitrateLimit(); remote > 0 && (limit == 0 || remote < limit) {
			limit = remote
		}
	}
	budgetCapKbps := caps.UploadBudgetCapKbps
	var uploadReservation *uploadbudget.Reservation
	defer func() {
		if planErr != nil {
			uploadReservation.Release()
		}
	}()
	if caps.Remote {
		existing := limit
		if caps.MaxBitrateKbps > 0 && (existing == 0 || caps.MaxBitrateKbps < existing) {
			existing = caps.MaxBitrateKbps
		}
		if opts.MaxBitrateKbps > 0 && (existing == 0 || opts.MaxBitrateKbps < existing) {
			existing = opts.MaxBitrateKbps
		}
		allowTC := req.Channel != "" || !b.videoOff(caps)
		capKbps, fromBudget, reservation := b.planUploadCap(ctx, ps.ID, caps, allowTC, existing, media.BitrateKbps, true)
		uploadReservation = reservation
		if fromBudget && capKbps > 0 {
			budgetCapKbps = capKbps
			caps.UploadBudgetCapKbps = capKbps
			if limit == 0 || capKbps < limit {
				limit = capKbps
			}
		}
	}
	if limit > 0 {
		if caps.MaxBitrateKbps == 0 || caps.MaxBitrateKbps > limit {
			caps.MaxBitrateKbps = limit
		}
		if opts.MaxBitrateKbps == 0 || opts.MaxBitrateKbps > limit {
			opts.MaxBitrateKbps = limit
		}
	}
	if budgetCapKbps > 0 && b.deps.RecordUploadCap != nil && ps.ID != "" {
		constrained := caps.MaxBitrateKbps == budgetCapKbps && opts.MaxBitrateKbps == budgetCapKbps &&
			(media.BitrateKbps <= 0 || media.BitrateKbps > budgetCapKbps)
		b.deps.RecordUploadCap(ps.ID, budgetCapKbps, constrained)
	}
	protocol := admitted.Protocol
	if protocol == "" {
		protocol = string(req.Protocol)
	}
	preferRemux := admitted.PreferRemux || req.Intent.PreferRemux
	videoOff := req.Channel == "" && b.videoOff(caps)
	if ps.RestartBitrateKbps > 0 && req.Intent.AllowTranscoding != nil && !*req.Intent.AllowTranscoding {
		opts.DisableVideoTranscode = true
	}
	opts.PreferMP4InterleaveRemux = b.deps.Transcoder != nil && prefersMP4InterleaveRemux(ps, opts)
	dec, err := Decide(b.deps.Playback, b.deps.Transcoder, DecisionRequest{
		Session: ps, Caps: caps, Options: opts, PreferRemux: preferRemux,
		Protocol: protocol, RemoteMaxBitrateKbps: admitted.RemoteMaxBitrateKbps,
		NoVideoTranscode: videoOff,
	})
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	admission := versionAdmission{caps: caps, opts: opts}
	recovery := req
	recovery.Caps, recovery.Intent.Options = caps, opts
	// A retry that converts audio and still copies the picture supplies no
	// evidence that the video decoder failed.
	// Apple TV can also decline the original container or Dolby Vision
	// signaling and accept the same video in a different container.
	copyFallback := dec.VideoCopy && (opts.ForceAudioEncode || plexAppleTVClient(string(req.Protocol), caps))
	var retry *startupRetryFailure
	if !copyFallback {
		retry = b.noteClientStartupRetry(recovery, ps, req.Intent.ClientSessionID)
	}
	load := b.startupRecoveryFailures(ctx, &recovery, ps)
	if b.applyStartupRecoveryWith(&recovery, ps, media, directFileDecision(media, opts), retry, load) ||
		b.applyStartupRecoveryWith(&recovery, ps, media, dec, retry, load) {
		dec, err = b.decideProfile(ps, recovery)
		if err != nil {
			return frontend.PlayPlan{}, err
		}
		caps, opts = recovery.Caps, recovery.Intent.Options
	}
	if videoOff && decisionEncodesVideo(dec, media) {
		return frontend.PlayPlan{}, &frontend.NoCompatiblePathError{
			RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "video", Reasons: []string{reasonVideoTranscodingOff}}},
			Cause:         core.ErrVideoTranscodingDisabled,
		}
	}
	if req.Intent.AllowTranscoding != nil && !*req.Intent.AllowTranscoding && decisionEncodes(dec, media) {
		return frontend.PlayPlan{}, &frontend.NoCompatiblePathError{
			RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "conversion", Reasons: []string{outputRejection(dec, media, req.Intent.AllowTranscoding)}}},
		}
	}
	req.Caps = caps
	req.Intent.Options = opts
	req.Intent.PreferRemux = preferRemux
	etag := sourceRevision(ps)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	uploadReservation.Update(plannedUploadDemand(media, dec), "", planLifetime)
	b.plans[id] = brokerPlan{uploadReservation: uploadReservation, versionAdmission: admission, request: req, source: ps, decision: dec, created: b.deps.Now(), etag: etag, external: true}
	stored = true
	b.mu.Unlock()
	return frontend.PlayPlan{ID: id, Media: publicMedia(media), Decision: dec, VideoTranscodingOff: videoOff, ETag: etag}, nil
}

// reusePlexSession updates the broker session already published for a Plex
// client transcode id. The plan lease is consumed when ok is true.
func (b *Broker) reusePlexSession(ctx context.Context, v *core.Viewer, req frontend.OpenRequest, p brokerPlan, ps *core.PlaySession, id string) (frontend.Session, bool, error) {
	b.mu.Lock()
	current := b.sessions[id]
	if current == nil {
		b.mu.Unlock()
		return frontend.Session{}, false, nil
	}
	if current.public.Protocol != req.Protocol {
		b.mu.Unlock()
		return frontend.Session{}, false, core.PlaybackSessionProtocolClash
	}
	if current.public.ViewerID != v.ID {
		b.mu.Unlock()
		return frontend.Session{}, false, core.PlaybackSessionViewerClash
	}
	if current.public.Device.ID != p.request.Device.ID {
		b.mu.Unlock()
		return frontend.Session{}, false, core.PlaybackSessionClientClash
	}
	old := *current
	b.mu.Unlock()

	if core.PlexDecisionHEAD(ctx) {
		return old.public, true, nil
	}

	// A reused transcode ID can identify a different title. Release the old
	// encoder and source before publishing a fresh grant and timeline.
	if old.public.Item != p.request.Item || old.public.Channel != p.request.Channel {
		return frontend.Session{}, false, b.stopLocked(ctx, &old)
	}

	if old.playID != ps.ID {
		if scoped, ok := b.deps.Playback.(core.SurfaceScopedPlayback); ok && !scoped.MarkSurfaceOpened(ps.ID) {
			return frontend.Session{}, false, core.ErrNotAvailable
		}
	}
	old.public.ClientSessionID = p.request.Intent.PlaybackID
	if b.cluster != nil {
		if err := b.cluster.store.putPlayback(ctx, old.public, ps.ID, *v, b.deps.Now(), old.queued); err != nil {
			return frontend.Session{}, false, err
		}
	}

	b.mu.Lock()
	var stop bool
	if old.playID != ps.ID {
		stop = b.releaseSessionSourceLocked(old.playID)
		b.transferPlanSourceLocked(ps.ID)
	}
	stopID := old.playID
	current.uploadReservation.Release()
	current.uploadReservation = p.uploadReservation
	current.uploadReservation.Update(plannedUploadDemand(ps.Info, p.decision), ps.ID, planLifetime)
	current.playID = ps.ID
	playerChanged := current.playbackID != p.request.Intent.PlaybackID
	restarted := stopID != ps.ID || playerChanged || current.decision.Kind != p.decision.Kind
	if playerChanged {
		b.releaseIndependentPlayer(current)
	}
	if stopID != ps.ID || playerChanged || current.sourceETag != p.etag {
		current.startupRetryFailure = nil
	}
	if restarted {
		current.confirmedPlayback = false
	}
	current.playbackID = p.request.Intent.PlaybackID
	current.public.ClientSessionID = current.playbackID
	current.decision = p.decision
	current.versionAdmission = p.versionAdmission
	current.caps = p.request.Caps
	current.opts = p.request.Intent.Options
	current.clientID = p.request.Caps.ClientID
	current.sourceETag = p.etag
	b.bindings.Put(&Binding[frontend.PlayIntent]{ID: id, UserID: v.ID, ClientID: current.clientID, Key: current.public.Item, PlayID: ps.ID, PlaybackID: current.playbackID, Requested: p.request.Intent, Decision: p.decision, Info: ps.Info, Caps: current.caps, Opts: current.opts, UpdatedAt: b.deps.Now()})
	b.owners.BindFor("broker", v.ID, current.clientID, current.public.Item, current.playbackID, ps.ID, true, b.deps.Now())
	pub := current.public
	replacement := *current
	b.mu.Unlock()
	if stopID == ps.ID {
		b.releasePlanSource(ps.ID, p.pinned)
	} else if stop && stopID != "" {
		b.deps.Playback.Stop(stopID)
	}
	if restarted {
		b.retireAbandonedSources(&replacement, b.deps.Now())
	}
	return pub, true, nil
}

// PlexSessionForPlayback resolves the broker session for a Plex timeline.
// A client transcode id wins. Otherwise the playback header selects the
// newest match. An empty header matches only when exactly one session exists.
func (b *Broker) PlexSessionForPlayback(ctx context.Context, a frontend.SessionAccess, item frontend.RatingKey, playbackID, transcodeID string) (string, error) {
	viewer, err := b.viewer(ctx, a.Viewer)
	if err != nil || !b.policy(a.Protocol).ExternalAdmission || a.Device.ID == "" || a.Owner || (item == 0 && transcodeID == "") {
		return "", core.ErrUnauthorized
	}

	var exact, newest string
	var newestAt time.Time
	var count int
	consider := func(s frontend.Session) {
		if s.Protocol != a.Protocol || s.ViewerID != viewer.ID || s.Device.ID != a.Device.ID || (item != 0 && s.Item != item) {
			return
		}
		if transcodeID != "" && s.ID == transcodeID {
			if item != 0 || playbackID == "" || s.ClientSessionID == "" || s.ClientSessionID == playbackID {
				exact = s.ID
			}
			return
		}
		if item == 0 || (playbackID != "" && s.ClientSessionID != playbackID) {
			return
		}
		count++
		if newest == "" || s.StartedAt.After(newestAt) {
			newest, newestAt = s.ID, s.StartedAt
		}
	}
	match := func() string {
		if exact != "" {
			return exact
		}
		if playbackID != "" || count == 1 {
			return newest
		}
		return ""
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return "", core.ErrNotAvailable
	}
	for _, s := range b.sessions {
		pub := s.public
		pub.ClientSessionID = s.playbackID
		consider(pub)
	}
	b.mu.Unlock()
	if id := match(); id != "" {
		if b.cluster == nil {
			return id, nil
		}
		owned, err := b.cluster.store.ownsExternal(ctx, id)
		if err != nil || owned {
			return id, err
		}
	}
	if b.cluster != nil {
		exact, newest, count = "", "", 0
		remote, err := b.cluster.remote(ctx)
		if err != nil {
			return "", err
		}
		for _, r := range remote {
			consider(r.session)
		}
		if id := match(); id != "" {
			return id, nil
		}
	}
	return "", core.ErrNotFound
}

// PlexSessionForSource is the broker session that owns a prepared source for
// this viewer and item. The newest match wins when more than one remains.
func (b *Broker) PlexSessionForSource(ctx context.Context, a frontend.SessionAccess, item frontend.RatingKey, playID string) (string, error) {
	viewer, err := b.viewer(ctx, a.Viewer)
	if err != nil || !b.policy(a.Protocol).ExternalAdmission || a.Device.ID == "" || a.Owner || item == 0 || playID == "" {
		return "", core.ErrUnauthorized
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return "", core.ErrNotAvailable
	}
	newest, newestAt := "", time.Time{}
	for id, s := range b.sessions {
		if !b.viewerSession(s, viewer.ID, a.Device.ID, item) || s.playID != playID {
			continue
		}
		if newest == "" || s.public.StartedAt.After(newestAt) {
			newest, newestAt = id, s.public.StartedAt
		}
	}
	if newest == "" {
		return "", core.ErrNotFound
	}
	return newest, nil
}

// PlexSessionSource is the playback source owned by a published Plex session.
func (b *Broker) PlexSessionSource(id string) (string, bool) {
	if b == nil || id == "" {
		return "", false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[id]
	if s == nil || !b.policy(s.public.Protocol).ExternalAdmission || s.playID == "" {
		return "", false
	}
	return s.playID, true
}

func (b *Broker) viewerSession(s *brokerSession, viewer int64, device string, item core.RatingKey) bool {
	return s != nil && b.policy(s.public.Protocol).ExternalAdmission && s.public.ViewerID == viewer && s.public.Device.ID == device && s.public.Item == item
}

// NotePlexEncoder records that the Plex adapter started ffmpeg under the
// client transcode id, which is also the broker session id.
func (b *Broker) NotePlexEncoder(id string, format frontend.StreamFormat, decision core.Decision, offset time.Duration) {
	if b == nil || !validPlexTranscodeID(id) {
		return
	}
	b.mu.Lock()
	s := b.sessions[id]
	if s == nil || !b.policy(s.public.Protocol).ExternalAdmission {
		b.mu.Unlock()
		return
	}
	s.format = format
	s.streamPosition = offset
	s.decision = decision
	playID := s.playID
	if entry, ok := b.bindings.Get(id); ok {
		entry.Started = true
		entry.Decision = decision
		entry.Offset = offset
		entry.UpdatedAt = b.deps.Now()
		b.bindings.Put(entry)
	}
	b.mu.Unlock()
	b.recordPlaybackDecision(context.Background(), playID, decision)
}

// StopProtocol releases every local session for one mounted surface.
func (b *Broker) StopProtocol(ctx context.Context, protocol frontend.Protocol) error {
	if b == nil || protocol == "" {
		return core.ErrNotAvailable
	}
	b.mu.Lock()
	for id, s := range b.previews {
		if s.public.Protocol == protocol {
			b.retirePreviewLocked(id, s)
		}
	}
	var sessionIDs, planIDs []string
	for id, s := range b.sessions {
		if s.public.Protocol == protocol {
			sessionIDs = append(sessionIDs, id)
		}
	}
	for id, plan := range b.plans {
		if plan.request.Protocol == protocol {
			planIDs = append(planIDs, id)
		}
	}
	b.mu.Unlock()
	var err error
	for _, id := range sessionIDs {
		b.mu.Lock()
		s := b.sessions[id]
		var copy brokerSession
		if s != nil {
			copy = *s
		}
		b.mu.Unlock()
		if s == nil {
			continue
		}
		if stopErr := b.stopLocked(ctx, &copy); stopErr != nil && err == nil {
			err = stopErr
		}
	}
	for _, id := range planIDs {
		b.dropPlexPlan(id)
	}
	return err
}

func (b *Broker) dropPlexPlan(id string) {
	b.mu.Lock()
	plan, ok := b.plans[id]
	if ok {
		delete(b.plans, id)
	}
	b.mu.Unlock()
	if ok {
		plan.uploadReservation.Release()
		if plan.source != nil {
			b.releasePlanSource(plan.source.ID, plan.pinned)
		}
	}
}

// PlanAdmission and its context helpers live in internal/frontend
// (host_sessions_experience.go).
type PlanAdmission = frontend.PlanAdmission

var WithPlanAdmission = frontend.WithPlanAdmission
