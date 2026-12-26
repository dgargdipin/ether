package sessions

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/uploadbudget"
)

// planKind resolves a plugin kind item into a plan through the shared
// KindPlayback pipeline (spec §15.1). It mirrors the catalogue tail of Plan:
// resolve version handle, reserve, gate, prepare, validate exact version,
// decide, store.
func (b *Broker) planKind(ctx context.Context, req frontend.PlanRequest, v *core.Viewer, clientCap clientCapPolicy, requested time.Time, play bool, failureTitle **core.Title, uploadReservation *uploadbudget.Reservation) (frontend.PlayPlan, error) {
	ctx = core.WithSearchClient(ctx, req.Caps.ClientID)
	b.stampViewerTranscoding(v, &req.Caps)
	in, err := b.deps.KindSource(ctx, v, req.Item)
	if err != nil || in == nil {
		return frontend.PlayPlan{}, core.ErrNotFound
	}
	if in.Title == nil || in.Title.Key != req.Item {
		return frontend.PlayPlan{}, core.ErrNotFound
	}
	*failureTitle = in.Title
	if b.titleUnreleased(ctx, in.Title) {
		return frontend.PlayPlan{}, &core.UnreleasedError{Title: in.Title.Title, Date: in.Title.Released}
	}
	b.applyTitleRuleLimits(ctx, &req, &clientCap, v, in.Title)
	ctx = core.WithKindStereoPolicy(ctx, core.KindStereoPolicy{Client: req.Caps})
	if req.Intent.Estimate && (req.Intent.AudioOrdinal != nil || req.Intent.SubtitleOrdinal != nil) {
		return frontend.PlayPlan{}, frontend.ErrTrackSourceUnavailable
	}
	if req.Intent.Estimate {
		// Detail/browse estimate for a plugin or personal item must never invoke
		// plugin /resolve or ffprobe on the read path.
		var info core.MediaInfo
		estimated := true
		if in.StoredMedia != nil && in.StoredMedia.HasPlayableMedia() {
			info = *in.StoredMedia
			info.Estimated = false
			estimated = false
		} else {
			info = b.deps.Playback.Estimate(ctx, in.Title, req.Caps)
		}
		dec := core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: !info.AudioOnly(), AudioCopy: true, Container: info.Container}
		if b.deps.Transcoder != nil {
			dec = b.deps.Transcoder.Decide(info, req.Caps, req.Intent.Options)
		}
		return frontend.PlayPlan{
			Estimated:    estimated,
			Media:        publicMedia(info),
			Decision:     dec,
			DirectPlay:   req.Intent.Options.DirectPlay && dec.Kind == core.DecisionDirectPlay,
			DirectStream: req.Intent.Options.DirectStream && (dec.Kind == core.DecisionDirectPlay || dec.Kind == core.DecisionRemux),
			Transcoding:  b.deps.Transcoder != nil,
		}, nil
	}

	versionHandle := ""
	var chosen *core.ReleaseVariant
	if req.Intent.ExactVersion && req.ResolvedRelease != "" {
		if req.Version == "" || b.deps.DB == nil || len(req.ResolvedRelease) > 512 {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		h := b.versionHandles(req.Protocol)
		scope := frontend.VersionScope{Viewer: v, Device: req.Device, Protocol: req.Protocol, Caps: req.Caps}
		release := req.ResolvedRelease
		if err := h.verifyResolvedVersion(ctx, scope, req.Item, req.Version, release); err != nil {
			return frontend.PlayPlan{}, err
		}
		versionHandle, req.Version = normalizeVersionHandle(req.Version), release
		chosen = &core.ReleaseVariant{ID: release, Auto: release == core.KindAutoVersionID}
	} else if req.Intent.ExactVersion {
		if req.Version == "" || b.deps.DB == nil {
			return frontend.PlayPlan{}, core.ErrNotAvailable
		}
		h := b.versionHandles(req.Protocol)
		scope := frontend.VersionScope{Viewer: v, Device: req.Device, Protocol: req.Protocol, Caps: req.Caps}
		item, release, verr := h.resolveItemVersion(ctx, scope, req.Item, req.Version, false)
		if errors.Is(verr, core.ErrNotFound) {
			if parent, _, lerr := h.lookupRow(ctx, scope, req.Version); lerr == nil && parent == req.Item {
				return frontend.PlayPlan{}, core.ErrVersionUnavailable
			}
		}
		if verr != nil {
			return frontend.PlayPlan{}, verr
		}
		if item != req.Item {
			return frontend.PlayPlan{}, core.ErrNotFound
		}
		versionHandle, req.Version = normalizeVersionHandle(req.Version), release
	} else if req.Version != "" && b.deps.DB != nil {
		h := b.versionHandles(req.Protocol)
		scope := frontend.VersionScope{Viewer: v, Device: req.Device, Protocol: req.Protocol, Caps: req.Caps}
		if item, release, verr := h.resolveItemVersion(ctx, scope, req.Item, req.Version, false); verr == nil && item == req.Item {
			versionHandle, req.Version = normalizeVersionHandle(req.Version), release
		}
	}

	if chosen == nil && req.Version != "" {
		if req.Version == core.KindAutoVersionID {
			chosen = &core.ReleaseVariant{ID: core.KindAutoVersionID, Auto: true}
		} else if b.deps.KindVersions != nil {
			vctx := core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
			variants, verr := b.deps.KindVersions(vctx, v, req.Item)
			if verr != nil {
				return frontend.PlayPlan{}, verr
			}
			for j := range variants {
				if variants[j].ID == req.Version || variants[j].Release.ID == req.Version {
					chosen = &variants[j]
					break
				}
			}
			if chosen != nil && chosen.Availability == core.VersionUnavailable && req.Protocol == "vela" {
				return frontend.PlayPlan{}, core.ErrVersionUnavailable
			}
			if chosen == nil {
				if versionHandle == "" {
					return frontend.PlayPlan{}, core.ErrNotFound
				}
				offer := b.shownVersionOffer(req.Protocol, v.ID, req.Device.ID, versionHandle)
				offer.ID = req.Version
				chosen = &offer
			}
		} else {
			chosen = &core.ReleaseVariant{ID: req.Version}
		}
	}

	viewportWidth, viewportHeight := req.Intent.Options.SDRViewportMaxWidth, req.Intent.Options.SDRViewportMaxHeight
	if req.Intent.ExactVersion && !core.IsAutoVersionSelector(req.Version) {
		clearSDRViewport(&req.Intent.Options)
		offered := b.shownVersionOffer(req.Protocol, v.ID, req.Device.ID, versionHandle)
		offered = versionDeliveryFacts(chosen, offered)
		if _, err := b.checkVersionDelivery(req, offered, clientCap); err != nil {
			return frontend.PlayPlan{}, err
		}
	}
	if in.AwaitSource != nil {
		ctx, err = in.AwaitSource(ctx)
		if err != nil {
			if req.Intent.ExactVersion && req.Protocol == "vela" && errors.Is(err, core.ErrNotAvailable) && !errors.Is(err, core.ErrPreparing) {
				return frontend.PlayPlan{}, core.ErrVersionUnavailable
			}
			return frontend.PlayPlan{}, err
		}
	}

	if !b.reservePlan(v.ID) {
		if play {
			b.recordPlanLimit(ctx, v, in.Title, req.Caps, requested)
		}
		return frontend.PlayPlan{}, core.ErrStreamLimit
	}
	defer b.releasePlanReservation(v.ID)
	unlock, err := b.gates.Acquire(ctx, fmt.Sprintf("broker/owner/%d/%s", v.ID, req.Caps.ClientID))
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	defer unlock()

	kindPlayback, ok := b.deps.Playback.(core.KindPlayback)
	if !ok {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}

	release := ""
	rememberedRelease := ""
	prepareExact := req.Intent.ExactVersion
	if chosen != nil {
		if req.Version == core.KindAutoVersionID || (chosen.Auto && chosen.ID == req.Version) {
			prepareExact = false
			req.Intent.ExactVersion = false
		} else {
			release = req.Version
		}
	}
	if release == "" && req.Version == "" && b.deps.KindRememberedRelease != nil {
		// Play/resume without a version: the viewer's remembered version,
		// as a preference (an unavailable source still falls back).
		rememberedRelease = b.deps.KindRememberedRelease(v.ID, req.Item)
		release = rememberedRelease
	}
	if release != "" {
		in.PreferSourceID = release
	}
	in.Exact = prepareExact
	in.DeferSupersession = true

	var previous *core.PlaySession
	var existed bool
	if scoped, ok := b.deps.Playback.(core.SurfaceScopedPlayback); ok {
		previous, existed = scoped.SessionForSurface(string(req.Protocol), v.ID, req.Caps.ClientID, req.Item, release, prepareExact)
	} else {
		previous, existed = kindPlayback.SessionForKind(v.ID, req.Caps.ClientID, req.Item)
	}

	if req.Protocol == "vela" && req.Intent.Options.DirectPlay && !req.Intent.Queued &&
		!req.Intent.AudioSet && !req.Intent.SubtitleSet && req.Intent.AudioOrdinal == nil && req.Intent.SubtitleOrdinal == nil {
		ctx = b.withKindAudioDecision(ctx, req, v, in.Title, clientCap)
	}
	ps, err := kindPlayback.PrepareKind(ctx, v, *in, req.Caps)
	if err != nil {
		if prepareExact {
			err = exactVersionOpenError(err)
		}
		return frontend.PlayPlan{}, err
	}
	if ps == nil {
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	existed = existed && previous != nil && previous.ID == ps.ID
	if req.Intent.ExactVersion && !ps.Resolution.MatchesVersion(release) {
		if !existed {
			b.deps.Playback.Stop(ps.ID)
		}
		return frontend.PlayPlan{}, core.ErrVersionUnavailable
	}
	b.acquirePlanSource(ps.ID, !existed)
	stored := false
	pinned := false
	defer func() {
		if !stored {
			b.releasePlanSource(ps.ID, pinned)
		}
	}()

	if rememberedRelease != "" && ps.SourceReleaseID() == rememberedRelease {
		clearSDRViewport(&req.Intent.Options)
	}
	b.clearRememberedSDRViewport(ctx, &req.Intent.Options, ps.Resolution, in.Title, v.ID)
	admission := versionAdmission{caps: req.Caps, opts: req.Intent.Options}
	// A later switch to Auto uses the viewport declared on the original request.
	admission.opts.SDRViewportMaxWidth = viewportWidth
	admission.opts.SDRViewportMaxHeight = viewportHeight
	ps, pinned, err = b.pinRequestedTracks(ctx, &req, ps)
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	if err := bindSourceTracks(&req.Intent, ps.Info); err != nil {
		return frontend.PlayPlan{}, err
	}

	if err := b.selectKindTracks(ctx, &req, v, in.Title, ps.Info); err != nil {
		return frontend.PlayPlan{}, err
	}
	dec, originalChoice, err := b.admitWithClientCap(ps, &req, clientCap, b.startupAdmission(ctx, nil))
	if err != nil {
		if req.Protocol == "vela" && req.Intent.ExactVersion {
			if refusal := versionIneligibility(err); refusal != nil {
				return frontend.PlayPlan{}, refusal
			}
		}
		return frontend.PlayPlan{}, err
	}
	ps, pinned, err = b.pinOriginalRuntime(ctx, &req, ps, dec, pinned)
	if err != nil {
		return frontend.PlayPlan{}, err
	}
	id := rand.Text()
	etag := sourceRevision(ps)
	exactRelease := ""
	if (req.Intent.ExactVersion || versionHandle != "") && ps.Resolution != nil && ps.Resolution.Release.ID != "" {
		exactRelease = ps.Resolution.Release.ID
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return frontend.PlayPlan{}, core.ErrNotAvailable
	}
	uploadReservation.Update(plannedUploadDemand(ps.Info, dec), "", planLifetime)
	b.plans[id] = brokerPlan{uploadReservation: uploadReservation, versionAdmission: admission, request: req, source: ps, decision: dec, created: b.deps.Now(), requested: requested, etag: etag, exactRelease: exactRelease, versionHandle: versionHandle, pinned: pinned, clientCap: clientCap}
	stored = true
	b.mu.Unlock()
	direct, remux, transcoding := b.planAlternatives(ps, req)
	hls, hlsContainer, hlsEncode := b.hlsPlanDelivery(ps, req, dec)
	httpOK, httpContainer := b.httpPlanOutput(ps, req, dec)
	var relID string
	if ps.Resolution != nil {
		relID = ps.Resolution.Release.ID
	}
	return frontend.PlayPlan{ID: id, Media: publicMedia(ps.Info), Decision: dec, SelectedSubtitle: sideSubtitleStream(ps, req, dec), DirectPlay: direct, DirectStream: remux, Transcoding: transcoding, VideoTranscodingOff: req.Channel == "" && b.videoOff(req.Caps), HLS: hls, HLSContainer: hlsContainer, HLSEncodesVideo: hlsEncode, HTTP: httpOK, HTTPContainer: httpContainer, ETag: etag, VersionHandle: versionHandle, ReleaseID: relID, ReleaseName: frontend.PlayingReleaseName(ps), SourceOrigin: frontend.PlayingSourceOrigin(ps), OriginalOverClientCap: originalChoice}, nil
}

// Use the same track rules and delivery admission as the real plan before
// accepting the range header as sufficient for original-file playback.
func (b *Broker) withKindAudioDecision(ctx context.Context, req frontend.PlanRequest, viewer *core.Viewer, title *core.Title, clientCap clientCapPolicy) context.Context {
	return core.WithSourceDecision(ctx, core.SourceDecision{
		Options: req.Intent.Options,
		Decide: func(info core.MediaInfo, res *core.Resolution) core.Decision {
			if info.Estimated || len(info.Streams) != 1 || !info.AudioOnly() {
				return core.Decision{}
			}
			candidate := copyRequest(req)
			if err := b.selectKindTracks(ctx, &candidate, viewer, title, info); err != nil {
				return core.Decision{}
			}
			ps := &core.PlaySession{Info: info, Resolution: res}
			dec, _, err := b.admitWithClientCap(ps, &candidate, clientCap, b.startupAdmission(ctx, nil))
			if err != nil || (dec.Reason == "original_runtime" &&
				!candidate.Intent.OriginalPlayback.SupportsAudio(info.Streams[0].Codec)) {
				return core.Decision{}
			}
			return dec
		},
	})
}

func (b *Broker) selectKindTracks(ctx context.Context, req *frontend.PlanRequest, viewer *core.Viewer, title *core.Title, info core.MediaInfo) error {
	return selectInPickedLanguage(&req.Intent, info, req.Intent.AudioSet, func(opts core.DecideOptions, audioSet bool) (core.DecideOptions, error) {
		switch {
		case b.deps.SelectScopedTracks != nil:
			return b.deps.SelectScopedTracks(ctx, viewer, req.Device, title, info, opts, audioSet, req.Intent.SubtitleSet)
		case b.deps.SelectTracks != nil:
			return b.deps.SelectTracks(ctx, viewer, title, info, opts, audioSet, req.Intent.SubtitleSet)
		default:
			return opts, nil
		}
	})
}
