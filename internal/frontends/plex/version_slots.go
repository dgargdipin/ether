package plex

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	clientcaps "github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libpath"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func versionIdentity(v frontend.ReleaseVariant) string {
	if v.ID != "" {
		return v.ID
	}
	return v.Release.ID
}

// orderPlexVersionMenu puts a Plex menu into its one layout. The resolver
// already lists its rows in that layout (Auto, the fixed tiers, then every
// other file in its stable order; resolver/positional_menu.go), and the
// exact-release rows follow in their own stable order. Nothing is sorted by
// a row's facts, readiness or availability: those change while the title is
// listed, and a row that moved for them would turn a kept mediaIndex into
// another version. Only the "More versions" action moves to the end.
// Synthetic test menus without KindAutoVersionID retain their authored order.
func orderPlexVersionMenu(versions []frontend.ReleaseVariant) []frontend.ReleaseVariant {
	if len(versions) <= 1 || versions[0].ID != frontend.KindAutoVersionID {
		return versions
	}
	out := make([]frontend.ReleaseVariant, 0, len(versions))
	var choices, more []frontend.ReleaseVariant
	for i, v := range versions {
		switch {
		case i > 0 && v.ID == frontend.MoreVersionsSelector:
			more = append(more, v)
		case i > 0 && isReleaseChoice(v.ID):
			choices = append(choices, v)
		default:
			out = append(out, v)
		}
	}
	return slices.Concat(out, choices, more)
}

// orderAppendedPlexVersions keeps the first issued rows of a menu a Plex app
// already holds exactly where they are, and orders only the rows appended
// after them. The app can send a position from the issued menu, so a reopen
// that adds rows must not re-sort the rows it already listed.
func orderAppendedPlexVersions(versions []frontend.ReleaseVariant, issued int) []frontend.ReleaseVariant {
	if issued <= 1 {
		return orderPlexVersionMenu(versions)
	}
	if issued >= len(versions) {
		return versions
	}
	tail := orderPlexVersionMenu(append([]frontend.ReleaseVariant{versions[0]}, versions[issued:]...))
	return append(slices.Clone(versions[:issued]), tail[1:]...)
}

type slotMediaRender func(context.Context, map[frontend.VariantRef]int64) []model.Media

// slotMediaPage collects the exact pairs used by a rendered page, then
// finishes each row with the durable IDs assigned in that batch.
type slotMediaPage struct {
	refs   []frontend.VariantRef
	finish []func(context.Context, map[frontend.VariantRef]int64)
}

func (s *Server) finishSlotPage(ctx context.Context, pr *Request, page *slotMediaPage) {
	if page == nil || len(page.refs) == 0 || pr.versionErr != nil {
		return
	}
	ids, err := s.renderVariantIDs(ctx, pr, page.refs)
	if err != nil {
		return
	}
	for _, finish := range page.finish {
		finish(ctx, ids)
	}
}

// versionPartIdentity keys a row's Media and Part ids. A configured row a
// file fills is keyed by that file's release (the release's stored Part
// number), not by its selector: a refill puts another file behind the
// selector, and an id a Plex app kept from an earlier list must never open
// another file. Every other row is keyed by its identity: an exact row by
// its choice, the anchor and edition rows by their release, and a row no
// file fills yet by its selector.
func versionPartIdentity(v frontend.ReleaseVariant) string {
	if !v.Auto && frontend.IsExplicitVersionSlotSelector(v.ID) && v.Release.ID != "" && !placeholderSlot(v) {
		if v.PartRelease != "" {
			return v.PartRelease
		}
		return v.Release.ID
	}
	return versionIdentity(v)
}

// filePartRow finds the configured row a list keys by this file identity
// (versionPartIdentity). A Part kept for that row then opens it as its slot,
// with its copies, while the row still lists that file.
func filePartRow(versions []frontend.ReleaseVariant, ref string) (frontend.ReleaseVariant, bool) {
	if ref == "" || frontend.IsAutoVersionSelector(ref) || frontend.IsExplicitVersionSlotSelector(ref) || isReleaseChoice(ref) {
		return frontend.ReleaseVariant{}, false
	}
	for _, v := range versions {
		if !v.Auto && frontend.IsExplicitVersionSlotSelector(v.ID) && versionPartIdentity(v) == ref {
			return v, true
		}
	}
	return frontend.ReleaseVariant{}, false
}

func slotRef(t *frontend.Title, v frontend.ReleaseVariant) frontend.VariantRef {
	return frontend.VariantRef{Key: t.Key, ReleaseID: versionPartIdentity(v)}
}

func (s *Server) variantRefs(t *frontend.Title, versions []frontend.ReleaseVariant) []frontend.VariantRef {
	var refs []frontend.VariantRef
	if s.variantIDs != nil {
		for _, v := range versions {
			if !v.Auto {
				refs = append(refs, slotRef(t, v))
			}
		}
	}
	return refs
}

func (s *Server) variantMediaID(t *frontend.Title, v frontend.ReleaseVariant, ids map[frontend.VariantRef]int64) int64 {
	if v.Auto || s.variantIDs == nil {
		return int64(t.Key)
	}
	return ids[slotRef(t, v)]
}

func (s *Server) variantIDsFor(ctx context.Context, refs []frontend.VariantRef) (map[frontend.VariantRef]int64, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	ids, err := s.variantIDs.shared.ReadIDs(ctx, refs)
	if err != nil {
		return nil, err
	}
	if ids == nil {
		ids = make(map[frontend.VariantRef]int64, len(refs))
	}
	for _, ref := range refs {
		if ids[ref] == 0 {
			id := unboundVariantPartID(ref)
			s.variantIDs.rememberUnbound(ref, id)
			ids[ref] = id
		}
	}
	return ids, nil
}

// outsideJoinWait bounds a detail render's join of work that reaches
// outside the server: a probe flight already reading the source, version
// discovery joining an in-flight indexer search. The page renders without
// it (estimated tracks, the published menu) and the work finishes behind.
// Local reads never take a deadline.
const outsideJoinWait = 250 * time.Millisecond

func (s *Server) renderVariantIDs(ctx context.Context, pr *Request, refs []frontend.VariantRef) (map[frontend.VariantRef]int64, error) {
	ids, err := s.variantIDsFor(ctx, refs)
	if err != nil {
		if pr.episodeBrowse && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			pr.episodeBrowsePartial = true
			if !pr.enrichmentOptional {
				s.log.WarnContext(ctx, "episode versions unavailable for metadata", "err", err)
			}
		} else {
			pr.versionErr = err
		}
	}
	return ids, err
}

// slotMedia is the single projection for configured menus, including hubs.
// Settings choose the fixed identities. A detected language can add an
// offer for a missing language. No release search occurs here.
func (s *Server) slotMedia(ctx context.Context, pr *Request, t *frontend.Title, library string, versions []frontend.ReleaseVariant, ids map[frontend.VariantRef]int64, info frontend.MediaInfo, ps *frontend.PlaySession, resumed resumedVersionResult, stamp int64, streams, batchDetail, searchSummary bool, selectedChapterMedia *frontend.MediaInfo) []model.Media {
	ik := s.playIdentityFor(pr, t.Key)
	now := s.now()
	issuePlayID := !batchDetail || ps != nil || s.playIDs.has(ik)
	streamIK := ik
	if !issuePlayID {
		streamIK = playIdentityKey{}
	}
	var pin pinnedVariants
	if issuePlayID {
		pin = s.playIDs.pinned(ik, ps != nil || s.trackRestarts.pending(ik, now), now)
	}
	selected := pin.selected
	caps := s.clientCapsForKey(pr, t.Key)
	mobileDetail := streams && !batchDetail && pr.catalogueDetailKey == t.Key && clientcaps.AndroidMobile(caps)
	mobileSummary := searchSummary && clientcaps.AndroidMobile(caps)
	mobileQueue := streams && pr.versionFlowKey == t.Key && clientcaps.AndroidMobile(caps)
	var warmRelease string
	if ps == nil && !resumed.ok && pr.User != nil {
		if source, ok := s.playback().(frontend.WarmReleaseProber); ok {
			if warm, id, found := source.WarmProbeRelease(pr.User, caps, t.Key); found {
				info, warmRelease = warm, id
			}
		}
	}
	// Auto plays the release a completed warm-up opened (a detail open, a
	// Play tap or the next-episode warm-up), which can differ from the lead
	// the cached menu names. Auto describes that file with its probed
	// streams; a Plex app that reads the other release's unprobed estimate
	// finds no video and an unknown audio track and asks for a transcode.
	warmAuto := warmRelease != "" && len(versions) > 0 && versions[0].Auto &&
		(versions[0].Release.ID != warmRelease || detailTrackRank(versions[0].Info) < detailTracksVerified)
	if warmAuto && versions[0].Release.ID != warmRelease {
		if j := slices.IndexFunc(versions, func(v frontend.ReleaseVariant) bool { return v.Release.ID == warmRelease }); j > 0 {
			versions = slices.Clone(versions)
			versions[0].Release = versions[j].Release
		}
	}
	var (
		resumedInfo     = resumed.info
		resumedRel      = resumed.rel
		resumedSelector = resumed.selector
		hasResumed      = resumed.ok
		slotInfo        = info
		infoTarget      int64
	)
	lastPlayed := func(release string) int64 {
		if pin.lastMedia != 0 && release != "" && pin.lastRelease == release &&
			slices.ContainsFunc(versions, func(v frontend.ReleaseVariant) bool {
				return s.variantMediaID(t, v, ids) == pin.lastMedia
			}) {
			return pin.lastMedia
		}
		return 0
	}
	var savedMedia int64
	if mobileDetail && hasResumed {
		savedMedia = lastPlayed(resumedRel.ID)
	}
	// After an explicit mobile choice stops, the resumed probe belongs
	// to its admitted row even if Auto also points at the same file.
	stoppedExplicit := ps == nil && savedMedia != 0 && savedMedia != int64(t.Key)
	// Keep a stopped Auto session's tracks from overriding a different,
	// concrete Auto pick the resolver has now probed.
	if ps == nil && hasResumed && !pin.frozen && frontend.IsAutoVersionSelector(resumedSelector) &&
		(savedMedia == 0 || savedMedia == int64(t.Key)) &&
		len(versions) > 0 && versions[0].Release.ID != resumedRel.ID &&
		detailTrackRank(versions[0].Info) == detailTracksVerified {
		hasResumed = false
		info = frontend.MediaInfo{Estimated: true}
		slotInfo = info
	}
	if ps != nil {
		if selected == 0 && mobileDetail && !ps.PreparedOnly && ps.Resolution != nil {
			selected = lastPlayed(ps.Resolution.Release.ID)
		}
		if selected == 0 {
			selected = int64(t.Key)
			if ps.Resolution != nil && !frontend.IsAutoVersionSelector(ps.Resolution.VersionSelector) {
				if mobileDetail {
					if at := playedSlotIndex(versions, ps.Resolution.VersionSelector, ps.Resolution.Release); at >= 0 {
						selected = s.variantMediaID(t, versions[at], ids)
					}
				} else {
					for _, v := range versions {
						if !v.Auto && ((ps.Resolution.Release.ID != "" && v.Release.ID == ps.Resolution.Release.ID) ||
							v.ID == ps.Resolution.VersionSelector) {
							selected = s.variantMediaID(t, v, ids)
							break
						}
					}
				}
			}
		}
		infoTarget = selected
	} else {
		if hasResumed {
			slotInfo = resumedInfo
			explicitSlot := frontend.IsExplicitVersionSlotSelector(resumedSelector)
			if len(versions) > 0 && versions[0].Remembered && (versions[0].Release.ID == resumedRel.ID || !explicitSlot) {
				infoTarget = int64(t.Key)
			} else {
				for _, v := range versions {
					if resumedRel.ID != "" && v.Release.ID == resumedRel.ID {
						infoTarget = s.variantMediaID(t, v, ids)
						break
					}
				}
				if infoTarget == 0 && explicitSlot {
					for _, v := range versions {
						if v.ID == resumedSelector {
							infoTarget = s.variantMediaID(t, v, ids)
							break
						}
					}
				}
				if infoTarget == 0 && !explicitSlot {
					infoTarget = int64(t.Key)
				}
			}
		} else if detailTrackRank(info) == detailTracksVerified && len(versions) > 0 {
			auto := versions[0]
			placeholder := auto.Release.ID == "" || strings.HasPrefix(auto.Release.ID, frontend.VersionSelectorPrefix)
			if warmAuto || (placeholder || auto.Release.ID == warmRelease) && detailTrackRank(auto.Info) < detailTracksVerified {
				infoTarget = int64(t.Key)
			}
		}
		if selected == 0 {
			// A probe from a stopped explicit version can still describe
			// that row. The default action should go through Auto.
			selected = int64(t.Key)
		}
		if mobileDetail && hasResumed {
			if savedMedia != 0 {
				selected, infoTarget = savedMedia, savedMedia
			} else if !frontend.IsAutoVersionSelector(resumedSelector) {
				if at := playedSlotIndex(versions, resumedSelector, resumedRel); at >= 0 {
					selected = s.variantMediaID(t, versions[at], ids)
					infoTarget = selected
				}
			}
		}
	}
	out := make([]model.Media, 0, len(versions))
	usedLabels := make(map[string]bool, len(versions))
	plexWeb := strings.EqualFold(pr.Product, "Plex Web")
	webCopyOnly := s.webVideoEncodeDisabled(pr, caps)
	configuredAuto := len(versions) > 0 && versions[0].ID == frontend.KindAutoVersionID
	compactMenu := len(versions) > 1 && streams &&
		!s.isPluginMusicTitle(ctx, t.Key, t) && t.MediaClass != frontend.MediaClassMusic &&
		compactPlexVersionMenu(pr) &&
		(webCopyOnly || configuredAuto || slices.ContainsFunc(versions, hasVersionAvailability))
	labelPicker := !compactMenu && len(versions) > 1 && streams && !batchDetail && !searchSummary && pr.versionItemKey == t.Key
	var compactEntries []compactPlexMenuEntry
	var bareMKVRows []bareMKVVersion
	if compactMenu {
		compactEntries = make([]compactPlexMenuEntry, 0, len(versions))
	}
	// A plain Play can arrive with exactly the same mediaIndex as an
	// explicit pick. On iOS this can promote a remote tier over a local
	// Auto file. Offer the other slots as picker rows before admission, as
	// on Android Mobile. Keep their IDs, Part keys, source rates and labels.
	// Never reinterpret an incoming selection or change a resumed choice.
	iosLocalAuto := streams && pr.versionItemKey == t.Key && plexIOSClient(pr) &&
		configuredAuto && versions[0].Release.GrantedLocalFile() && !hasResumed &&
		!versions[0].Remembered && pin.admittedRelease == ""
	mobileAutoOnly := (mobileDetail || mobileQueue || iosLocalAuto) && (ps == nil && !pin.frozen || ps != nil && ps.PreparedOnly) &&
		selected == int64(t.Key) && len(versions) > 1 && configuredAuto
	usedFiles := make(map[string]bool, len(versions))
	appleTV := plexAppleTVClient(pr)
	htmlTV := plexSmartTVClient(pr)
	_, hasReleaseChoices := s.svc().variants.(frontend.ReleaseChoiceSource)
	stored := selection{}
	if streams {
		stored = s.selections.get(pr.User.ID, int64(t.Key))
	}
	probedRelease := ""
	if ps != nil && ps.Resolution != nil {
		probedRelease = ps.Resolution.Release.ID
	} else if hasResumed {
		probedRelease = resumedRel.ID
	}
	probed := detailTrackRank(slotInfo) == detailTracksVerified
	// A row for the file Auto presents (an exact pick the viewer made, which
	// Auto now presents, or a configured row for that file) is described as
	// fully as Auto: any client that lands on it plays that same file. Plex
	// Web resumes a kept mediaIndex only on a fully described Media, so an
	// exact pick resumes on its own row. The description depends on the
	// row's file only, not on whether a session is live.
	var autoFile frontend.Release
	if len(versions) > 0 && versions[0].Auto && versions[0].Release.ID != "" && !placeholderSlot(versions[0]) &&
		!strings.HasPrefix(versions[0].Release.ID, frontend.VersionSelectorPrefix) {
		autoFile = versions[0].Release
	}
	autoFileRow := func(v frontend.ReleaseVariant) bool {
		return autoFile.ID != "" && !v.Auto && frontend.VersionSlotLanguage(v.ID) == "" &&
			v.Release.ID != "" && quality.SameReleaseCopy(v.Release, autoFile)
	}
	autoInfo := frontend.MediaInfo{Estimated: true}
	// autoRate is the rate the Auto Media advertises. Plex Web's plain Play
	// takes the highest-rate fully described Media when it kept no index;
	// a row heavier than Auto would win it over the viewer's remembered
	// pick or Auto. Such a row is a manual offer there: listed and
	// selectable, never chosen on its own. A pick of it becomes the
	// remembered pick, which Auto then presents.
	autoRate := -1
	for _, v := range versions {
		id := s.variantMediaID(t, v, ids)
		// Home can expose an alternate only after its ID has been published.
		// Detail and playback still admit the full configured menu.
		if id == 0 && buildingHomeScreen(ctx) {
			continue
		}
		listedChoice := isReleaseChoice(v.ID) && (ps == nil || id != selected) && !autoFileRow(v)
		offered := v.Release
		claimed := v.Info
		appliedSlotProbe := false
		// An explicit slot and Auto can refer to the same release. Give
		// Auto its real tracks when that release was probed through the
		// explicit slot. A different Auto pick keeps its own facts.
		sameRelease := probedRelease != "" && v.Release.ID == probedRelease
		if sameRelease && ps != nil && ps.Resolution != nil {
			sameRelease = v.Release.SelectedFileScope() == ps.Resolution.Release.SelectedFileScope()
		} else if sameRelease && hasResumed {
			sameRelease = v.Release.SelectedFileScope() == resumedRel.SelectedFileScope()
		}
		playedSlot := id == infoTarget && (probed || (ps != nil && (!sameRelease || v.Info.Estimated)))
		// A saved Auto probe can fill the unresolved Auto row. A cold
		// explicit slot can show its own saved probe until it has a pick.
		resumedSlot := ps == nil && hasResumed && placeholderSlot(v)
		playedDetail := mobileDetail && !v.Auto && hasResumed && id == selected && id == infoTarget
		playedSlot = playedSlot && (ps != nil || !hasResumed || sameRelease || resumedSlot || playedDetail)
		resumedAuto := resumedSlot && streams && !batchDetail && pr.versionItemKey == t.Key &&
			frontend.IsAutoVersionSelector(resumedSelector)
		probedAuto := v.Auto && probed && !stoppedExplicit && (sameRelease || resumedAuto)
		if playedSlot || probedAuto {
			v.Info = slotInfo
			appliedSlotProbe = probed && slotInfo.Video() != nil
			if ps != nil && ps.Resolution != nil && (ps.Resolution.Release.Name != "" || ps.Resolution.Release.Info.Height > 0) {
				v.Release = ps.Resolution.Release
			} else if ps == nil && hasResumed && (resumedRel.Name != "" || resumedRel.Info.Height > 0) {
				if playedDetail || v.Release.ID == "" || strings.HasPrefix(v.Release.ID, frontend.VersionSelectorPrefix) || v.Release.ID == resumedRel.ID {
					v.Release = resumedRel
				}
			}
		}
		if v.Auto {
			autoInfo = v.Info
		} else if v.Info.Estimated && !autoInfo.Estimated && autoFileRow(v) {
			// The same file as Auto: the same file facts.
			v.Info = autoInfo
		}
		probedVideo := !v.Info.Estimated && v.Info.Video() != nil
		if probedVideo && v.Info.Size > 0 && v.Release.Size <= 0 {
			v.Release.Size = v.Info.Size
		}
		labelVariant := v
		// An explicit torrent slot describes the advertised release, which
		// may be a pack. Keep the offered size if playback refreshed the
		// same release. The Part still uses the selected file's probe.
		if v.Release.Protocol == frontend.ProtocolTorrent && frontend.IsExplicitVersionSlotSelector(v.ID) && v.Release.Size > 0 {
			if offered.ID == v.Release.ID && offered.Size > 0 {
				labelVariant.Release.Size = offered.Size
			}
			labelVariant.Info.Size, labelVariant.Info.FileSize = 0, 0
		}
		bareLabel := v.Label == "" || !strings.Contains(v.Label, " · ")
		if probedVideo && !v.FixedLabel && !isReleaseChoice(v.ID) &&
			(appliedSlotProbe || bareLabel || probeDisagrees(claimed, v.Info)) {
			labelVariant.Label = probedVariantTitle(v.Auto, labelVariant.Release, claimed, labelVariant.Info)
		}
		label := quality.VariantLabel(labelVariant)
		// Plex apps choose a Media on their own for the main Play action, by
		// its file facts, and send it exactly like a Watch Version pick.
		// Listed release choices and versions that cannot start now get the
		// cold-slot shape until admission on other clients, with display
		// resolution and bitrate supplied separately. HTML TV apps
		// need the facts to build MediaVersion. Plex Web also hides
		// unverified alternatives, and Apple TV hides above-ceiling offers.
		playbackFacts := v.PlaybackFacts()
		coldWebOffer := plexWeb && (playbackFacts.Estimated || !playbackFacts.HasPlayableMedia())
		webPickerOnly := webCopyOnly && streams && !v.Auto && id != selected &&
			(coldWebOffer || v.Availability == frontend.VersionUnavailable)
		// A row for Auto's file plays what Auto plays, so it is never a
		// manual-only offer once that file's facts are known.
		autoFacts := autoFileRow(v) && !playbackFacts.Estimated && playbackFacts.HasPlayableMedia()
		heavierThanAuto := plexWeb && !v.Auto && autoRate >= 0 && !autoFileRow(v) &&
			plexVersionDisplayMedia(v, t.Runtime).BitrateKbps > autoRate
		manualOffer := listedChoice || (!v.Auto && id != selected && !autoFacts && (coldWebOffer || heavierThanAuto || (appleTV && v.AboveProfileLimit) ||
			(!htmlTV && manualOnlyOffer(v, playbackFacts))))
		mobileManual := mobileAutoOnly && !v.Auto
		manualOffer = manualOffer || mobileManual
		// ReleaseChoiceSource appends the extra picker offers after the
		// configured slots. Keep their labels and IDs, and reserve file facts
		// for the chosen offer once it is admitted. Android ranks those facts
		// for Watch even when a different Media is marked selected.
		pickerOnly := hasReleaseChoices && listedChoice && id != selected
		mobileFacts := !mobileManual && !pickerOnly && (mobileDetail || mobileSummary || mobileQueue) && v.Release.ID != "" && !placeholderSlot(v)
		if mobileFacts {
			v.Info = s.mobileReleaseFacts(t, v, pr)
		}
		catalogueDetail := streams && !batchDetail && pr.catalogueDetailKey == t.Key && v.Auto
		firstPlaceholderIndex := -1
		if catalogueDetail {
			v.Info, firstPlaceholderIndex = catalogueDetailEstimate(t, v.Info, v.Release.Info)
		}
		raw := v.Info
		unbound := unboundPlexAlternative(v)
		file := libpath.DistinctMediaFile(displayPartFile(t, library, v), usedFiles)
		if !streams && !mobileSummary && v.Info.Estimated {
			// Older estimates may carry a planning rate without marking it
			// synthetic. List rows need evidence from the file or release.
			v.Info.SyntheticBitrate = true
		}
		v.Info = plexVersionDisplayMedia(v, t.Runtime)
		if mobileDetail || mobileSummary {
			// Older providers convey the mapped file rate in their media
			// facts, even when it is flagged as synthetic. Configured menus
			// use only a source rate or a rate derived from source bytes.
			if v.Info.BitrateKbps == 0 && mobileFacts && !configuredAuto {
				v.Info.BitrateKbps = raw.BitrateKbps
			}
			if video := v.Info.Video(); video != nil && video.Codec == "" && raw.Video() != nil {
				v.Info.Streams = slices.Clone(v.Info.Streams)
				v.Info.Video().Codec = raw.Video().Codec
			}
		}
		externalFacts := v.Info
		if unbound {
			v.Info = frontend.MediaInfo{Estimated: true, Duration: v.Info.Duration}
		} else if webPickerOnly {
			// A concrete manual offer still has a source rate even when
			// Web must not use its stream and container facts for Auto.
			v.Info = frontend.MediaInfo{Estimated: true, Duration: v.Info.Duration, BitrateKbps: v.Info.BitrateKbps}
		} else if manualOffer && !mobileFacts {
			// The display projection already removes planning rates. Keep
			// any independently known source rate on the picker row.
			v.Info = frontend.MediaInfo{Estimated: true, Duration: v.Info.Duration, BitrateKbps: v.Info.BitrateKbps}
		} else if htmlTV {
			v.Info = s.tvVersionInfo(ctx, t, caps, v.Info, v.Release.Info.Height, !v.Auto)
		}
		v.Info = variantInfoForClient(v.Info, caps)
		if v.ID == frontend.MoreVersionsSelector && placeholderSlot(v) {
			label = quality.MoreVersionsLabel(pr.RowLocale)
		}
		m := buildMediaVariant(t, v, stamp, id, file, label)
		if externalFacts.ExternalProbe {
			m.Part[0].Size = externalFacts.FileSize
		}
		if !unbound && !listedChoice && !plexWeb && streams && !batchDetail && pr.versionItemKey == t.Key && !v.Auto && m.VideoResolution == "" {
			// A named slot needs a resolution for the picker subtitle even
			// when its dimensions and streams are withheld until admission.
			if video := claimed.Video(); video != nil {
				m.VideoResolution = videoResolution(video.Width, video.Height)
			}
			if m.VideoResolution == "" {
				m.VideoResolution = videoResolution(0, v.Release.Info.Height)
			}
		}
		if !streams && !mobileSummary && v.Info.Estimated {
			// A list row: a picked release reports what its name and size
			// claim; a cold slot (no release yet) claims nothing.
			var claim *frontend.Release
			if !manualOffer && v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, frontend.VersionSelectorPrefix) {
				claim = &v.Release
			}
			bitrate := m.Bitrate
			unprobedListMedia(&m, t, claim, htmlTV)
			if m.Bitrate == 0 {
				// The display rate can come from a selected file's size or
				// a release name or cached offer behind a lightweight slot.
				m.Bitrate = bitrate
			}
			m.Part[0].Bitrate = m.Bitrate
		}
		if unbound || webPickerOnly || mobileManual || listedChoice && !mobileFacts {
			// buildMedia supplies a default MKV container, even for an
			// empty estimate. A manual offer must leave it unset.
			m.Container = ""
			m.Part[0].Container = ""
		}
		if !mobileDetail && len(versions) == 1 && streams && !batchDetail && pr.versionItemKey == t.Key {
			m.Part[0].Bitrate = 0
		}
		if streams {
			if issuePlayID {
				m.Part[0].Key = s.playIDs.partKey(ik, m.ID, m.Part[0].Key, now)
			}
		}
		if !unbound && (mobileFacts || streams && externalFacts.ExternalProbe || !listedChoice && (streams || !v.Info.Estimated && (playedSlot || probedAuto))) {
			facts := v.Info
			if externalFacts.ExternalProbe {
				facts = variantInfoForClient(externalFacts, caps)
			}
			if streams && (!manualOffer || !facts.Estimated) {
				facts = s.withCachedSidecars(ctx, pr.User, t, facts, &v.Release)
			}
			var active *frontend.PlaySession
			if id == infoTarget || probedAuto {
				active = ps
			}
			slotSelection := stored
			if !streams {
				slotSelection = s.selections.get(pr.User.ID, int64(t.Key))
			}
			if active == nil && !slotSelection.audioSet {
				selector := v.ID
				if v.Auto && sameRelease {
					selector = resumedSelector
				}
				slotSelection = languageVersionSelection(slotSelection, facts, selector)
			}
			sel := resolveSelection(slotSelection, facts)
			if !mobileSummary {
				sel = s.mediaTrackSelection(ctx, pr, t, active, facts, slotSelection)
			}
			if streams && !batchDetail && !searchSummary && id == selected && pr.versionItemKey == t.Key {
				facts, sel = s.projectSourceTrackRow(ctx, pr, t, facts, v.Release, active, sel, slotSelection.subtitleSet)
			}
			ik := streamIK
			if !streams {
				ik = playIdentityKey{}
			}
			m.Part[0].Stream = s.metadataStreams(t, ik, m.ID, facts, sel, pr, catalogueDetail, firstPlaceholderIndex, mobileFacts && facts.Estimated)
			if !externalFacts.ExternalProbe || !manualOffer {
				projectSelectedAudio(&m, facts, sel, s.audioLanguages(pr.User), pr)
			}
		}
		if id == selected {
			m.Selected = model.Ptr(true)
			m.Part[0].Selected = model.Ptr(true)
			if selectedChapterMedia != nil && !v.Info.Estimated && len(v.Info.Chapters) > 0 {
				*selectedChapterMedia = v.Info
			}
		}
		if v.Auto {
			autoRate = m.Bitrate
		}
		if labelPicker && isBareMKVVersion(&m, labelVariant) {
			bareMKVRows = append(bareMKVRows, bareMKVVersion{len(out), labelVariant})
		} else {
			reserveMediaTitle(&m, usedLabels)
		}
		applyMediaEdition(&m, label, labelVariant.MenuEdition)
		if compactMenu {
			if probedVideo && !labelVariant.FixedLabel && !listedChoice {
				labelVariant.Release.Info = probedReleaseInfo(labelVariant.Release, claimed, labelVariant.Info)
			}
			compactEntries = append(compactEntries, compactPlexMenuEntry{
				variant:             labelVariant,
				raw:                 raw,
				labelResolutionOnly: webPickerOnly,
			})
		} else {
			omitUnknownVersionStreamRates(&m)
		}
		out = append(out, m)
	}
	if compactMenu {
		applyCompactPlexVersionMenu(pr, t.Key, out, compactEntries)
	} else if labelPicker {
		distinguishBareMKVVersions(out, bareMKVRows)
	}
	// A settings list is issued only by detail/queue. Hubs and batch lookups
	// project the same configured slots without creating per-client flow rows.
	if streams && issuePlayID {
		s.playIDs.issueConfiguredSlots(ik, versions, now)
	}
	return out
}

// plexAppleTVClient identifies the official Plex Apple TV / tvOS player.
func plexAppleTVClient(pr *Request) bool {
	if pr == nil {
		return false
	}
	product := strings.ToLower(strings.TrimSpace(pr.Product))
	platform := strings.ToLower(strings.TrimSpace(pr.Platform))
	return product == "plex for apple tv" || (product == "plex" && platform == "tvos")
}

// plexNativePickerClient identifies Bedrock and native mobile/TV players that
// append "- <videoResolution>" on the left and "<bitrate> • <codec>" on the right.
func plexNativePickerClient(pr *Request) bool {
	if pr == nil {
		return false
	}
	return plexAndroidClient(pr) || plexIOSClient(pr) || plexAppleTVClient(pr) ||
		strings.EqualFold(strings.TrimSpace(pr.Product), "Plex for Meta Quest")
}

// plexDesktopWebClient identifies Plex desktop and HTPC shells built on the
// Plex Web UI bundle.
func plexDesktopWebClient(pr *Request) bool {
	if pr == nil {
		return false
	}
	product := strings.ToLower(strings.TrimSpace(pr.Product))
	switch product {
	case "plex for windows", "plex for mac", "plex for macos", "plex for linux",
		"plex desktop", "plex media player", "plex htpc":
		return true
	}
	return strings.HasPrefix(product, "plex htpc")
}

// plexWebPickerClient identifies Plex Web and web-shell desktop players that
// omit missing bitrates cleanly rather than formatting them as "0 Kps".
func plexWebPickerClient(pr *Request) bool {
	return browserClient(pr) || plexDesktopWebClient(pr)
}

// plexClientAppendsResolution reports whether the requesting Plex client's own
// Watch Version / Play Version menu renders Media.videoResolution itself.
func plexClientAppendsResolution(pr *Request) bool {
	return plexNativePickerClient(pr) || plexWebPickerClient(pr) || plexSmartTVClient(pr)
}

// compactPlexVersionMenu enables compact, phone-budgeted Watch Version labels
// for identified Plex clients while preserving Plezy, library tools, and
// anonymous legacy test fixtures.
func compactPlexVersionMenu(pr *Request) bool {
	if pr == nil || plezyClient(pr) || libraryToolClient(pr) {
		return false
	}
	return plexClientAppendsResolution(pr) ||
		strings.TrimSpace(pr.Product) != "" ||
		strings.TrimSpace(pr.Platform) != "" ||
		strings.TrimSpace(pr.ProfileName) != ""
}

func (s *Server) webVideoEncodeDisabled(pr *Request, caps frontend.ClientCaps) bool {
	if !strings.EqualFold(pr.Product, "Plex Web") {
		return false
	}
	transcode := s.cfg().Transcode
	return caps.NoVideoTranscode || transcode.VideoTranscodingOff() || transcode.VideoEncodeBlocked()
}

type compactPlexMenuEntry struct {
	variant             frontend.ReleaseVariant
	raw                 frontend.MediaInfo
	labelResolutionOnly bool
}

func unboundPlexAlternative(v frontend.ReleaseVariant) bool {
	return frontend.IsSameQualityAlternative(v.ID) && placeholderSlot(v) && v.Release.Info.Height == 0
}

func applyCompactPlexVersionMenu(pr *Request, key frontend.RatingKey, media []model.Media, entries []compactPlexMenuEntry) {
	if len(entries) == 0 || len(media) < len(entries) {
		return
	}
	appendsRes := plexClientAppendsResolution(pr)
	nativePicker := plexNativePickerClient(pr)
	webPicker := plexWebPickerClient(pr)
	plexWeb := pr != nil && strings.EqualFold(pr.Product, "Plex Web")
	// iOS queues carry full source titles alongside the picker label.
	iosQueue := plexIOSClient(pr) && pr.versionFlowKey == key && pr.catalogueDetailKey != key

	rows := make([]quality.VersionMenuRow, len(entries))
	for i, entry := range entries {
		m := &media[i]
		v := entry.variant
		if unboundPlexAlternative(v) {
			rows[i] = quality.VersionMenuRow{Variant: v}
			continue
		}
		resolution := ""
		if video := v.Info.Video(); !v.Info.Estimated && video != nil {
			resolution = videoResolution(video.Width, video.Height)
		}
		if !placeholderSlot(v) && v.Release.Info.Height == 0 && v.Release.Name != "" {
			v.Release.Info.Height = quality.VersionReleaseInfo(v.Release.Name).Height
		}
		if resolution == "" {
			resolution = videoResolution(0, v.Release.Info.Height)
		}
		if resolution == "" {
			resolution = m.VideoResolution
		}
		if resolution == "" && nativePicker {
			// The native pickers otherwise append an empty resolution suffix.
			resolution = "unknown"
		}
		m.VideoResolution = resolution
		if entry.labelResolutionOnly || (resolution == "4k" && plexWeb && !v.Auto &&
			placeholderSlot(v) && v.Info.Estimated && !v.Info.HasPlayableMedia()) {
			// Web can show the tier in the title without using it for playback.
			m.VideoResolution = ""
		}
		if (v.Availability == "" || v.Availability == frontend.VersionFetch) && v.Release.GrantedLocalFile() {
			v.Availability = frontend.VersionInstant
		}
		if !webPicker && m.Bitrate <= 0 {
			if rate := fallbackPlexVersionBitrateKbps(v, entry.raw, resolution, m.Duration); rate > 0 {
				m.Bitrate = rate
				if len(m.Part) > 0 {
					m.Part[0].Bitrate = rate
				}
			}
		}
		suffix := ""
		if appendsRes && m.VideoResolution != "" && m.VideoResolution != "unknown" {
			suffix = m.VideoResolution
		}
		rows[i] = quality.VersionMenuRow{
			Variant:          v,
			ResolutionSuffix: suffix,
		}
	}

	labels := quality.CompactVersionMenuLabels(rows, pr.RowLocale)
	for i, label := range labels {
		m := &media[i]
		setCompactPlexMediaTitle(m, label, iosQueue)
		omitUnknownVersionStreamRates(m)
	}
}

func setCompactPlexMediaTitle(m *model.Media, label string, iosQueue bool) {
	if iosQueue {
		if label == "" {
			m.Extra = slices.DeleteFunc(m.Extra, func(a model.Attr) bool {
				return a.Name == "displayTitle"
			})
			return
		}
		for i := range m.Extra {
			if m.Extra[i].Name == "displayTitle" {
				m.Extra[i].Value = label
				return
			}
		}
		m.Extra = append(m.Extra, model.A("displayTitle", label))
		return
	}
	if label == "" {
		m.Extra = slices.DeleteFunc(m.Extra, func(a model.Attr) bool {
			return a.Name == "title" || a.Name == "displayTitle"
		})
		return
	}
	hasTitle := false
	for i := range m.Extra {
		if m.Extra[i].Name == "title" {
			hasTitle = true
		}
		if m.Extra[i].Name == "title" || m.Extra[i].Name == "displayTitle" {
			m.Extra[i].Value = label
		}
	}
	if !hasTitle {
		m.Extra = append(m.Extra, model.A("title", label))
	}
}

func fallbackPlexVersionBitrateKbps(v frontend.ReleaseVariant, raw frontend.MediaInfo, resolution string, durationMs int64) int {
	if v.CachedDisplayBitrateKbps > 0 {
		return v.CachedDisplayBitrateKbps
	}
	if !placeholderSlot(v) && durationMs > 0 {
		if rate := v.DisplayBitrateKbps(time.Duration(durationMs) * time.Millisecond); rate > 0 {
			return rate
		}
	}
	if !placeholderSlot(v) && raw.BitrateKbps > 0 {
		if !raw.SyntheticBitrate {
			return raw.BitrateKbps
		}
		if video := raw.Video(); video != nil && videoResolution(video.Width, video.Height) == resolution {
			return raw.BitrateKbps
		}
	}
	return quality.TypicalVersionBitrateKbps(v, resolution)
}

// The saved selector identifies a logical slot even if its current pick has
// changed. A concrete release choice can also be listed under a slot.
func playedSlotIndex(versions []frontend.ReleaseVariant, selector string, release frontend.Release) int {
	if at := slices.IndexFunc(versions, func(v frontend.ReleaseVariant) bool {
		return !v.Auto && (v.ID == selector || isReleaseChoice(v.ID) && v.ID == releaseChoicePrefix+selector)
	}); at >= 0 {
		return at
	}
	return slices.IndexFunc(versions, func(v frontend.ReleaseVariant) bool {
		return !v.Auto && release.ID != "" && v.Release.ID == release.ID &&
			v.Release.SelectedFileScope() == release.SelectedFileScope()
	})
}

func (s *Server) mobileReleaseFacts(t *frontend.Title, v frontend.ReleaseVariant, pr *Request) frontend.MediaInfo {
	info := v.Info
	video := info.Video()
	needsTracks := info.Estimated && (video == nil || video.Codec == "" || info.SyntheticVideoCodec ||
		!slices.ContainsFunc(info.Streams, func(st frontend.StreamInfo) bool { return st.Type == "audio" && st.Codec != "" }))
	needsRate := v.DisplayBitrateKbps(t.Runtime) <= 0 && info.BitrateKbps <= 0
	if !needsTracks && !needsRate && info.Container != "" {
		return info
	}
	if source, ok := s.svc().variants.(frontend.ReleaseMediaEstimator); ok {
		estimate := source.EstimateReleaseMedia(t, v.Release, s.audioLanguages(pr.User))
		if needsTracks && estimate.Video() != nil {
			info.Streams = estimate.Streams
			info.SyntheticVideoCodec = estimate.SyntheticVideoCodec
		}
		if needsRate {
			for _, st := range info.Streams {
				info.BitrateKbps += max(0, st.BitrateKbps)
			}
			if info.Estimated || info.BitrateKbps <= 0 {
				info.BitrateKbps, info.SyntheticBitrate = estimate.BitrateKbps, estimate.SyntheticBitrate
			}
		}
		if info.Container == "" {
			info.Container = estimate.Container
		}
	}
	return info
}

// Configured slots are not discovery snapshots. Their stable identities come
// from settings, while labels and current source facts may be refreshed.
func (p *playIdentities) issueConfiguredSlots(k playIdentityKey, vs []frontend.ReleaseVariant, now time.Time) {
	if !k.valid() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entryLocked(k, now)
	if e == nil {
		return
	}
	if e.frozen && e.configured && e.resolved {
		return
	}
	e.variants = cloneVariants(playbackVersionRows(vs))
	e.configured = true
	e.resolved = true
	e.at = now
}

// extendFrozenAutoSlots completes the picker of a client that started on
// Auto with no other issued Media indices. A concurrent render may win.
func (p *playIdentities) extendFrozenAutoSlots(k playIdentityKey, tail []frontend.ReleaseVariant) []frontend.ReleaseVariant {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.m[k]
	if e == nil || !e.frozen || e.admitting != 0 || !e.configured || !e.resolved ||
		len(e.variants) == 0 || !e.variants[0].Auto {
		return nil
	}
	if len(e.variants) == 1 {
		e.variants = orderPlexVersionMenu(append(e.variants, cloneVariants(tail)...))
	}
	return cloneVariants(e.variants)
}
