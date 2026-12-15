package plex

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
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

type slotMediaRender func(map[frontend.VariantRef]int64) []model.Media

// slotMediaPage collects the exact pairs used by a rendered page, then
// finishes each row with the durable IDs assigned in that batch.
type slotMediaPage struct {
	refs   []frontend.VariantRef
	finish []func(map[frontend.VariantRef]int64)
}

func (s *Server) finishSlotPage(ctx context.Context, pr *Request, page *slotMediaPage) {
	if page == nil || len(page.refs) == 0 || pr.versionErr != nil {
		return
	}
	ids, err := s.variantIDsFor(ctx, page.refs)
	if err != nil {
		pr.versionErr = err
		return
	}
	for _, finish := range page.finish {
		finish(ids)
	}
}

func slotRef(t *frontend.Title, v frontend.ReleaseVariant) frontend.VariantRef {
	return frontend.VariantRef{Key: t.Key, ReleaseID: versionIdentity(v)}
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
	return s.variantIDs.shared.IDsFor(ctx, refs)
}

// slotMedia is the single projection for configured menus, including hubs.
// Settings choose the fixed identities. A detected language can add an
// offer for a missing language. No release search occurs here.
func (s *Server) slotMedia(ctx context.Context, pr *Request, t *frontend.Title, library string, versions []frontend.ReleaseVariant, ids map[frontend.VariantRef]int64, info frontend.MediaInfo, ps *frontend.PlaySession, resumed resumedVersionResult, stamp int64, streams, batchDetail bool, selectedChapterMedia *frontend.MediaInfo) []model.Media {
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
	var warmRelease string
	if ps == nil && !resumed.ok && pr.User != nil {
		if source, ok := s.playback().(frontend.WarmReleaseProber); ok {
			if warm, id, found := source.WarmProbeRelease(pr.User, caps, t.Key); found {
				info, warmRelease = warm, id
			}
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
	// Keep a stopped Auto session's tracks from overriding a different,
	// concrete Auto pick the resolver has now probed.
	if ps == nil && hasResumed && !pin.frozen && frontend.IsAutoVersionSelector(resumedSelector) &&
		len(versions) > 0 && versions[0].Release.ID != resumedRel.ID &&
		!versions[0].Info.Estimated && versions[0].Info.HasPlayableMedia() {
		hasResumed = false
		info = frontend.MediaInfo{Estimated: true}
		slotInfo = info
	}
	if ps != nil {
		if selected == 0 {
			selected = int64(t.Key)
			if ps.Resolution != nil {
				for _, v := range versions {
					if (ps.Resolution.Release.ID != "" && v.Release.ID == ps.Resolution.Release.ID) ||
						(!frontend.IsAutoVersionSelector(ps.Resolution.VersionSelector) && v.ID == ps.Resolution.VersionSelector) {
						selected = s.variantMediaID(t, v, ids)
						break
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
		} else if !info.Estimated && info.HasPlayableMedia() && len(versions) > 0 {
			auto := versions[0]
			placeholder := auto.Release.ID == "" || strings.HasPrefix(auto.Release.ID, frontend.VersionSelectorPrefix)
			if (placeholder || auto.Release.ID == warmRelease) && (auto.Info.Estimated || !auto.Info.HasPlayableMedia()) {
				infoTarget = int64(t.Key)
			}
		}
		if selected == 0 {
			// A probe from a stopped explicit version can still describe
			// that row. The default action should go through Auto.
			selected = int64(t.Key)
		}
	}
	out := make([]model.Media, 0, len(versions))
	usedLabels := make(map[string]bool, len(versions))
	usedFiles := make(map[string]bool, len(versions))
	appleTV := strings.EqualFold(pr.Product, "Plex for Apple TV")
	plexWeb := strings.EqualFold(pr.Product, "Plex Web")
	htmlTV := plexSmartTVClient(pr)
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
	probed := !slotInfo.Estimated && slotInfo.HasPlayableMedia()
	for _, v := range versions {
		id := s.variantMediaID(t, v, ids)
		listedChoice := isReleaseChoice(v.ID) && (ps == nil || id != selected)
		claimed := v.Info
		appliedSlotProbe := false
		// An explicit slot and Auto can refer to the same release. Give
		// Auto its real tracks when that release was probed through the
		// explicit slot. A different Auto pick keeps its own facts.
		sameRelease := probedRelease != "" && v.Release.ID == probedRelease
		playedSlot := id == infoTarget && (probed || (ps != nil && (!sameRelease || v.Info.Estimated)))
		probedAuto := v.Auto && sameRelease && probed
		if playedSlot || probedAuto {
			v.Info = slotInfo
			appliedSlotProbe = probed && slotInfo.Video() != nil
			if ps != nil && ps.Resolution != nil && (ps.Resolution.Release.Name != "" || ps.Resolution.Release.Info.Height > 0) {
				v.Release = ps.Resolution.Release
			} else if ps == nil && hasResumed && (resumedRel.Name != "" || resumedRel.Info.Height > 0) {
				if v.Release.ID == "" || strings.HasPrefix(v.Release.ID, frontend.VersionSelectorPrefix) || v.Release.ID == resumedRel.ID {
					v.Release = resumedRel
				}
			}
		}
		// The pinned menu keeps the same sources. A single-item request
		// can still refresh Auto's facts from a probe for that source.
		if v.Auto && v.Info.Estimated && pin.frozen && streams && !batchDetail && pr.versionItemKey == t.Key {
			if cache, ok := s.playback().(frontend.CachedVariantPlayback); ok {
				cached := cache.WithCachedVariantInfo(ctx, pr.User, t, []frontend.ReleaseVariant{v})
				if len(cached) == 1 && !cached[0].Info.Estimated && cached[0].Info.HasPlayableMedia() {
					v.Info = cached[0].Info
					appliedSlotProbe = v.Info.Video() != nil
				}
			}
		}
		if !v.Info.Estimated && v.Info.Video() != nil {
			if v.Info.Size > 0 && v.Release.Size <= 0 {
				v.Release.Size = v.Info.Size
			}
			bareLabel := v.Label == "" || !strings.Contains(v.Label, " · ")
			if !v.FixedLabel && !isReleaseChoice(v.ID) && (appliedSlotProbe || bareLabel || probeDisagrees(claimed, v.Info)) {
				v.Label = probedVariantTitle(v.Auto, v.Release, claimed, v.Info)
			}
		}
		// Plex apps choose a Media on their own for the main Play action, by
		// its file facts, and send it exactly like a Watch Version pick.
		// Listed release choices and versions that cannot start now get the
		// cold-slot shape until admission on other clients, with display
		// resolution and bitrate supplied separately. HTML TV apps
		// need the facts to build MediaVersion. Plex Web also hides
		// unverified alternatives, and Apple TV hides above-ceiling offers.
		coldWebOffer := plexWeb && (v.Info.Estimated || !v.Info.HasPlayableMedia())
		manualOffer := listedChoice || (!v.Auto && id != selected && (coldWebOffer || (appleTV && v.AboveProfileLimit) ||
			(!htmlTV && manualOnlyOffer(v, v.Info))))
		file := libpath.DistinctMediaFile(displayPartFile(t, library, v), usedFiles)
		if manualOffer {
			v.Info = frontend.MediaInfo{Estimated: true, Duration: v.Info.Duration, BitrateKbps: v.DisplayBitrateKbps(t.Runtime)}
		} else if htmlTV {
			v.Info = s.tvVersionInfo(ctx, t, caps, v.Info)
		}
		v.Info = variantInfoForClient(v.Info, caps)
		if v.ID == frontend.MoreVersionsSelector && placeholderSlot(v) {
			v.Label = quality.MoreVersionsLabel(pr.RowLocale)
		}
		m := buildMediaVariant(t, v, stamp, id, file)
		if !listedChoice && !plexWeb && streams && !batchDetail && pr.versionItemKey == t.Key && !v.Auto && m.VideoResolution == "" {
			// A named slot needs a resolution for the picker subtitle even
			// when its dimensions and streams are withheld until admission.
			if video := claimed.Video(); video != nil {
				m.VideoResolution = videoResolution(video.Width, video.Height)
			}
			if m.VideoResolution == "" {
				m.VideoResolution = videoResolution(0, v.Release.Info.Height)
			}
		}
		if !streams && v.Info.Estimated {
			// A list row: a picked release reports what its name and size
			// claim; a cold slot (no release yet) claims nothing.
			var claim *frontend.Release
			if !manualOffer && v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, frontend.VersionSelectorPrefix) {
				claim = &v.Release
			}
			unprobedListMedia(&m, t, claim, htmlTV)
		}
		if listedChoice {
			// The release label carries the picture quality and size for
			// the picker. Media attributes also feed automatic selection.
			m.Bitrate = 0
			m.Container = ""
			m.Part[0].Container = ""
		} else if manualOffer && coldWebOffer {
			// Plex Web hides unverified offers when they carry no file facts.
			m.Bitrate = 0
		} else if streams {
			// Only the version picker needs a rate; list rows claim nothing
			// for a cold slot.
			s.fillVersionBitrate(ctx, t, v, &m)
		}
		if streams {
			if issuePlayID {
				m.Part[0].Key = s.playIDs.partKey(ik, m.ID, m.Part[0].Key, now)
			}
		}
		if streams && !listedChoice {
			facts := s.withCachedSidecars(ctx, pr.User, t, v.Info, &v.Release)
			var active *frontend.PlaySession
			if id == infoTarget || probedAuto {
				active = ps
			}
			slotSelection := stored
			if active == nil && !slotSelection.audioSet {
				selector := v.ID
				if v.Auto && sameRelease {
					selector = resumedSelector
				}
				slotSelection = languageVersionSelection(slotSelection, facts, selector)
			}
			sel := s.mediaTrackSelection(ctx, pr, t, active, facts, slotSelection)
			m.Part[0].Stream = s.issuedStreams(t.Key, streamIK, m.ID, facts, sel, pr.User, pr)
			projectSelectedAudio(&m, facts, sel, s.audioLanguages(pr.User), pr)
		}
		if id == selected {
			m.Selected = model.Ptr(true)
			m.Part[0].Selected = model.Ptr(true)
			if selectedChapterMedia != nil && !v.Info.Estimated && len(v.Info.Chapters) > 0 {
				*selectedChapterMedia = v.Info
			}
		}
		reserveMediaTitle(&m, usedLabels)
		out = append(out, m)
	}
	// A settings list is issued only by detail/queue. Hubs and batch lookups
	// project the same configured slots without creating per-client flow rows.
	if streams && issuePlayID {
		s.playIDs.issueConfiguredSlots(ik, versions, now)
	}
	return out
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
	e.variants = cloneVariants(vs)
	e.configured = true
	e.resolved = true
	e.at = now
}
