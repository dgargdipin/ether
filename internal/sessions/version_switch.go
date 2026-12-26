package sessions

import (
	"context"
	"crypto/rand"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const (
	// versionSwitchWait bounds how long an in-session version switch waits
	// for the target source to open before refusing with ErrPreparing so the
	// current stream continues uninterrupted.
	versionSwitchWait       = 4 * time.Second
	versionSwitchFastWait   = 250 * time.Millisecond
	versionSwitchRetryAfter = 5 * time.Second
	versionSwitchRetireWait = 500 * time.Millisecond
)

var _ frontend.VersionSwitcher = (*Broker)(nil)

// SwitchVersion swaps the underlying media source of an active VOD session to
// another offered version at position, keeping the same session ID.
//
// If the target needs more than the caller's preparation budget, the active
// session keeps playing while the source opens for a later retry.
func (b *Broker) SwitchVersion(ctx context.Context, a frontend.SessionAccess, sessionID, versionHandle string, position time.Duration) (_ frontend.PlayPlan, switchErr error) {
	if versionHandle == "" || position < 0 || b.deps.DB == nil {
		return frontend.PlayPlan{}, core.ErrNotFound
	}
	s, _, err := b.access(ctx, a, sessionID)
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	if s.live || s.restored || s.public.Item == 0 || (b.isKindKey(s.public.Item) && b.deps.KindSource == nil) {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	isPlugin := b.isKindKey(s.public.Item)
	unlock, err := b.gates.Acquire(ctx, ownerGateKey(s.public.ViewerID, s.clientID))
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	defer unlock()
	s, viewer, err := b.access(ctx, a, sessionID)
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	if viewer.ID != s.public.ViewerID {
		viewer, err = b.deps.ActiveViewer(ctx, s.public.ViewerID)
	}
	if err != nil || !b.currentMediaPolicy(ctx, viewer, s) {
		return frontend.PlayPlan{}, core.ErrUnauthorized
	}
	if s.live || s.restored {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	conversionForbidden := s.allowTranscoding != nil && !*s.allowTranscoding
	if conversionForbidden {
		ctx = core.WithClientConversionDisabled(ctx)
		defer func() { switchErr = frontend.WithoutPlaybackConversion(switchErr) }()
	}
	caps := s.versionAdmission.caps
	b.stampViewerTranscoding(viewer, &caps)
	viewer, err = b.confirm(ctx, viewer, caps)
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	var title *core.Title
	if isPlugin {
		if in, ierr := b.deps.KindSource(core.WithLiveApp(ctx, string(s.public.Protocol)), viewer, s.public.Item); ierr == nil && in != nil && in.Title != nil && in.Title.Key == s.public.Item {
			title = in.Title
		} else {
			return frontend.PlayPlan{}, core.ErrNotFound
		}
	} else {
		title, err = b.deps.Lookup(core.WithLiveApp(ctx, string(s.public.Protocol)), viewer, s.public.Device, s.public.Item)
		if err != nil {
			return frontend.PlayPlan{}, err
		}
	}
	if title == nil || title.Key != s.public.Item || b.titleUnreleased(ctx, title) {
		return frontend.PlayPlan{}, core.ErrNotFound
	}
	if title.Type == core.TypeShow || title.Type == core.TypeSeason {
		return frontend.PlayPlan{}, core.ErrNotFound
	}

	h := b.versionHandles(s.public.Protocol)
	scope := frontend.VersionScope{Viewer: viewer, Device: s.public.Device, Protocol: s.public.Protocol, Caps: caps}
	item, targetSelector, err := h.resolveItemVersion(ctx, scope, s.public.Item, versionHandle, false)
	if errors.Is(err, core.ErrNotFound) {
		if parent, _, lerr := h.lookupRow(ctx, scope, versionHandle); lerr == nil && parent == s.public.Item {
			return frontend.PlayPlan{}, core.ErrVersionUnavailable
		}
	}
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	if item != s.public.Item || targetSelector == "" {
		return frontend.PlayPlan{}, core.ErrNotFound
	}

	var chosen *core.ReleaseVariant
	if isPlugin {
		if b.deps.KindVersions != nil {
			vctx := core.WithKindStereoPolicy(core.WithLiveApp(ctx, string(s.public.Protocol)), core.KindStereoPolicy{Client: caps})
			if variants, verr := b.deps.KindVersions(vctx, viewer, s.public.Item); verr == nil {
				for j := range variants {
					if variants[j].ID == targetSelector || variants[j].Release.ID == targetSelector {
						chosen = &variants[j]
						break
					}
				}
			}
		}
	} else if b.deps.Variants != nil {
		if variants, verr := b.deps.Variants(ctx, viewer, title, caps); verr == nil {
			for j := range variants {
				if variants[j].ID == targetSelector || variants[j].Release.ID == targetSelector {
					chosen = &variants[j]
					break
				}
			}
		}
	}
	selector := targetSelector
	offered := b.shownVersionOffer(s.public.Protocol, viewer.ID, s.public.Device.ID, normalizeVersionHandle(versionHandle))
	// A recorded cold slot names discovery. Keep its flight keyed to the
	// slot even if a subsequent menu now has a concrete release for it.
	if offered.ID == "" || offered.Release.ID != "" || !core.IsExplicitVersionSlotSelector(selector) {
		offered = versionDeliveryFacts(chosen, offered)
	}
	isAuto := core.IsAutoVersionSelector(selector)
	exact := !isAuto
	targetSelector = core.ExactVersionRelease(selector, offered)
	if exact && targetSelector == "" {
		targetSelector = selector
	}

	entry, ok := b.bindings.Get(sessionID)
	if !ok {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	opts := s.versionAdmission.opts
	opts.AudioStream, opts.SubtitleStream = -1, -1
	planReq := frontend.PlanRequest{
		Protocol:          s.public.Protocol,
		Viewer:            viewer,
		Device:            s.public.Device,
		Item:              s.public.Item,
		Caps:              caps,
		VelaClientOpening: s.public.Protocol == "vela" && opts.DirectStream,
		Intent: frontend.PlayIntent{
			Options:          opts,
			Position:         position,
			AllowTranscoding: s.allowTranscoding,
			DeclaredCaps:     true,
			ExactVersion:     !isAuto,
			OriginalPlayback: entry.Requested.OriginalPlayback,
		},
	}
	if !core.IsAutoVersionSelector(targetSelector) {
		clearSDRViewport(&planReq.Intent.Options)
		if _, err := b.checkReplacementVersionDelivery(planReq, offered, s.clientCap, sessionID); err != nil {
			return frontend.PlayPlan{}, err
		}
	}
	if !isPlugin && isAuto && !entry.Requested.AudioSet && !s.manualSubtitle {
		ctx = b.withSourceDecision(ctx, planReq, title)
	}
	originalCopy := conversionForbidden && planReq.Protocol == "vela" && opts.DirectPlay && planReq.Intent.OriginalPlayback.Valid()
	if originalCopy {
		ctx = b.withOriginalSource(ctx, planReq, title)
	}

	var previous *core.PlaySession
	var existed bool
	var ps *core.PlaySession
	if isPlugin {
		kp, ok := b.deps.Playback.(core.KindPlayback)
		if !ok {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		if scoped, ok := b.deps.Playback.(core.SurfaceScopedPlayback); ok {
			previous, existed = scoped.SessionForSurface(string(s.public.Protocol), viewer.ID, caps.ClientID, s.public.Item, targetSelector, exact)
		} else {
			previous, existed = kp.SessionForKind(viewer.ID, caps.ClientID, s.public.Item)
		}
		in, ierr := b.deps.KindSource(core.WithLiveApp(ctx, string(s.public.Protocol)), viewer, s.public.Item)
		if ierr != nil || in == nil {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		if targetSelector != "" && targetSelector != core.KindAutoVersionID {
			in.PreferSourceID = targetSelector
		}
		in.Exact = exact
		in.DeferSupersession = true
		if switcher, ok := kp.(interface {
			PrepareKindVersionSwitch(context.Context, *core.User, core.KindInput, core.ClientCaps, string) (*core.PlaySession, error)
		}); ok {
			ps, err = switcher.PrepareKindVersionSwitch(ctx, viewer, *in, caps, s.playID)
		} else {
			ps, err = kp.PrepareKind(ctx, viewer, *in, caps)
		}
	} else {
		playback, ok := b.deps.Playback.(core.SurfaceScopedPlayback)
		if !ok {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		previous, existed = playback.SessionForSurface(string(s.public.Protocol), viewer.ID, caps.ClientID, s.public.Item, targetSelector, exact)
		wait := versionSwitchWait
		if a.Protocol == "vela" || offered.Availability == core.VersionFetch && offered.Release.Protocol == core.ProtocolTorrent {
			wait = versionSwitchFastWait
		}
		open := func(openCtx context.Context, target string) (*core.PlaySession, error) {
			if switcher, ok := playback.(interface {
				PrepareVersionSwitch(context.Context, time.Duration, *core.User, core.RatingKey, core.ClientCaps, string, bool, string) (*core.PlaySession, error)
			}); ok {
				return switcher.PrepareVersionSwitch(openCtx, wait, viewer, s.public.Item, caps, target, exact, s.playID)
			}
			if within, ok := playback.(core.PlaybackPrepareWithin); ok {
				return within.PrepareWithin(openCtx, wait, viewer, s.public.Item, caps, target, exact)
			}
			if offered.Availability == core.VersionFetch {
				return nil, core.ErrVersionUnavailable
			}
			return playback.PrepareSurface(openCtx, viewer, s.public.Item, caps, target, exact)
		}
		openCtx := ctx
		if exact {
			ctx = core.WithExplicitPlay(ctx)
			openCtx = b.exactVersionContext(ctx, s.public.Item, targetSelector, offered)
			if slot := pickedSlotFor(targetSelector, chosen, offered); slot != "" {
				openCtx = core.WithPickedVersionSlot(openCtx, targetSelector, slot)
			}
		}
		if exact && !originalCopy && chosen != nil && chosen.Availability == core.VersionUnavailable && chosen.Release.Protocol != core.ProtocolTorrent &&
			core.VersionSlotLanguage(targetSelector) == "" &&
			(chosen.Release.ID == targetSelector || chosen.ID == targetSelector) {
			err = &core.PickedVersionError{}
		} else {
			ps, err = open(openCtx, targetSelector)
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, core.ErrPreparing), errors.Is(err, core.ErrPrepareSlow):
			return frontend.PlayPlan{}, err
		case errors.Is(err, core.ErrDownloadQueued):
			return frontend.PlayPlan{}, &core.PreparingError{RetryAfter: versionSwitchRetryAfter, Err: err}
		case errors.Is(err, core.ErrVideoTranscodingDisabled):
			return frontend.PlayPlan{}, &frontend.NoCompatiblePathError{
				RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "video", Reasons: []string{reasonVideoTranscodingOff}}},
				Cause:         err,
			}
		case errors.As(err, new(*core.RequiredAudioLanguageError)):
			return frontend.PlayPlan{}, err
		default:
			return frontend.PlayPlan{}, exactVersionOpenError(err)
		}
	}
	if ps == nil {
		return frontend.PlayPlan{}, core.ErrVersionUnavailable
	}
	if exact && !ps.Resolution.AcceptsVersion(targetSelector) {
		if !existed || previous == nil || previous.ID != ps.ID {
			if ps.ID != s.playID {
				b.deps.Playback.Stop(ps.ID)
			}
		}
		return frontend.PlayPlan{}, &core.PickedVersionError{}
	}

	sameSource := ps.ID == s.playID
	existed = existed && previous != nil && previous.ID == ps.ID
	if !sameSource {
		b.acquirePlanSource(ps.ID, !existed || ps.PreparedOnly)
	}
	committed := false
	pinned := false
	defer func() {
		if committed {
			return
		}
		if !sameSource {
			b.releasePlanSource(ps.ID, pinned)
		} else if pinned {
			if pins, ok := b.deps.Playback.(core.PlaybackRevisionPin); ok {
				pins.UnpinSourceRevision(ps.ID)
			}
		}
	}()

	// Capture the revision used to map and admit the tracks.
	etag := sourceRevision(ps)
	if sameSource && s.sourcePinned && (etag == "" || etag != s.sourceETag) {
		return frontend.PlayPlan{}, frontend.ErrSourceGone
	}
	if planReq.Protocol == "vela" && ps.Info.Estimated {
		return frontend.PlayPlan{}, frontend.ErrTrackSourceUnavailable
	}
	before := ps
	if !sameSource {
		before, _ = b.deps.Playback.Session(s.playID)
	}
	manualSubtitle := false
	if before != nil {
		manualSubtitle = carryVersionTracks(s, before.Info, ps.Info, sameSource, &planReq.Intent)
	}
	// Switching to a per-language version defaults to its language's
	// track instead of the track carried from the previous version:
	// choosing the version is the viewer's newest audio choice.
	{
		chosenID, fulfilled := offered.ID, ""
		if ps.Resolution != nil {
			fulfilled = ps.Resolution.VersionSelector
		}
		carried := planReq.Intent.AudioSet
		planReq.Intent.AudioSet = false
		if !applyLanguageSlotAudio(&planReq.Intent, ps.Info, fulfilled, chosenID, selector, targetSelector) {
			planReq.Intent.AudioSet = carried
			if fallback := ps.AudioFallback; fallback != nil && fallback.Audio >= 0 && ps.Resolution != nil &&
				ps.Resolution.AudioFallbackVersion == targetSelector {
				planReq.Intent.Options.AudioStream = fallback.Audio
				planReq.Intent.AudioSet = true
			}
		}
	}
	if b.deps.SelectScopedTracks != nil || b.deps.SelectTracks != nil {
		var selected core.DecideOptions
		var terr error
		if b.deps.SelectScopedTracks != nil {
			selected, terr = b.deps.SelectScopedTracks(ctx, viewer, s.public.Device, title, ps.Info, planReq.Intent.Options, planReq.Intent.AudioSet, planReq.Intent.SubtitleSet)
		} else {
			selected, terr = b.deps.SelectTracks(ctx, viewer, title, ps.Info, planReq.Intent.Options, planReq.Intent.AudioSet, planReq.Intent.SubtitleSet)
		}
		if terr != nil {
			return frontend.PlayPlan{}, terr
		}
		planReq.Intent.Options = selected
	}
	// A carried rule choice can still be dropped by normal admission.
	planReq.Intent.SubtitleSet = manualSubtitle
	sourceChosenAt := b.deps.Now()
	b.clearRememberedSDRViewport(ctx, &planReq.Intent.Options, ps.Resolution, title, viewer.ID)
	dec, originalChoice, err := b.admitWithClientCap(ps, &planReq, s.clientCap, func(source *core.PlaySession, req *frontend.PlanRequest) (core.Decision, error) {
		return b.admitPlanReplacement(source, req, sessionID)
	})
	decisionAt := b.deps.Now()
	if err != nil {
		if planReq.Protocol == "vela" && !isAuto {
			if refusal := versionIneligibility(err); refusal != nil {
				return frontend.PlayPlan{}, refusal
			}
		}
		return frontend.PlayPlan{}, err
	}
	if dec.Reason == "original_runtime" && etag == "" {
		return frontend.PlayPlan{}, frontend.ErrTrackSourceUnavailable
	}
	relID := ps.SourceReleaseID()
	normHandle := normalizeVersionHandle(versionHandle)
	// Preparing Auto after an explicit selection can open another playback
	// ID for the very same file. Compare the active source and admitted
	// delivery before transferring ownership or retiring the encoder.
	if before != nil && relID != "" && before.SourceReleaseID() == relID &&
		(sameSource || (etag != "" && etag == sourceRevision(before))) &&
		before.SegmentStart == ps.SegmentStart &&
		s.format != "" && !s.originalFailure && !s.originalReplaced && sameVersionDelivery(s.decision, dec) &&
		s.opts.SubtitleStream == planReq.Intent.Options.SubtitleStream && b.versionDeliveryActive(s) {
		current, ok := b.deps.Playback.Session(s.playID)
		if !ok || current.SourceReleaseID() != relID || sourceRevision(current) != etag {
			return frontend.PlayPlan{}, frontend.ErrSourceGone
		}
		b.mu.Lock()
		live := b.sessions[sessionID]
		if live == nil {
			b.mu.Unlock()
			return frontend.PlayPlan{}, core.ErrNotFound
		}
		live.versionHandle, live.exactRelease, live.autoRelease = normHandle, relID, isAuto
		b.mu.Unlock()
		entry.Requested.ExactVersion = exact
		b.bindings.Put(entry)
		binding := core.SourceBindingExplicit
		if isAuto {
			binding = core.SourceBindingAuto
		}
		if binder, ok := b.deps.Playback.(interface {
			SetVersionSwitchBinding(string, core.SourceBinding)
		}); ok {
			binder.SetVersionSwitchBinding(s.playID, binding)
		} else if binder, ok := b.deps.Playback.(core.SourceBinder); ok {
			binder.BindSource(s.playID, binding)
		}
		var autoReason core.AutoSelectionReason
		if isAuto {
			autoReason = admittedAutoReason(ps.Resolution)
		}
		return frontend.PlayPlan{
			DeliveryUnchanged: true,
			ID:                sessionID, Media: publicMedia(current.Info), Decision: s.decision, ETag: etag,
			VersionHandle: normHandle, ReleaseID: relID, ReleaseName: frontend.PlayingReleaseName(current), SourceOrigin: frontend.PlayingSourceOrigin(current),
			AutoSelectionReason: autoReason,
		}, nil
	}
	if sameSource && s.sourcePinned {
		current, ok := b.deps.Playback.Session(ps.ID)
		if !ok || sourceRevision(current) != etag {
			return frontend.PlayPlan{}, frontend.ErrSourceGone
		}
	} else {
		var pinErr error
		planReq.ExpectedSourceETag = etag
		ps, pinned, pinErr = b.pinOriginalRuntime(ctx, &planReq, ps, dec, pinned)
		if pinErr != nil {
			return frontend.PlayPlan{}, pinErr
		}
	}

	if !sameSource {
		if capacity, ok := b.deps.Playback.(interface {
			ReserveVersionSwitch(context.Context, string, string) (func(), error)
		}); ok {
			release, err := capacity.ReserveVersionSwitch(ctx, ps.ID, s.playID)
			if err != nil {
				return frontend.PlayPlan{}, err
			}
			defer release()
		}
	}
	if err := b.retireVersionDelivery(ctx, s); err != nil {
		return frontend.PlayPlan{}, err
	}
	if !sameSource {
		if scoped, ok := b.deps.Playback.(core.SurfaceScopedPlayback); !ok || !scoped.MarkSurfaceOpened(ps.ID) {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		if binding, ok := b.deps.Playback.(interface {
			BindClientSession(context.Context, string, string) error
		}); ok {
			if err := binding.BindClientSession(ctx, sessionID, ps.ID); err != nil {
				return frontend.PlayPlan{}, err
			}
		}
	}

	b.mu.Lock()
	live := b.sessions[sessionID]
	if live == nil {
		b.mu.Unlock()
		return frontend.PlayPlan{}, core.ErrNotFound
	}
	oldPlayID := live.playID
	oldReads := slices.Clone(live.servingReads)
	oldPinned := live.sourcePinned
	oldHold := live.trickplay
	stopOld := false
	if !sameSource {
		live.startupRetryFailure = nil
		b.transferPlanSourceLocked(ps.ID)
		stopOld = b.releaseSessionSourceLocked(oldPlayID)
		live.trickplay = nil
		live.originalSubstituted = false
	}
	// Cached encoder URLs must not resolve to the replacement's segments.
	// Original file grants also carry the identity of a pinned source.
	if s.format == frontend.StreamHLS || s.format == frontend.StreamDASH || s.format == frontend.StreamHTTP ||
		(!sameSource && (oldPinned || s.originalReplaced)) {
		live.grant = rand.Text()
		live.public.MediaPath = "/sessions/media/" + sessionID + "/" + live.grant + "/file"
	}
	live.format = ""
	live.qualityCapped = false
	live.originalFailure, live.originalReplaced, live.originalAwaitingProgress = false, false, false
	live.originalPosition, live.originalAudio, live.originalSubtitle = nil, nil, nil
	live.originalResumeAt = 0
	live.playID = ps.ID
	live.caps = planReq.Caps
	live.opts = planReq.Intent.Options
	live.manualSubtitle = planReq.Intent.SubtitleSet
	live.decision = dec
	live.versionHandle = normHandle
	live.detailSource = ""
	live.exactRelease = relID
	live.autoRelease = isAuto
	if !sameSource || pinned {
		live.sourcePinned = pinned
	}
	live.sourceETag = etag
	live.streamPosition = position
	media := publicMedia(ps.Info)
	live.public.Media = &media
	live.public.PlayMethod = playMethod(dec.Kind)
	committed = true
	b.mu.Unlock()
	// Interrupt readers that arrived while retirement was in progress,
	// before another request can start delivery under this session ID.
	interruptMediaReads(oldReads)

	if exact {
		if binder, ok := b.deps.Playback.(core.SourceBinder); ok {
			binder.BindSource(ps.ID, core.SourceBindingExplicit)
		}
	}

	planReq.Intent.AudioSet = planReq.Intent.AudioSet && entry.Requested.AudioSet
	entry.PlayID, entry.Requested, entry.Decision, entry.Info = ps.ID, planReq.Intent, dec, ps.Info
	entry.Caps, entry.Opts, entry.Offset, entry.Started, entry.UpdatedAt = planReq.Caps, planReq.Intent.Options, position, false, b.deps.Now()
	b.bindings.Put(entry)
	if !sameSource {
		b.owners.BindFor(s.ownerSurface(), viewer.ID, s.clientID, s.public.Item, s.playbackID, ps.ID, true, b.deps.Now())
		if oldHold != nil {
			oldHold.Close(true)
		}
		if oldPinned && oldPlayID != ps.ID {
			if pins, ok := b.deps.Playback.(core.PlaybackRevisionPin); ok {
				pins.UnpinSourceRevision(oldPlayID)
			}
		}
		if stopOld && oldPlayID != "" && oldPlayID != ps.ID {
			b.retireVersionSource(oldPlayID)
		}
	}
	if noter, ok := b.deps.Playback.(interface{ NoteStartPosition(string, time.Duration) }); ok {
		noter.NoteStartPosition(ps.ID, position)
	}

	direct, remux, transcoding := b.planAlternatives(ps, planReq)
	hls, hlsContainer, hlsEncode := b.hlsPlanDelivery(ps, planReq, dec)
	httpOK, httpContainer := b.httpPlanOutput(ps, planReq, dec)
	var autoReason core.AutoSelectionReason
	if a.Protocol == "vela" && !pinned && ps.Resolution != nil && (isAuto || ps.Resolution.AutoSelectionReason == core.AutoSourceBelow4K) {
		autoReason = admittedAutoReason(ps.Resolution)
	}
	return frontend.PlayPlan{
		AutoSelectionReason:   autoReason,
		SourceChosenAt:        sourceChosenAt,
		DecisionAt:            decisionAt,
		ID:                    sessionID,
		Media:                 media,
		Decision:              dec,
		SelectedSubtitle:      sideSubtitleStream(ps, planReq, dec),
		DirectPlay:            direct,
		DirectStream:          remux,
		Transcoding:           transcoding,
		VideoTranscodingOff:   b.videoOff(planReq.Caps),
		HLS:                   hls,
		HLSContainer:          hlsContainer,
		HLSEncodesVideo:       hlsEncode,
		HTTP:                  httpOK,
		HTTPContainer:         httpContainer,
		ETag:                  etag,
		VersionHandle:         normHandle,
		ReleaseID:             relID,
		ReleaseName:           frontend.PlayingReleaseName(ps),
		SourceOrigin:          frontend.PlayingSourceOrigin(ps),
		OriginalOverClientCap: originalChoice,
	}, nil
}

func (b *Broker) versionDeliveryActive(s *brokerSession) bool {
	if s.format == frontend.StreamDirect {
		return true
	}
	encoder, ok := b.transcodeSession(s.public.ID)
	return ok && encoder != nil
}

func sameVersionDelivery(a, b core.Decision) bool {
	if (a.Reason == "original_runtime") != (b.Reason == "original_runtime") || !slices.Equal(a.AudioFilters, b.AudioFilters) {
		return false
	}
	a.Reason, a.ReasonCode, a.AudioFilters = "", "", nil
	b.Reason, b.ReasonCode, b.AudioFilters = "", "", nil
	return reflect.DeepEqual(a, b)
}

func (b *Broker) retireVersionDelivery(ctx context.Context, s *brokerSession) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, versionSwitchRetireWait)
	defer cancel()
	if s.format == frontend.StreamHLS || s.format == frontend.StreamDASH || s.format == frontend.StreamHTTP {
		b.mu.Lock()
		var reads []*core.ReadRetirement
		if live := b.sessions[s.public.ID]; live != nil {
			reads = slices.Clone(live.servingReads)
		}
		b.mu.Unlock()
		// Finished segments can hold encoder work until the socket write
		// returns. Cancel those responses before waiting on the lifetime.
		interruptMediaReads(reads)
	}
	if err := b.retireAudioWith(wait, s, b.retireVersionEncoder); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return core.ErrEncoderPending
		}
		return err
	}
	return b.retireVersionPrimary(wait, s.public.ID)
}

type versionEncoderRetirer interface {
	RetireForVersionSwitch(context.Context, string) error
}

func (b *Broker) retireVersionPrimary(ctx context.Context, id string) error {
	if remote, ok := b.deps.DistributedHLS.(versionEncoderRetirer); ok && ownsDistributed(b.deps.DistributedHLS, id) {
		if err := remote.RetireForVersionSwitch(ctx, id); err != nil {
			return err
		}
		// Server-only decision transcoders delegate Stop to this same runtime.
		if local, ok := b.deps.Transcoder.(versionEncoderRetirer); ok {
			return local.RetireForVersionSwitch(ctx, id)
		}
		return nil
	}
	if remote := b.deps.DistributedHLS; ownsDistributed(remote, id) {
		// The coordinator seals delivery with its own bounded control call.
		remote.Stop(id)
	}
	return b.retireVersionEncoder(ctx, id)
}

func (b *Broker) retireVersionEncoder(ctx context.Context, id string) error {
	if b.deps.Transcoder == nil {
		return nil
	}
	if encoder, ok := b.deps.Transcoder.(versionEncoderRetirer); ok {
		return encoder.RetireForVersionSwitch(ctx, id)
	}
	b.deps.Transcoder.Stop(id)
	return ctx.Err()
}

func (b *Broker) retireVersionSource(id string) {
	if owned, ok := b.deps.Playback.(core.OwnedSourcePlayback); ok {
		if life, ok := owned.SourceRetirement(id); ok && owned.RetireSource(id, life) == nil {
			return
		}
	}
	b.deps.Playback.Stop(id)
}

// carryVersionTracks translates selections through track metadata. Stream
// indices only identify tracks within a single source.
func carryVersionTracks(s *brokerSession, before, next core.MediaInfo, sameSource bool, intent *frontend.PlayIntent) bool {
	subtitleSet := s.manualSubtitle
	audio, subtitle := s.decision.AudioStream, s.opts.SubtitleStream
	if s.originalAudio != nil && validObservedTrack(before, "audio", *s.originalAudio) {
		audio = *s.originalAudio
	}
	if s.originalSubtitle != nil && validObservedTrack(before, "subtitle", *s.originalSubtitle) {
		subtitle = *s.originalSubtitle
		subtitleSet = subtitleSet || subtitle != s.opts.SubtitleStream
	}
	match := func(kind string, index int) int {
		if sameSource && validObservedTrack(next, kind, index) {
			return index
		}
		track, fit := matchRecoveryTrack(before, next, kind, index)
		// An unrelated track should not override the new version's rules.
		if fit != 1 {
			return -1
		}
		return track
	}
	if track := match("audio", audio); track >= 0 {
		intent.Options.AudioStream, intent.AudioSet = track, true
	}
	if track := match("subtitle", subtitle); track >= 0 || subtitleSet {
		intent.Options.SubtitleStream, intent.SubtitleSet = track, true
	}
	return subtitleSet
}

// A source admission can change between runs even when no delivery estimate
// changed the ranking. Preserve a specific explanation when the source has one.
func admittedAutoReason(res *core.Resolution) core.AutoSelectionReason {
	if res.AutoSelectionReason != "" {
		return res.AutoSelectionReason
	}
	if res.Release.ID != "" {
		return core.AutoSourceSelection
	}
	return ""
}

func exactVersionOpenError(err error) error {
	switch {
	case errors.Is(err, core.ErrLocalRootOffline), errors.Is(err, core.ErrVersionUnavailable), errors.Is(err, core.ErrPreparing), errors.Is(err, core.ErrPrepareSlow),
		errors.Is(err, core.ErrDownloadQueued), errors.Is(err, core.ErrDownloadRefused), errors.Is(err, core.ErrDownloadLimit),
		errors.Is(err, core.ErrReleaseIdentity):
		return err
	case errors.Is(err, core.ErrNotCached):
		return &core.PickedVersionError{Uncached: true}
	case errors.Is(err, core.ErrNotFound), errors.Is(err, core.ErrNotAvailable), errors.Is(err, core.ErrSourceChanged),
		errors.Is(err, core.ErrSourceUnavailable), errors.Is(err, core.ErrReleaseRejected), errors.Is(err, core.ErrArticleMissing), errors.Is(err, core.ErrArchiveUnstreamable):
		return &core.PickedVersionError{}
	default:
		return err
	}
}
