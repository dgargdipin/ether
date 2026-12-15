package plex

// "Play Version" support (roadmap item #8): official Plex apps render a
// native version picker whenever a <Video> item has several <Media>
// children. This file renders one Media per distinct candidate release on
// detail pages, gives non-Auto variants stable integer Media/Part ids,
// and maps a viewer's selection (mediaIndex on decision/start requests,
// or a variant Part id on direct-play requests) back to the chosen
// release for frontend.VariantPlayback.PrepareVariant.
//
// PMS shapes (python-plexapi plexapi/media.py, plexapi/video.py):
//   - Media carries `title` (the version name Plex apps show for named
//     versions; optimized versions also carry `target`/`proxyType`, which
//     Ether does not claim) — Ether sets `title` to the variant label.
//   - Movie editions use `editionTitle` on the <Video> item — Ether sets
//     it to the Auto variant's cut when the default pick is a cut.
//
// Ids: rating keys already sit near 10^15 with kind digits 1-9 at 10^15.
// Variant ids are issued from 9*10^15 and stay below 2^53 for JavaScript
// clients (the block older notes called 8*10^15). That range overlaps
// KindLocal rating keys. The registry is the authority for a variant;
// a subtitle choice whose part id is in the block but not in the registry
// follows the stream's title instead of that guessed key. The id is a
// hash of (ratingKey, release ID) with
// linear collision probing; mappings are persisted in the variants_ids
// table so old part keys keep working across restarts (without a DB they
// are recomputed deterministically, the same way a Plex stream id is).
// The Auto variant keeps Media.ID == Part.ID == ratingKey, exactly as
// before variants existed.
// Ids unseen for 90 days are pruned (variants_retention.go).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libpath"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

const variantRenderBudget = 3 * time.Second // incl. the resolver's in-flight wait

// partTitle maps a Part id back to its title: the rating key itself for
// the Auto part, or a registry id for a variant part (with its release).
// releaseID is non-empty only when the registry resolved a variant.
func (s *Server) partTitle(partID int64) (key frontend.RatingKey, releaseID string, ok bool) {
	if partID >= releaseHandlePartBase && partID < 2*releaseHandlePartBase {
		return s.releaseChoices.partHandle(partID)
	}
	if s.variantIDs != nil {
		if ref, found := s.variantIDs.lookup(partID); found {
			return ref.key, ref.releaseID, true
		}
	}
	// Local-file keys share this numeric range, so a miss stays a playable
	// key when it is one. Subtitle selection does not trust that guess:
	// handlePartSelect keeps the stream's own title when the part id is in
	// the variant block and the registry did not claim it.
	k := frontend.RatingKey(partID)
	if k.Valid() && isPlayableKey(k) {
		return k, "", true
	}
	return 0, "", false
}

// ---------------------------------------------------------------------------
// Rendering

// mediaForVariants renders versions on detail pages and queues only. It returns (nil, "") to fall back to the single virtual Media:
// no variant resolver wired, nothing cached yet, or only Auto exists.
// The second value is the item's editionTitle, or "".
//
// The list is pinned per viewer, client and title (play_identity.go).
// Ordinary details can gain versions as discovery completes. Explicit
// pre-play and the selected queue item freeze a short-lived flow. Clustered
// flows adopt the committed snapshot before returning metadata.
func (s *Server) mediaForVariants(ctx context.Context, pr *Request, t *frontend.Title, library string, stamp int64, probed frontend.MediaInfo, probedRelease, playedSelector string, playedRec *frontend.Release, ps *frontend.PlaySession, cachedAuto *frontend.MediaInfo) ([]model.Media, string) {
	if s.svc().variants == nil || pr.User == nil {
		return nil, ""
	}
	ik := s.playIdentityFor(pr, t.Key)
	live := ps != nil
	now := s.now()
	caps := s.clientCapsForKey(pr, t.Key)
	if s.versionFlows != nil && pr.versionItemKey == t.Key {
		snap, err := s.versionFlows.call(ctx, ik, nil, versionRead, now, 0)
		if err != nil {
			pr.versionErr = err
			return nil, ""
		}
		if snap.frozen {
			s.playIDs.installVersionFlow(ik, snap.variants, snap.until, now)
		} else if !live {
			// The shared flow ended or expired: unfreeze, but keep the
			// issued list (see endVersionFlow) so a restart re-read still
			// answers with the Media/Part ids the client holds (#389).
			s.playIDs.mu.Lock()
			if e := s.playIDs.m[ik]; e != nil && e.admitting == 0 {
				e.frozen = false
				e.flowUntil = time.Time{}
			}
			s.playIDs.mu.Unlock()
		}
	}
	pin := s.playIDs.pinned(ik, live, now)
	var vs []frontend.ReleaseVariant
	if (pin.frozen || pr.versionFlowKey == t.Key) && pin.resolved {
		if len(pin.variants) < 2 {
			if !live {
				s.watchVariants(pr, t)
			}
			return nil, ""
		}
		vs = cloneVariants(pin.variants)
		if pr.versionFlowKey == t.Key && !pin.frozen {
			if s.versionFlows != nil && pr.versionItemKey == t.Key {
				snap, err := s.versionFlows.call(ctx, ik, vs, versionFreeze, now, versionPreplayTTL)
				if err != nil {
					pr.versionErr = err
					return nil, ""
				}
				vs = snap.variants
				s.playIDs.installVersionFlow(ik, vs, snap.until, now)
			} else {
				s.playIDs.installVersionFlow(ik, vs, now.Add(versionPreplayTTL), now)
			}
		}
		// The resolver names Auto after the release Auto actually opened.
		// Ask once for the admitted release, not again after a failover —
		// and never promote an explicit non-Auto version pick into Auto.
		rel := pin.admittedRelease
		if rel == "" {
			rel = probedRelease
		}
		autoPlayed := !(pin.frozen && pin.selected != 0 && pin.selected != int64(t.Key)) && frontend.IsAutoVersionSelector(playedSelector)
		if autoPlayed && rel != "" && pin.autoAligned != rel && vs[0].Auto && vs[0].Release.ID != rel {
			vctx, cancel := detailVariantContext(ctx, pr)
			resolved, err := s.svc().variants.Variants(vctx, frontend.ResolveRequest{Title: t, Client: caps, User: pr.User, PlayedRelease: rel, PlayedSelector: playedSelector, PlayedReleaseRecord: playedRec}, frontend.MaxVariants)
			cancel()
			var auto *frontend.ReleaseVariant
			if err == nil && len(resolved) > 0 && resolved[0].Auto && resolved[0].Release.ID == rel {
				auto = &resolved[0]
				vs[0] = resolved[0]
			}
			s.playIDs.alignAuto(ik, auto, rel)
		}
	} else {
		vctx, cancel := detailVariantContext(ctx, pr)
		resolved, err := s.svc().variants.Variants(vctx, frontend.ResolveRequest{Title: t, Client: caps, User: pr.User, PlayedRelease: probedRelease, PlayedSelector: playedSelector, PlayedReleaseRecord: playedRec}, frontend.MaxVariants)
		cancel()
		if err != nil {
			s.log.Debug("variants unavailable", "key", t.Key, "err", err)
			resolved = nil
		}
		if s.versionFlows != nil && pr.versionItemKey == t.Key {
			mode := versionOffer
			if pr.versionFlowKey == t.Key {
				mode = versionFreeze
			}
			snap, err := s.versionFlows.call(ctx, ik, resolved, mode, now, versionPreplayTTL)
			if err != nil {
				pr.versionErr = err
				return nil, ""
			}
			if snap.frozen {
				s.playIDs.installVersionFlow(ik, snap.variants, snap.until, now)
				resolved = snap.variants
			} else if len(resolved) < 2 && len(snap.variants) >= 2 {
				resolved = snap.variants
			}
		} else if pr.versionFlowKey == t.Key {
			s.playIDs.installVersionFlow(ik, resolved, now.Add(versionPreplayTTL), now)
		}
		s.playIDs.issueList(ik, resolved, live, now)
		// Read back the winner: a hub/detail render may have issued its
		// list concurrently. Never return a list we did not retain.
		pin = s.playIDs.pinned(ik, live, now)
		if pin.resolved {
			resolved = pin.variants
		}
		if pr.versionItemKey == t.Key && len(resolved) > 0 && resolved[0].Auto && !resolved[0].Info.Estimated && resolved[0].Info.HasPlayableMedia() {
			pr.detailTracksKnown = true
			if len(resolved) == 1 && (probed.Estimated || !probed.HasPlayableMedia()) {
				*cachedAuto = resolved[0].Info
			}
		}
		if len(resolved) < 2 {
			if !live {
				s.watchVariants(pr, t)
			}
			return nil, ""
		}
		vs = cloneVariants(resolved)
	}

	// A retired Auto session's probe belongs to its own release. Once the
	// resolver has probed a different Auto pick, render that pick's tracks.
	if !live && !pin.frozen && frontend.IsAutoVersionSelector(playedSelector) &&
		probedRelease != "" && vs[0].Release.ID != probedRelease &&
		!vs[0].Info.Estimated && vs[0].Info.HasPlayableMedia() {
		probed, probedRelease = frontend.MediaInfo{Estimated: true}, ""
	}
	alignRelease := probedRelease
	if pin.frozen && pin.admittedRelease != "" {
		alignRelease = pin.admittedRelease
	}
	if !(pin.frozen && pin.selected != 0 && pin.selected != int64(t.Key)) && frontend.IsAutoVersionSelector(playedSelector) {
		alignPlayedAutoVariant(vs, alignRelease)
	}
	ids, err := s.variantIDsFor(ctx, s.variantRefs(t, vs))
	if err != nil {
		pr.versionErr = err
		return nil, ""
	}
	probedReady := !probed.Estimated && probed.HasPlayableMedia()
	// playedIdx is the Media the session plays: the one it was admitted on
	// when known, otherwise the version whose release is playing (Auto
	// when the playing release is not one of the explicit non-Auto picks,
	// e.g. Auto resolved past an uncached top candidate).
	playedIdx := -1
	if pin.frozen && pin.selected != 0 {
		for i, v := range vs {
			if s.variantMediaID(t, v, ids) == pin.selected {
				playedIdx = i
				break
			}
		}
	}
	admittedIdx := playedIdx
	if playedIdx < 0 && probedRelease != "" {
		if frontend.IsAutoVersionSelector(playedSelector) {
			playedIdx = 0
		}
		if probedReady && (playedIdx < 0 || probedRelease != vs[0].Release.ID) {
			for i, v := range vs {
				if !v.Auto && (v.Release.ID == probedRelease || (!frontend.IsAutoVersionSelector(playedSelector) && v.ID == playedSelector)) {
					playedIdx = i
					break
				}
			}
		}
	}
	matchedNonAuto := playedIdx > 0
	autoDuplicatesRow := false
	for _, v := range vs[1:] {
		if sameVariantRelease(v.Release, vs[0].Release) {
			autoDuplicatesRow = true
			break
		}
	}
	stored := s.selections.get(pr.User.ID, int64(t.Key))
	out := make([]model.Media, 0, len(vs))
	usedLabels := make(map[string]bool, len(vs))
	usedFiles := make(map[string]bool, len(vs))
	htmlTV := plexSmartTVClient(pr)
	for i, v := range vs {
		// The played version carries the session's probe; before playback
		// Auto carries the completed detail warm-up probe when available,
		// otherwise its estimate. A probe is drawn on the played version
		// only, never on a different explicit pick.
		played := probedReady && i == playedIdx
		warmAuto := playedIdx < 0 && probedReady && v.Auto && (v.Info.Estimated || !v.Info.HasPlayableMedia())
		variant := v
		if played || warmAuto {
			keepReleaseBitrate := probed.Video() != nil && !probeDisagrees(v.Info, probed) && v.Info.BitrateKbps > 0 && (probedRelease != "" || autoDuplicatesRow || probed.BitrateKbps <= 0)
			variant.Info = mergeProbedVariantInfo(v.Info, probed, keepReleaseBitrate)
		} else if !v.Auto && sameVariantRelease(v.Release, vs[0].Release) && probedReady && !matchedNonAuto && !probeDisagrees(v.Info, probed) {
			variant.Info = mergeProbedVariantInfo(v.Info, probed, probed.Video() != nil && v.Info.BitrateKbps > 0)
		}
		file := libpath.DistinctMediaFile(displayPartFile(t, library, variant), usedFiles)
		variant.Info = variantInfoForClient(variant.Info, caps)
		// Plex apps choose a Media by its file facts and ignore selected,
		// and an automatic choice arrives exactly like a Play Version pick.
		// Listed release choices and versions that cannot start now keep
		// their picker label and rate. Withhold dimensions and codecs so the
		// app's own choice stays on Auto while a viewer can still pick them.
		if htmlTV {
			variant.Info = s.tvVersionInfo(ctx, t, caps, variant.Info)
		} else if !v.Auto && !played && i != admittedIdx && manualOnlyOffer(v, variant.Info) {
			variant.Info = frontend.MediaInfo{Estimated: true, Duration: variant.Info.Duration, BitrateKbps: variant.DisplayBitrateKbps(t.Runtime)}
		}
		m := buildMediaVariant(t, variant, stamp, s.variantMediaID(t, variant, ids), file)
		s.fillVersionBitrate(ctx, t, variant, &m)
		m.Part[0].Key = s.playIDs.partKey(ik, m.ID, m.Part[0].Key, now)
		var previewSession *frontend.PlaySession
		if ps != nil && ps.Resolution != nil && (i == playedIdx || v.Release.ID == ps.Resolution.Release.ID) {
			previewSession = ps
		}
		if s.canAdvertiseVariantPreview(ctx, pr, variant.Info, previewSession) {
			m.Part[0].Indexes = "sd"
		}
		// Every version carries a stream list, as on PMS; versions not yet
		// played show their estimate. Plex Web picks the version itself
		// (highest playable quality, ignoring selected) and reads the
		// playing Part's streams: without a video stream it adds no "None"
		// subtitle track, and its player settings panel then reads the id
		// of an undefined selected subtitle and ends playback (#267).
		{
			info := s.withCachedSidecars(ctx, pr.User, t, variant.Info, &variant.Release)
			info, partSelection := subtitleInfoForPart(info, stored, m.Part[0].ID)
			var active *frontend.PlaySession
			if played {
				active = ps
			}
			sel := s.mediaTrackSelection(ctx, pr, t, active, info, partSelection)
			sel = languageVersionSelection(sel, info, v.ID)
			m.Part[0].Stream = s.issuedStreams(t.Key, ik, m.ID, info, sel, pr.User, pr)
			projectSelectedAudio(&m, info, sel, s.audioLanguages(pr.User), pr)
		}
		// The admitted version stays selected while its probe is pending,
		// so the selection does not move from Auto to it once probed.
		if (live && played) || i == admittedIdx {
			m.Selected = model.Ptr(true)
			m.Part[0].Selected = model.Ptr(true)
		}
		// Auto's title is the release-name estimate. When the file that
		// actually played or warmed is a different resolution or codec,
		// keep the parsed source metadata and replace only
		// what the probe proves wrong.
		if v.Auto && (played || warmAuto) && probeDisagrees(v.Info, probed) {
			m.Extra = []model.Attr{model.A("title", probedAutoTitle(v.Release, v.Info, probed))}
		}
		reserveMediaTitle(&m, usedLabels)
		out = append(out, m)
	}
	// A recorded PMS movie has one Media and does not set Media@selected
	// (testdata/conform/plex/web movie metadata). A recorded Plex Web
	// decision (hasMDE=1) is the one Media the client already chose, marked
	// selected="1". Search and library rows show the first Media, which is
	// Auto, so a 720p profile reads as 720p there. Plex Web then walks the
	// Play Version list itself and requests that part. With no admission
	// to preserve, mark Auto as the default for clients that honor selected.
	if !anyMediaSelected(out) && len(out) > 0 {
		out[0].Selected = model.Ptr(true)
		if len(out[0].Part) > 0 {
			out[0].Part[0].Selected = model.Ptr(true)
		}
	}
	edition := ""
	if t.Type == frontend.TypeMovie {
		edition = vs[0].Edition
	}
	return out, edition
}

func anyMediaSelected(media []model.Media) bool {
	for i := range media {
		if media[i].Selected != nil && *media[i].Selected {
			return true
		}
	}
	return false
}

// variantInfoForClient describes the compatible HDR10 base layer on multi-
// version lists when this client lacks the stream's Dolby Vision profile (or
// has Dolby Vision turned off) and Ether will strip Dolby Vision RPUs into an
// HDR10 remux. Without this, Bedrock MDE clients with a DOVIProfile limitation
// (e.g. 2017 NVIDIA Shield darcy) reject the probed 4K Auto version and hijack
// playback onto an unprobed lower-compatibility version with no subtitle list.
func variantInfoForClient(info frontend.MediaInfo, caps frontend.ClientCaps) frontend.MediaInfo {
	v := info.Video()
	if v == nil || !v.DolbyVision {
		return info
	}
	if (frontend.SupportsDVProfile(caps, v.DolbyVisionProfile) && !caps.DolbyVisionBaseOnly) || !frontend.HasHDR10Base(v, caps) {
		return info
	}
	streams := append([]frontend.StreamInfo(nil), info.Streams...)
	for i := range streams {
		if streams[i].Type == "video" && streams[i].DolbyVision {
			streams[i].DolbyVision = false
			streams[i].DolbyVisionProfile = 0
			streams[i].DolbyVisionLevel = 0
			streams[i].DolbyVisionCompatibilityID = 0
			streams[i].DolbyVisionVersion = ""
			streams[i].DolbyVisionBLPresent = nil
			streams[i].DolbyVisionELPresent = nil
			streams[i].DolbyVisionRPUPresent = nil
		}
	}
	info.Streams = streams
	return info
}

// buildMediaVariant attaches the issued Part ID and the label for Play Version.
func buildMediaVariant(t *frontend.Title, v frontend.ReleaseVariant, stamp, id int64, file string) model.Media {
	v.Info.BitrateKbps = v.DisplayBitrateKbps(t.Runtime)
	m := buildFileMedia(t, v.Info, stamp, file)
	if id != int64(t.Key) {
		m.ID = id
		m.Part[0].ID = id
		m.Part[0].Key = mediaPartKey(id, stamp, v.Info)
	}
	if label := quality.VariantLabel(v); label != "" {
		m.Extra = []model.Attr{model.A("title", label)}
	}
	return m
}

// fillVersionBitrate supplies only the picker rate. A cold slot's release
// describes its search target, with no size or verified file facts.
func (s *Server) fillVersionBitrate(ctx context.Context, t *frontend.Title, v frontend.ReleaseVariant, m *model.Media) {
	if m.Bitrate > 0 || len(m.Part) == 0 {
		return
	}
	rate := v.DisplayBitrateKbps(t.Runtime)
	if rate <= 0 {
		if estimator, ok := s.svc().variants.(frontend.ReleaseMediaEstimator); ok {
			rate = estimator.EstimateReleaseMedia(t, v.Release, nil).BitrateKbps
		} else if playback := s.playback(); playback != nil {
			rate = playback.Estimate(ctx, t, frontend.ClientCaps{MaxHeight: v.Release.Info.Height}).BitrateKbps
		}
	}
	// Plex renders an omitted rate as zero, even when the estimate rounds below 1 Kbps.
	m.Bitrate = max(1, rate)
}

// applyEditionTitle sets the item's editionTitle (PMS's edition label for
// movies) when the default version is a distinct cut.
func applyEditionTitle(m *model.Metadata, edition string) {
	edition = quality.VersionEditionLabel(edition)
	if edition == "" {
		return
	}
	m.Extra = append(m.Extra, model.A("editionTitle", edition))
}

// ---------------------------------------------------------------------------
// Selection → playback

// partIDFromPath extracts the numeric Part id from a
// "/library/parts/{id}/..." path, as sent by clients that address the
// chosen version's part key in decision/start requests.
func partIDFromPath(p string) (int64, bool) {
	i := strings.Index(p, "/library/parts/")
	if i < 0 {
		return 0, false
	}
	p = p[i+len("/library/parts/"):]
	p, _, _ = strings.Cut(p, "/")
	p, _, _ = strings.Cut(p, "?")
	id, err := strconv.ParseInt(p, 10, 64)
	return id, err == nil
}

// resolveVariantSelection maps a positional choice only through the list
// issued to this client. Unknown/stale positions use Auto; a stable Part id
// identifies its explicit release even when the positional list is gone.
func (s *Server) resolveVariantSelection(ctx context.Context, pr *Request, p *playRequest) string {
	if p.requestedPart != 0 || p.partReleaseID != "" {
		return p.partReleaseID
	}
	if p.mediaIndex <= 0 || pr.User == nil {
		return ""
	}
	if ids, ok := s.playIDs.releases(s.playIdentityFor(pr, p.key), s.now()); ok {
		if p.mediaIndex < len(ids) {
			selector := ids[p.mediaIndex]
			if isReleaseChoice(selector) {
				// A client can re-run its quality picker after the Auto
				// decision. A position alone cannot replace that decision
				// with an exact release in the same playback generation.
				if prior, ok := s.transcodes.get(p.sessionID); ok && prior.playID != "" && prior.userID == pr.User.ID &&
					prior.clientID == pr.ClientID && prior.key == p.key && frontend.IsAutoVersionSelector(prior.requested.variantRelease) {
					return ""
				}
			}
			return selector
		}
		s.log.Info("variant mediaIndex out of range; playing auto version",
			"key", p.key, "mediaIndex", p.mediaIndex, "rendered", len(ids))
		return ""
	}
	// A position without its issued list is ambiguous (restart, idle expiry
	// or an old stored preference). Recomputing against today's candidates
	// can silently play another release. Explicit Part ids remain stable.
	return ""
}

// alignPlayedAutoVariant updates Auto in place when the played release is a
// same-tier alternative in vs[1:] and the VariantResolver did not already
// align vs[0] (e.g. a static test stub).
func alignPlayedAutoVariant(vs []frontend.ReleaseVariant, playedRelease string) {
	if playedRelease == "" || len(vs) < 2 || !vs[0].Auto || vs[0].Release.ID == playedRelease {
		return
	}
	autoClass := streamResolutionClass(vs[0].Info)
	for _, v := range vs[1:] {
		if v.Release.ID != playedRelease {
			continue
		}
		if v.Edition != vs[0].Edition || streamResolutionClass(v.Info) != autoClass || hasDolbyVision(v.Info) != hasDolbyVision(vs[0].Info) || hasHDR10(v.Info) != hasHDR10(vs[0].Info) {
			return
		}
		lbl := v.Label
		if v.Release.Name != "" || v.Release.Info.Height > 0 || v.Release.Info.Source != "" {
			lbl = "Auto · " + quality.VersionLabel(v.Release, 0)
		} else if lbl != "" && !strings.HasPrefix(lbl, "Auto") {
			lbl = "Auto · " + lbl
		}
		vs[0] = frontend.ReleaseVariant{
			ID:      v.Release.ID,
			Label:   lbl,
			Edition: v.Edition,
			Auto:    true,
			Release: v.Release,
			Info:    v.Info,
		}
		return
	}
}

func sameVariantRelease(a, b frontend.Release) bool {
	if a.ID != "" && a.ID == b.ID {
		return true
	}
	na := strings.TrimSpace(a.Name)
	nb := strings.TrimSpace(b.Name)
	return na != "" && strings.EqualFold(na, nb)
}

func mergeProbedVariantInfo(claimed, probed frontend.MediaInfo, keepReleaseBitrate bool) frontend.MediaInfo {
	out := probed
	if keepReleaseBitrate && claimed.BitrateKbps > 0 {
		out.BitrateKbps = claimed.BitrateKbps
	}
	if out.Size <= 0 && claimed.Size > 0 {
		out.Size = claimed.Size
	}
	if out.Duration <= 0 && claimed.Duration > 0 {
		out.Duration = claimed.Duration
	}
	return out
}

func hasDolbyVision(info frontend.MediaInfo) bool {
	v := info.Video()
	return v != nil && v.DolbyVision
}

func hasHDR10(info frontend.MediaInfo) bool {
	v := info.Video()
	return v != nil && (v.ColorTransfer == "smpte2084" || v.ColorTransfer == "arib-std-b67")
}

// probeDisagrees reports that the file which played is not the picture or
// audio the release name (or its stand-in) described.
func probeDisagrees(claimed, probed frontend.MediaInfo) bool {
	if probed.Video() == nil {
		return false
	}
	if streamResolutionClass(claimed) != streamResolutionClass(probed) {
		return true
	}
	return audioCodecFamily(primaryAudioCodec(claimed)) != audioCodecFamily(primaryAudioCodec(probed))
}

func streamResolutionClass(info frontend.MediaInfo) int {
	if v := info.Video(); v != nil {
		return resolutionClass(v.Width, v.Height)
	}
	return 0
}

func resolutionClass(w, h int) int {
	tier := frontend.ResolutionTier(w, h)
	if tier > 0 && tier < 720 {
		return 480
	}
	return tier
}

func audioCodecFamily(c string) string {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "e-ac3", "ec3", "eac3":
		return "eac3"
	case "ac-3", "ac3":
		return "ac3"
	case "dca", "dts", "dtshd", "dts-hd", "dca-ma":
		return "dts"
	case "truehd", "mlp":
		return "truehd"
	case "mp4a", "aac":
		return "aac"
	default:
		return strings.ToLower(strings.TrimSpace(c))
	}
}

func primaryAudioCodec(info frontend.MediaInfo) string {
	fallback := ""
	for _, st := range info.Streams {
		if st.Type != "audio" || st.Codec == "" {
			continue
		}
		if st.Default || fallback == "" {
			fallback = strings.ToLower(st.Codec)
			if st.Default {
				return fallback
			}
		}
	}
	return fallback
}

// probedReleaseInfo keeps the release-name metadata (source, audio
// details that still match) and replaces only what the probe proves wrong.
func probedReleaseInfo(rel frontend.Release, claimed, probed frontend.MediaInfo) frontend.ReleaseInfo {
	info := rel.Info
	probedClass := streamResolutionClass(probed)
	if streamResolutionClass(claimed) != probedClass || info.Height <= 0 {
		switch probedClass {
		case 2160, 1080, 720:
			info.Height = probedClass
		default:
			info.Height = 0
		}
		if v := probed.Video(); v != nil {
			info.DolbyVision = v.DolbyVision
			info.HDR10 = v.ColorTransfer == "smpte2084" || v.ColorTransfer == "arib-std-b67"
		}
	}
	probedAudio := primaryAudioCodec(probed)
	if audioCodecFamily(primaryAudioCodec(claimed)) != audioCodecFamily(probedAudio) || info.AudioCodec == "" {
		info.AudioCodec = audioCodecFamily(probedAudio)
		info.Atmos = false
		info.Channels = ""
	}
	return info
}

func probedAutoTitle(rel frontend.Release, claimed, probed frontend.MediaInfo) string {
	return probedVariantTitle(true, rel, claimed, probed)
}

func probedVariantTitle(auto bool, rel frontend.Release, claimed, probed frontend.MediaInfo) string {
	rel.Info = probedReleaseInfo(rel, claimed, probed)
	rel.Info.Stereo3D = quality.StereoLayout(rel, probed)
	if auto {
		return "Auto · " + quality.VersionLabel(rel, 0)
	}
	size := probed.Size
	if size <= 0 {
		size = rel.Size
	}
	return quality.VersionLabel(rel, size)
}

func reserveMediaTitle(media *model.Media, used map[string]bool) {
	for n := range media.Extra {
		attr := &media.Extra[n]
		if label, ok := attr.Value.(string); attr.Name == "title" && ok {
			attr.Value = quality.DistinctVersionLabel(label, used)
			return
		}
	}
}

// preparePlayback prepares a play session, honouring a "Play Version"
// pick when the playback manager supports it.
func (s *Server) preparePlayback(ctx context.Context, pr *Request, p *playRequest) (*frontend.PlaySession, error) {
	configured := false
	source, hasSlots := s.svc().variants.(frontend.VersionSlots)
	if hasSlots {
		if titles := s.getTitles(withRequest(ctx, pr), []frontend.RatingKey{p.key}); len(titles) == 1 {
			// Plugin items populate their version menu on detail/play intent
			// (labels=true), never on cold list renders. Tag explicit Play so
			// playback resolves are never gated by discovery shares or LocalResponse.
			vctx := ctx
			if s.isExpKindKey(p.key) {
				vctx = frontend.WithoutLocalResponse(frontend.WithIndexerPurpose(vctx, frontend.IndexerPurposePlayback))
			}
			plan, err := source.VersionSlots(vctx, frontend.ResolveRequest{Title: &titles[0], Client: s.clientCapsForKey(pr, p.key), User: pr.User}, frontend.MaxVariants, s.isExpKindKey(p.key))
			if err != nil {
				return nil, err
			}
			if len(plan) > 0 {
				configured = true
				pr.configuredSlots = true
				ik := s.playIdentityFor(pr, p.key)
				_, issued := s.playIDs.releases(ik, s.now())
				// Plugin sources can publish a cold menu at play intent.
				// Catalogue positions need a list the client already saw.
				if s.isExpKindKey(p.key) || (!issued && (p.requestedPart != 0 || p.mediaIndex == 0)) {
					s.playIDs.issueConfiguredSlots(ik, plan, s.now())
				}
			}
		}
	}
	// Kind items with a slot provider use their own source when its menu is empty.
	if s.versionFlows != nil && !configured && !(hasSlots && s.isExpKindKey(p.key)) {
		ik := s.playIdentityFor(pr, p.key)
		// Freeze the list this client was issued, not an empty one: when
		// the shared row has expired (90s pre-play TTL) or was never
		// offered, freezing empty erased the issued identities, so the
		// request's mediaIndex pointed outside the list and later renders
		// collapsed to one Media (#389). An unexpired offered row still
		// wins in the store; the local list only fills an absent one.
		issued := s.playIDs.pinned(ik, true, s.now()).variants
		snap, err := s.versionFlows.call(ctx, ik, issued, versionFreeze, s.now(), playIdentityTTL)
		if err != nil {
			return nil, err
		}
		s.playIDs.installVersionFlow(ik, snap.variants, snap.until, s.now())
	}
	if p.requestedPart == 0 && p.mediaIndex > 0 {
		if releases, issued := s.playIDs.releases(s.playIdentityFor(pr, p.key), s.now()); !issued || p.mediaIndex >= len(releases) {
			return nil, errDecisionMediaIndex
		}
	}
	p.variantRelease = s.resolveVariantSelection(ctx, pr, p)
	s.log.Debug("playback version selection", "key", p.key, "session", p.sessionID,
		"mediaIndex", p.mediaIndex, "partID", p.requestedPart, "auto", frontend.IsAutoVersionSelector(p.variantRelease))
	s.logVariantChoice(pr, p)
	mediaID, err := s.admittedMedia(ctx, p)
	if err != nil {
		s.endVersionFlow(ctx, s.playIdentityFor(pr, p.key))
		return nil, err
	}
	p.mediaID = mediaID
	// A restart after a track change keeps the release being watched.
	caps := p.sourceSelectionCaps()
	if p.variantRelease == "" {
		if prev := s.midStreamKeep(pr, p, caps); prev != "" {
			stripped := caps
			stripped.PreferredSourceHeight = 0
			if p.sourceLimits != nil {
				stripped.ExplicitMaxHeight = p.sourceLimits.ExplicitMaxHeight
			}
			ps, err := s.prepareForRelease(p.sourceDecisionContext(ctx), pr.User, p.key, stripped, prev, true)
			if err == nil || ctx.Err() != nil {
				if err != nil {
					s.endVersionFlow(ctx, s.playIdentityFor(pr, p.key))
				}
				return ps, err
			}
			s.log.Info("plex mid-stream cap: previous release failed, applying the declared height", "key", p.key, "release", prev, "err", err)
		}
	}
	ps, err := s.prepareIssuedVersion(p.sourceDecisionContext(ctx), pr, p.key, caps, p.variantRelease, true, true)
	if err != nil {
		s.endVersionFlow(ctx, s.playIdentityFor(pr, p.key))
	}
	return ps, err
}

// issuedVersion reads the offer that gave this client's logical slot its
// label and stream list. A cold slot can be issued before it has a release.
func (s *Server) issuedVersion(ik playIdentityKey, selector string) (frontend.ReleaseVariant, bool) {
	now := s.now()
	for _, v := range s.playIDs.pinned(ik, s.trackRestarts.pending(ik, now), now).variants {
		if versionIdentity(v) == selector {
			return v, true
		}
	}
	return frontend.ReleaseVariant{}, false
}

func versionSourceUnavailable(err error) bool {
	return errors.Is(err, frontend.ErrVersionUnavailable) || errors.Is(err, frontend.ErrNotAvailable) ||
		errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrSourceChanged) ||
		errors.Is(err, frontend.ErrNotCached) || errors.Is(err, frontend.ErrReleaseRejected) ||
		errors.Is(err, frontend.ErrArticleMissing) || errors.Is(err, frontend.ErrArchiveUnstreamable)
}

// partDownloadCtxKey carries handlePart's download flag to the fallback log line.
type partDownloadCtxKey struct{}

// partPluginMusicFallbackCtxKey marks a prepareIssuedVersion call that may fall
// back from an unavailable issued release to automatic selection: plugin music
// only, and only for requests starting at byte zero.
type partPluginMusicFallbackCtxKey struct{}

func withPluginMusicFallback(ctx context.Context, allow bool) context.Context {
	if !allow {
		return ctx
	}
	return context.WithValue(ctx, partPluginMusicFallbackCtxKey{}, true)
}

// isPluginMusicTitle reports whether key/t is a plugin music track rather than
// a plugin video, photo, or non-plugin title.
func (s *Server) isPluginMusicTitle(ctx context.Context, key frontend.RatingKey, t *frontend.Title) bool {
	if !key.IsPluginKey() || t == nil || t.MediaClass == frontend.MediaClassVideo {
		return false
	}
	if t.MediaClass == frontend.MediaClassMusic {
		return true
	}
	if base, ok := s.kindSectionBaseForTitle(ctx, t); ok && base == plexBaseArtist {
		return kindTypeForBase(plexBaseArtist, string(t.Type), t) == plexBaseTrack
	}
	return t.KindLevel == plexBaseTrack
}

// partAllowsFallback says whether a Part read may fall back to the automatic
// selection when the release its id was issued for can no longer be opened.
// Plugin music tracks fall back only for requests starting at byte zero (a
// nonzero offset must never serve bytes from a replacement release); every
// other item keeps the exact release on download=1.
func partAllowsFallback(download, pluginMusic, fromStart bool) bool {
	if pluginMusic {
		return fromStart
	}
	return !download
}

// partKeepsAdmittedRelease says whether later Part reads stay on the release a
// decision or byte-0 read admitted. Plugin music tracks do so on download=1
// reads too, so every later range stays bound to the first request's release.
func partKeepsAdmittedRelease(download, pluginMusic bool) bool {
	return !download || pluginMusic
}

func (s *Server) prepareIssuedVersion(ctx context.Context, pr *Request, key frontend.RatingKey, caps frontend.ClientCaps, selector string, allowSlotDiscovery, allowVersionCopy bool) (*frontend.PlaySession, error) {
	if isReleaseChoice(selector) {
		return s.prepareReleaseChoice(ctx, pr, key, caps, selector)
	}
	ik := s.playIdentityFor(pr, key)
	slot := frontend.IsExplicitVersionSlotSelector(selector)
	offer, issued := s.issuedVersion(ik, selector)
	release := frontend.ExactVersionRelease(selector, offer)
	restart, pinned := s.restartRelease(ik, selector)
	open := func(openCtx context.Context, release string) (*frontend.PlaySession, error) {
		return s.prepareForRelease(openCtx, pr.User, key, caps, release, true)
	}
	fellBack := func(issued string, err error) {
		download, _ := ctx.Value(partDownloadCtxKey{}).(bool)
		s.log.Info("plex part: issued release unavailable, falling back", "key", key, "release", issued, "err", err, "download", download)
	}
	// A plugin music track's source is one copy of a track, not a version the
	// viewer picked: on a byte-0 read when its issued release is gone it falls
	// back to the automatic selection instead of failing the Part read. Video
	// parts and nonzero-offset ranges keep their exact release.
	allowPluginMusic, _ := ctx.Value(partPluginMusicFallbackCtxKey{}).(bool)
	pluginFallsBack := func(err error) bool {
		return allowSlotDiscovery && allowPluginMusic && key.IsPluginKey() && versionSourceUnavailable(err) && ctx.Err() == nil
	}
	skipExact := false
	if pinned {
		ps, err := open(ctx, restart)
		if err == nil {
			return ps, nil
		}
		if pluginFallsBack(err) {
			skipExact = release == restart
		} else {
			if !frontend.IsAutoVersionSelector(selector) {
				return nil, err
			}
			if !allowSlotDiscovery || !versionSourceUnavailable(err) || ctx.Err() != nil {
				return nil, err
			}
		}
		fellBack(restart, err)
	}
	if frontend.IsAutoVersionSelector(selector) || skipExact {
		// Auto's stream start is the viewer's Play, as a picked version's
		// is below: mark it so source preparation asks the debrid cache
		// hints (debrid/cache_hints.go), as Vela's and Silo's Auto starts
		// do. A download (no slot discovery) and the fallback after a
		// track-change restart failed (pinned, above) stay unmarked.
		explicit := allowSlotDiscovery && !pinned && !frontend.IsPlaybackProbe(ctx)
		if explicit {
			ctx = frontend.WithExplicitPlay(ctx)
		}
		started := s.now()
		ps, err := s.prepareForRelease(ctx, pr.User, key, caps, "", false)
		if s.log != nil {
			s.log.Info("plex: auto play prepared", "key", key, "explicit_play", explicit,
				"cache_hints_eligible", explicit, "prepare_ms", s.now().Sub(started).Milliseconds(), "ok", err == nil)
		}
		return ps, err
	}
	if release == "" {
		if !slot || !issued || !allowSlotDiscovery {
			return nil, frontend.ErrVersionUnavailable
		}
		// A cold slot can discover its first copy, but must fulfill the slot.
		release = selector
	}
	if !s.isExpKindKey(key) {
		if _, ok := s.playback().(frontend.ExactVariantPlayback); !ok {
			return nil, frontend.ErrVersionUnavailable
		}
	}
	playCtx := ctx
	if !frontend.IsPlaybackProbe(ctx) {
		playCtx = frontend.WithExplicitPlay(ctx)
	}
	openCtx := playCtx
	if issued && offer.Release.ID == release {
		openCtx = frontend.WithExactReleaseChoice(openCtx, offer.Release)
	}
	ps, err := open(openCtx, release)
	if err != nil && pluginFallsBack(err) {
		fellBack(release, err)
		return s.prepareForRelease(ctx, pr.User, key, caps, "", false)
	}
	if err != nil && allowVersionCopy && slot && issued && release != selector && !s.isExpKindKey(key) {
		// Plex clients can send a quality slot for the main Play action.
		// Open its listed copy first, then try another copy within that
		// slot while preserving the Media and Part IDs the client selected.
		return frontend.RetryVersionCopy(playCtx, offer, "", err, open)
	}
	return ps, err
}

// admittedMedia is the Media id a prepared request plays: the Part it
// addressed, the Play Version it picked by position, or Auto.
func (s *Server) admittedMedia(ctx context.Context, p *playRequest) (int64, error) {
	if p.requestedPart != 0 {
		if k, rel, ok := s.partTitle(p.requestedPart); ok && k == p.key {
			if rel == "" {
				return int64(p.key), nil
			}
			return p.requestedPart, nil
		}
	}
	if p.variantRelease != "" && p.mediaIndex > 0 && s.variantIDs != nil {
		ref := frontend.VariantRef{Key: p.key, ReleaseID: p.variantRelease}
		ids, err := s.variantIDsFor(ctx, []frontend.VariantRef{ref})
		return ids[ref], err
	}
	return int64(p.key), nil
}

// prepareForRelease prepares a session on a specific release ("" = Auto).
// When the playback manager cannot target a release, it logs and plays
// the normal choice instead of failing. exact opens that release or fails.
func (s *Server) prepareForRelease(ctx context.Context, user *frontend.User, key frontend.RatingKey, caps frontend.ClientCaps, releaseID string, exact bool) (*frontend.PlaySession, error) {
	return s.plexSources().Prepare(ctx, user, key, caps, releaseID, exact, decisionSourceWait)
}

// variantWatchSchedule is when a detail page with an incomplete version menu
// checks again: the release search the page view started usually
// finishes within seconds, and Plex apps load a detail page only once.
var variantWatchSchedule = []time.Duration{3 * time.Second, 3 * time.Second, 4 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second, 10 * time.Second}

// maxVariantWatches bounds the follow-ups running at once.
const maxVariantWatches = 64

// variantWatches tracks the follow-ups in flight, one per viewer, client
// and title.
type variantWatches struct {
	mu      sync.Mutex
	pending map[string]bool
}

func placeholderSlot(v frontend.ReleaseVariant) bool {
	return strings.HasPrefix(v.ID, frontend.VersionSelectorPrefix) &&
		(v.Release.ID == "" || strings.HasPrefix(v.Release.ID, frontend.VersionSelectorPrefix))
}

// watchVariants follows a detail page that showed one version or placeholder
// slots. When the version menu changes,
// a library timeline entry tells the open page to reload, as PMS does on a
// metadata change, so Play Version is there without leaving the page.
func (s *Server) watchVariants(pr *Request, t *frontend.Title) {
	s.watchVariantMenu(pr, frontend.ResolveRequest{Title: t})
}

func (s *Server) watchVariantMenu(pr *Request, req frontend.ResolveRequest, placeholders ...string) {
	t := req.Title
	if s.svc().variants == nil || pr == nil || pr.User == nil || t == nil || s.isExpKindKey(t.Key) {
		return
	}
	key := fmt.Sprintf("%d|%s|%d", pr.User.ID, pr.ClientID, t.Key)
	s.variantWatch.mu.Lock()
	if s.variantWatch.pending == nil {
		s.variantWatch.pending = map[string]bool{}
	}
	if s.variantWatch.pending[key] || len(s.variantWatch.pending) >= maxVariantWatches {
		s.variantWatch.mu.Unlock()
		return
	}
	s.variantWatch.pending[key] = true
	s.variantWatch.mu.Unlock()
	caps := s.clientCapsForKey(pr, t.Key)
	slots, _ := s.svc().variants.(frontend.VersionSlots)
	choices, watchingChoices := s.svc().variants.(frontend.ReleaseChoiceSource)
	watchingChoices = watchingChoices && len(placeholders) == 0 && s.canChooseRelease(pr.User)
	if watchingChoices {
		caps = s.releaseChoiceCaps(pr, t.Key)
	}
	user, title := *pr.User, *t
	req.Title, req.User, req.Client = &title, &user, caps
	refill := pr.detailRefill
	// Retry admission uses the original client identity and current settings.
	client := Request{Product: pr.Product, Platform: pr.Platform, Device: pr.Device, ClientID: pr.ClientID}
	// If the two refill slots were occupied, retry admission while this
	// page is being watched. Once admitted, never retry a failed search.
	retryAdmission := pr.detailRefillRequested && refill == nil
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.variantWatch.mu.Lock()
			delete(s.variantWatch.pending, key)
			s.variantWatch.mu.Unlock()
		}()
		for _, wait := range variantWatchSchedule {
			timer := time.NewTimer(wait)
			select {
			case <-s.ctx.Done():
				timer.Stop()
				return
			case <-refill:
				timer.Stop()
				refill = nil
			case <-timer.C:
			}
			if retryAdmission && s.detailSearchAllowed(&client) && s.svc().variants != nil {
				refill = s.svc().variants.RefillSearchCache(&title)
				retryAdmission = refill == nil
			}
			vctx, cancel := context.WithTimeout(s.ctx, variantRenderBudget)
			var updated bool
			var filled, removed int
			if len(placeholders) > 0 && slots != nil {
				readCtx := frontend.WithColdDetail(frontend.WithLocalResponse(vctx), title.Key)
				vs, err := slots.VersionSlots(readCtx, req, frontend.MaxVariants, true)
				if err == nil && len(vs) > 0 {
					placeholders = slices.DeleteFunc(placeholders, func(id string) bool {
						idx := slices.IndexFunc(vs, func(v frontend.ReleaseVariant) bool { return v.ID == id })
						if idx < 0 {
							removed++
							return true
						}
						if placeholderSlot(vs[idx]) {
							return false
						}
						filled++
						return true
					})
					updated = filled+removed > 0
				}
			} else if watchingChoices {
				vs, err := choices.ReleaseChoices(frontend.WithLocalResponse(vctx), req, false)
				updated = err == nil && slices.ContainsFunc(vs, func(v frontend.ReleaseVariant) bool {
					return v.Availability != frontend.VersionUnavailable
				})
			} else {
				vs, err := s.svc().variants.Variants(vctx, req, frontend.MaxVariants)
				updated = err == nil && len(vs) >= 2
			}
			cancel()
			if updated {
				queued := s.notifyTimeline(title.Key, title.Type, "", user.ID)
				if s.log != nil {
					s.log.Debug("Plex version menu changed", "key", title.Key, "client", client.ClientID,
						"filled", filled, "removed", removed, "remaining_placeholders", len(placeholders),
						"local_notification_subscribers_queued", queued)
				}
				if len(placeholders) == 0 {
					return
				}
			}
		}
	}()
}

var errDecisionMediaIndex = errors.New("mediaIndex outside issued media list")

// Foreground version discovery shares the TV detail probe's wait allowance.
// A slow probe must not be followed by another three-second discovery wait.
func detailVariantContext(ctx context.Context, pr *Request) (context.Context, context.CancelFunc) {
	budget := variantRenderBudget
	if pr != nil && !pr.detailWaitUntil.IsZero() {
		budget = min(budget, time.Until(pr.detailWaitUntil))
	}
	return context.WithTimeout(ctx, budget)
}

// tvVersionInfo fills the video fields HTML TV apps need to build
// MediaVersion. A cold slot or a local filename can lack even a video
// height. Use the low end of the usual playback estimate for missing
// fields so an unknown source doesn't advertise a higher quality tier.
// Keep the result local to the response.
func (s *Server) tvVersionInfo(ctx context.Context, t *frontend.Title, caps frontend.ClientCaps, info frontend.MediaInfo) frontend.MediaInfo {
	if !info.Estimated || (t.Type != frontend.TypeMovie && t.Type != frontend.TypeEpisode) || s.playback() == nil {
		return info
	}
	video := info.Video()
	if video != nil && video.Height > 0 && video.Codec != "" {
		return info
	}
	caps.MaxHeight = 480
	estimate := s.playback().Estimate(ctx, t, caps)
	fallback := estimate.Video()
	if fallback == nil {
		return info
	}
	info.Streams = slices.Clone(info.Streams)
	if video = info.Video(); video != nil {
		if video.Height <= 0 {
			video.Height, video.Width = fallback.Height, fallback.Width
		}
		if video.Codec == "" {
			video.Codec = fallback.Codec
		}
		return info
	}
	videoOnly := frontend.StreamInfo{Type: "video", Codec: fallback.Codec, Width: fallback.Width, Height: fallback.Height}
	for _, stream := range info.Streams {
		videoOnly.Index = max(videoOnly.Index, stream.Index+1)
	}
	info.Streams = append(info.Streams, videoOnly)
	return info
}

// manualOnlyOffer reports a version a Plex app must not choose by itself:
// a listed release choice, a version that is unavailable, or one that still
// needs a download and has no probe yet. Its facts would only be guesses
// from the release name.
func manualOnlyOffer(v frontend.ReleaseVariant, info frontend.MediaInfo) bool {
	switch {
	case v.Auto:
		return false
	case isReleaseChoice(v.ID), v.Availability == frontend.VersionUnavailable:
		return true
	case v.Availability == frontend.VersionFetch:
		return info.Estimated || !info.HasPlayableMedia()
	}
	return false
}

// logVariantChoice records, per prepared play, which release the request named
// and the quality ceiling it declared, so a remembered viewer choice can be
// traced to what the client echoed (Media index, Part id) under a cap.
func (s *Server) logVariantChoice(pr *Request, p *playRequest) {
	if s == nil || s.log == nil || p == nil {
		return
	}
	c := p.declaredQualityCap()
	client := ""
	if pr != nil {
		client = pr.ClientID
	}
	s.log.Info("plex version choice", "key", p.key, "client", client,
		"mediaIndex", p.mediaIndex, "partReleaseID", p.partReleaseID, "requestedPart", p.requestedPart,
		"variantRelease", p.variantRelease, "capped", c.Set(), "capHeight", c.Height, "capBitrateKbps", c.BitrateKbps)
}
