package vela

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/language"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reading"
)

func (i *instance) versionsAvailable() bool {
	return i.host.Editions != nil && i.host.VersionHandles != nil && i.host.Capabilities != nil
}

func (i *instance) negotiatedClient(r *http.Request, dev frontend.Device) (client, bool) {
	if dev.ID != "" {
		k := i.negotiationKey(r, dev.ID)
		i.warmMu.Lock()
		entry, ok := i.warmClients[k]
		i.warmMu.Unlock()
		if ok && time.Since(entry.at) < negotiatedClientTTL {
			return entry.client, true
		}
	}
	return client{Device: device{ID: dev.ID, Name: dev.DeviceName, Platform: dev.Platform, AppVersion: dev.Version}}, false
}

func (i *instance) negotiatedClientFor(r *http.Request, dev frontend.Device) client {
	c, _ := i.negotiatedClient(r, dev)
	return c
}

func (i *instance) versions(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	if !i.versionsAvailable() {
		i.unavailable(w, r)
		return
	}
	k, err := key(r)
	if err != nil {
		problem(w, 404, "not-found", "not_found")
		return
	}
	if k.Kind() == frontend.KindShow || k.Kind() == frontend.KindSeason {
		problem(w, 400, "request", "not_playable")
		return
	}
	dev := requestDevice(r)
	d, err := i.versionItem(r.Context(), v, dev, k)
	if err != nil {
		fail(w, err, r)
		return
	}
	if d.Title.Type == frontend.TypeShow || d.Title.Type == frontend.TypeSeason {
		problem(w, 400, "request", "not_playable")
		return
	}
	if reading.IsBookTitle(d.Title) {
		problemMessage(w, 400, "request", "not_playable", "This title is a book and opens via reading rather than playback.")
		return
	}
	c, negotiated := i.negotiatedClient(r, dev)
	declared, err := i.clientCapabilities(r, v, c)
	if err != nil {
		fail(w, err, r)
		return
	}
	ctx := frontend.WithTitleTrackDetail(r.Context(), d.Title.Key)
	ctx = frontend.WithVersionPicker(ctx, d.Title.Key)
	proj, err := i.titleVersionsProjection(ctx, v, dev, d.Title, declared.Client, activeVersion{intent: versionDeliveryIntent(c, negotiated)})
	if err != nil {
		fail(w, err, r)
		return
	}
	out := object{
		"titleId":           ids.RatingKeyGUID(d.Title.Key),
		"selectedVersionId": proj.selectedVersionID,
		"versions":          proj.versions,
	}
	if proj.rememberedChoice != nil {
		out["rememberedChoice"] = proj.rememberedChoice
	}
	if proj.autoSelectionReason != nil {
		out["autoSelectionReason"] = proj.autoSelectionReason
	}
	cache(w, r, out)
}

func (i *instance) versionItem(ctx context.Context, viewer *frontend.Viewer, dev frontend.Device, key frontend.RatingKey) (frontend.ItemDetail, error) {
	req := frontend.ItemRequest{Viewer: viewer, Device: dev, Key: key, IntroOnly: true}
	if stored, ok := i.host.Experience.(interface {
		StoredItem(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error)
	}); ok && !key.IsPluginKey() && !key.IsLocalPersonalKey() {
		if detail, err := stored.StoredItem(ctx, req); err == nil {
			return detail, nil
		}
	}
	return i.host.Experience.Item(frontend.WithColdDetail(ctx, key), req)
}

func (i *instance) clearVersionChoice(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	vc, hasChoices := i.host.Editions.(frontend.VersionChoices)
	if !i.versionsAvailable() || !hasChoices {
		i.unavailable(w, r)
		return
	}
	var b struct {
		Scope string `json:"scope"`
	}
	if body(r, &b) != nil {
		problem(w, 400, "request", "invalid_request")
		return
	}
	scope := strings.TrimSpace(b.Scope)
	if scope == "" {
		scope = "all"
	}
	if scope != "all" && scope != "title" && scope != "show" {
		problem(w, 400, "request", "invalid_request")
		return
	}
	k, err := key(r)
	if err != nil {
		problem(w, 404, "not-found", "not_found")
		return
	}
	if k.Kind() == frontend.KindSeason {
		problem(w, 400, "request", "not_playable")
		return
	}
	dev := requestDevice(r)
	d, err := i.host.Experience.Item(frontend.WithColdDetail(r.Context(), k), frontend.ItemRequest{Viewer: v, Device: dev, Key: k, IntroOnly: true})
	if err != nil {
		fail(w, err, r)
		return
	}
	if d.Title.Type == frontend.TypeSeason {
		problem(w, 400, "request", "not_playable")
		return
	}
	cleared, err := vc.ClearViewerChoice(r.Context(), v, &d.Title, scope)
	if err != nil {
		fail(w, err, r)
		return
	}
	out := object{
		"cleared":           cleared,
		"titleId":           ids.RatingKeyGUID(d.Title.Key),
		"selectedVersionId": nil,
		"versions":          []object{},
	}
	if d.Title.Type != frontend.TypeShow && d.Title.Key.Kind() != frontend.KindShow {
		c, negotiated := i.negotiatedClient(r, dev)
		declared, err := i.clientCapabilities(r, v, c)
		if err != nil {
			fail(w, err, r)
			return
		}
		proj, err := i.titleVersionsProjection(r.Context(), v, dev, d.Title, declared.Client, activeVersion{intent: versionDeliveryIntent(c, negotiated)})
		if err != nil {
			fail(w, err, r)
			return
		}
		out["selectedVersionId"] = proj.selectedVersionID
		out["versions"] = proj.versions
		if proj.autoSelectionReason != nil {
			out["autoSelectionReason"] = proj.autoSelectionReason
		}
		if proj.rememberedChoice != nil {
			out["rememberedChoice"] = proj.rememberedChoice
		}
	} else if summary, err := vc.ViewerChoiceFor(r.Context(), v, &d.Title); err == nil && summary != nil {
		out["rememberedChoice"] = object{
			"scope":  summary.Scope,
			"active": false,
			"label":  summary.Label,
		}
	}
	send(w, 200, out)
}

type versionsProjection struct {
	sources             []versionHealthRow
	autoSelectionReason object
	selectedVersionID   any
	versions            []object
	rememberedChoice    object
	// playingVersionID and playingLabel name the release an active session
	// reads now (after any failover); unset outside a session.
	playingVersionID any
	playingLabel     string
	stereo3D         *stereo3D
	// cold is true while any slot is still a placeholder (the title's
	// search had not finished when the list was built).
	cold bool
}

// activeVersion is a session's version state: the handle it was admitted
// with ("" for Auto) and the release it reads now, which moves on a failover.
// Release carries at least its ID; Media is the session's media when known.
type activeVersion struct {
	caps         *frontend.ClientCaps
	intent       *frontend.PlayIntent
	autoReason   frontend.AutoSelectionReason
	handle       string
	release      frontend.Release
	releaseName  string
	sourceOrigin string
	media        frontend.MediaInfo
	audio        *int
}

// versionFactFields describe a version's release; an Auto row that is
// playing reports them for the release it plays now.
var versionFactFields = []string{"resolution", "dynamicRange", "videoCodec", "audio", "source", "edition", "sizeBytes", "languages", "durationSeconds", "stereo3d"}

// versionPlanFields are the plan fields attachPlaybackVersions owns.
var versionPlanFields = []string{"selectedVersionId", "versions", "rememberedChoice", "playingVersionId", "playingLabel", "autoSelectionReason", "stereo3d"}

// attachActivePlaybackVersion gives the client the release it just opened
// while the version menu is being built. Handle only the active release here.
func (i *instance) attachActivePlaybackVersion(ctx context.Context, v *frontend.Viewer, dev frontend.Device, item frontend.RatingKey, caps frontend.ClientCaps, active activeVersion, plan object) {
	if active.release.ID == "" || strings.HasPrefix(active.release.ID, "disc:") {
		if active.handle != "" {
			plan["selectedVersionId"] = active.handle
		}
		return
	}
	variant := active.variant()
	plan["selectedVersionId"] = nil
	plan["playingLabel"] = formatVersionItem("", variant, dev.Language)["label"]
	if i.host.VersionHandles == nil {
		return
	}
	caps.Protocol = "vela"
	if dev.ID != "" {
		caps.ClientID = frontend.PlaybackClientID("vela", dev.ID)
	}
	scope := frontend.VersionScope{Viewer: v, Device: dev, Protocol: "vela", Caps: caps}
	handles := i.issueVersionHandles(ctx, scope, item, []frontend.ReleaseVariant{variant})
	if handle := handles[active.release.ID]; handle != "" {
		plan["selectedVersionId"], plan["playingVersionId"] = handle, handle
		if offers, ok := i.host.VersionHandles.(frontend.VersionOfferRecorder); ok {
			offers.RememberVersionOffer(scope, handle, variant)
		}
	}
}

// attachPlaybackVersions sets the plan's version menu and reports whether it
// is still cold (placeholder slots), so the session can refresh it.
func (i *instance) attachPlaybackVersions(ctx context.Context, v *frontend.Viewer, dev frontend.Device, item frontend.RatingKey, caps frontend.ClientCaps, active activeVersion, plan object) (bool, []versionHealthRow) {
	playing := active.variant()
	setPlanStereo(plan, versionStereo(quality.StereoLayout(playing.Release, playing.Info)))
	if reason := autoSelectionReason(active.autoReason, dev.Language); reason != nil {
		plan["autoSelectionReason"] = reason
	} else {
		delete(plan, "autoSelectionReason")
	}
	if !i.versionsAvailable() || item == 0 || item.Kind() == frontend.KindShow || item.Kind() == frontend.KindSeason {
		if item != 0 {
			i.attachActivePlaybackVersion(ctx, v, dev, item, caps, active, plan)
		}
		return false, nil
	}
	d, err := i.versionItem(ctx, v, dev, item)
	if err != nil {
		i.attachActivePlaybackVersion(ctx, v, dev, item, caps, active, plan)
		return false, nil
	}
	proj, err := i.titleVersionsProjection(ctx, v, dev, d.Title, caps, active)
	if err != nil {
		i.attachActivePlaybackVersion(ctx, v, dev, item, caps, active, plan)
		return false, nil
	}
	plan["selectedVersionId"] = proj.selectedVersionID
	plan["versions"] = proj.versions
	if proj.rememberedChoice != nil {
		plan["rememberedChoice"] = proj.rememberedChoice
	} else {
		delete(plan, "rememberedChoice")
	}
	if proj.autoSelectionReason != nil {
		plan["autoSelectionReason"] = proj.autoSelectionReason
	} else {
		delete(plan, "autoSelectionReason")
	}
	if proj.playingLabel != "" {
		setPlanStereo(plan, proj.stereo3D)
		plan["playingVersionId"] = proj.playingVersionID
		plan["playingLabel"] = proj.playingLabel
	} else {
		delete(plan, "playingVersionId")
		delete(plan, "playingLabel")
	}
	return proj.cold, proj.sources
}

// applyVersionPlan copies the version fields attachPlaybackVersions set (or
// cleared) in from onto the session plan.
func applyVersionPlan(plan, from object) {
	for _, field := range versionPlanFields {
		if val, exists := from[field]; exists {
			plan[field] = val
		} else if field != "selectedVersionId" && field != "versions" {
			delete(plan, field)
		}
	}
}

func (i *instance) titleVersionsProjection(ctx context.Context, v *frontend.Viewer, dev frontend.Device, title frontend.Title, caps frontend.ClientCaps, active activeVersion) (versionsProjection, error) {
	activeHandle, activeReleaseID := active.handle, active.release.ID
	caps.Protocol = "vela"
	if dev.ID != "" {
		caps.ClientID = frontend.PlaybackClientID("vela", dev.ID)
	}
	req := frontend.ResolveRequest{Title: &title, Client: caps, User: v}
	if active.caps != nil {
		req.Client = *active.caps
	}
	if activeHandle == "" {
		req.PresentedAudioLanguages = language.ProbedAudioLanguages(active.media)
	}
	ctx = frontend.WithColdDetail(ctx, title.Key)
	pluginVideo := title.Key.IsPluginKey() && (title.MediaClass == frontend.MediaClassVideo ||
		title.MediaClass == "" && (title.Type == frontend.TypeMovie || title.Type == frontend.TypeEpisode))
	// Explicitly opening the video version picker can refresh its offers.
	// Session snapshots and other detail projections read the saved menu.
	if !pluginVideo || !frontend.IsVersionPicker(ctx, title.Key) {
		ctx = frontend.WithLocalResponse(ctx)
	}
	var variants []frontend.ReleaseVariant
	var err error
	if slots, ok := i.host.Editions.(frontend.VersionSlots); ok {
		variants, err = slots.VersionSlots(ctx, req, frontend.MaxVariants, true)
	} else if i.host.Editions != nil {
		variants, err = i.host.Editions.Variants(ctx, req, frontend.MaxVariants)
	}
	if err != nil && activeReleaseID == "" {
		return versionsProjection{}, err
	}
	scope := frontend.VersionScope{Viewer: v, Device: dev, Protocol: "vela", Caps: caps}
	offered := variants
	// An authored disc scene uses a transient playback identity.
	if activeReleaseID != "" && !strings.HasPrefix(activeReleaseID, "disc:") {
		offered = append(append([]frontend.ReleaseVariant(nil), variants...), active.variant())
	}
	handles := i.issueVersionHandles(ctx, scope, title.Key, offered)

	items := make([]object, 0, len(variants))
	listed := make([]frontend.ReleaseVariant, 0, len(variants))
	var selectedID any
	autoID := ""
	autoIdx := -1
	anyRemembered := false
	cold := pluginVideo && len(variants) == 0
	usedLabels := make(map[string]bool, len(variants))
	for _, variant := range variants {
		selector := variantSelectorID(variant)
		if selector == "" {
			continue
		}
		handle := handles[selector]
		if handle == "" {
			continue
		}
		if offers, ok := i.host.VersionHandles.(frontend.VersionOfferRecorder); ok && !variant.Auto {
			offers.RememberVersionOffer(scope, handle, variant)
		}
		if variant.ID != frontend.MoreVersionsSelector && (variant.Release.ID == "" || strings.HasPrefix(variant.Release.ID, frontend.VersionSelectorPrefix)) {
			cold = true
		}
		playing := activeReleaseID != "" && variant.Release.ID == activeReleaseID
		if playing {
			variant.Availability, variant.AvailabilityNote = frontend.VersionInstant, ""
			if !active.media.Estimated && active.media.HasPlayableMedia() {
				variant.Release.Info.Stereo3D = quality.StereoLayout(variant.Release, variant.Info)
				variant.Info = active.media
				if active.audio != nil && *active.audio >= 0 {
					variant.PreferredAudioStream = active.audio
				}
			}
		}
		item := formatVersionItem(handle, variant, dev.Language)
		if checker, ok := i.host.Sessions.(frontend.VersionDeliveryChecker); ok {
			var eligible bool
			var reason string
			if playing {
				eligible = true
			} else if active.intent != nil {
				req := frontend.PlanRequest{Protocol: "vela", Viewer: v, Device: dev, Item: title.Key, Caps: caps, Intent: *active.intent}
				var refusal *frontend.VersionIneligibleError
				eligible, refusal = checker.CheckVersionDelivery(req, variant)
				if refusal != nil {
					reason = string(refusal.Code)
				}
			}
			setVersionDelivery(item, eligible, reason)
		}
		if !variant.Auto {
			item["label"] = quality.DistinctVersionLabel(item["label"].(string), usedLabels)
		}
		if meta, ok := i.discVersionMeta(v.ID, title.Key, variant); ok {
			meta.VersionID = handles[variant.Release.ID]
			item["disc"] = meta
		}
		if variant.Auto && autoID == "" {
			autoID, autoIdx = handle, len(items)
		}
		items = append(items, item)
		listed = append(listed, variant)
		if variant.Remembered {
			anyRemembered = true
		}
		if activeHandle != "" && handle == activeHandle {
			selectedID = handle
		}
	}
	if selectedID == nil && activeHandle == "" && activeReleaseID != "" {
		// Auto playback (no explicit versionId): Auto slot is selected when
		// present; otherwise match the active release directly.
		if autoID != "" {
			selectedID = autoID
		} else {
			for idx, variant := range listed {
				if variant.Release.ID == activeReleaseID {
					selectedID = items[idx]["id"]
					break
				}
			}
		}
	}
	if selectedID == nil && activeHandle != "" && activeReleaseID != "" {
		// The playing slot folded into another that lists the same release.
		for idx, variant := range listed {
			if variant.Release.ID == activeReleaseID {
				selectedID = items[idx]["id"]
				break
			}
		}
	}
	if selectedID == nil && len(items) > 0 {
		if autoID != "" {
			selectedID = autoID
		} else {
			selectedID = items[0]["id"]
		}
	}

	// The release the session reads now: the explicit (non-Auto) row that
	// lists it, else a label from the session's own release and media. Auto
	// never borrows a release's name as if it were that release; while Auto
	// plays it says what it plays now.
	var playingID any
	if handle := handles[activeReleaseID]; handle != "" {
		playingID = handle
		if offers, ok := i.host.VersionHandles.(frontend.VersionOfferRecorder); ok {
			offers.RememberVersionOffer(scope, handle, active.variant())
		}
	}
	var playingItem object
	if activeReleaseID != "" {
		for idx, variant := range listed {
			if !variant.Auto && variant.Release.ID == activeReleaseID {
				playingItem = items[idx]
				break
			}
		}
		if playingItem == nil {
			playing := active.variant()
			for _, variant := range listed {
				if variant.Release.ID != activeReleaseID {
					continue
				}
				// Listed only behind Auto: its facts, without Auto naming,
				// refined by what the session itself knows.
				playing = variant
				playing.Auto, playing.Label = false, ""
				if active.release.Name != "" {
					playing.Release = active.release
				}
				if len(active.media.Streams) > 0 && !active.media.Estimated {
					playing.Info = active.media
				}
				break
			}
			playingItem = formatVersionItem("", playing, dev.Language)
			if _, ok := i.host.Sessions.(frontend.VersionDeliveryChecker); ok {
				playingItem["availability"] = string(frontend.VersionInstant)
				setVersionDelivery(playingItem, true, "")
			}
		}
	}
	playingLabel, _ := playingItem["label"].(string)
	playingStereo, _ := playingItem["stereo3d"].(*stereo3D)
	autoReason := active.autoReason
	if autoIdx >= 0 {
		if activeReleaseID == "" {
			autoReason = listed[autoIdx].AutoSelectionReason
		} else if selectedID == autoID && autoReason == "" {
			autoReason = frontend.AutoSourceSelection
		}
		auto := items[autoIdx]
		pickLabel, _ := auto["label"].(string)
		label := "Auto (best available)"
		switch {
		case pickLabel == "Auto":
			label = pickLabel // cold slot: nothing picked yet
		case !pickListed(listed, autoIdx):
			// Catalogue menus give Auto's pick no row of its own; name it
			// as Auto's pick rather than hide it.
			label = "Auto · " + strings.TrimPrefix(pickLabel, "Auto · ")
		}
		if selectedID == autoID && playingLabel != "" {
			// Auto is playing: its facts are the release it plays now,
			// not the pick it started from.
			label = "Auto · now " + playingLabel
			for _, field := range []string{"availability", "sourceAvailability", "deliveryEligibility", "unavailableReason"} {
				delete(auto, field)
				if val, ok := playingItem[field]; ok {
					auto[field] = val
				}
			}
			for _, field := range versionFactFields {
				if val, ok := playingItem[field]; ok {
					auto[field] = val
				} else {
					delete(auto, field)
				}
			}
			delete(auto, "releaseName")
			if active.releaseName != "" {
				auto["releaseName"] = playingLabel
			}
		}
		if listed[autoIdx].FixedLabel {
			label = listed[autoIdx].Label
		}
		auto["label"] = label
		if activeReleaseID == "" {
			variant := listed[autoIdx]
			if frontend.IsVersionPicker(ctx, title.Key) {
				variant.Info = frontend.ProjectSourceTracks(ctx, i.host.Subtitles, frontend.SourceTrackRequest{
					Access: frontend.SessionAccess{Viewer: v, Device: dev, Protocol: "vela"},
					Title:  &title, Media: variant.Info, ReleaseID: variant.Release.ID, ReleaseName: variant.Release.Name,
				})
			}
			addVersionTracks(auto, variant)
		}
	}

	autoPlaying := autoID != "" && selectedID == autoID && activeReleaseID != ""
	if playingID != nil {
		if slices.ContainsFunc(items, func(row object) bool { return row["id"] == playingID }) {
			if !autoPlaying || autoIdx < 0 || !listed[autoIdx].FixedLabel {
				selectedID = playingID
			}
		} else if autoIdx < 0 || !listed[autoIdx].FixedLabel {
			selectedID = playingID
			// Keep the menu's slots and add the concrete release now playing.
			current := maps.Clone(playingItem)
			current["id"] = playingID
			current["label"] = quality.DistinctVersionLabel(playingLabel, usedLabels)
			items = append(items, current)
			listed = append(listed, active.variant())
		}
	} else if activeReleaseID != "" && !strings.HasPrefix(activeReleaseID, "disc:") {
		selectedID = nil
	}

	var rememberedChoice object
	if vc, ok := i.host.Editions.(frontend.VersionChoices); ok {
		if summary, err := vc.ViewerChoiceFor(ctx, v, &title); err == nil && summary != nil {
			rememberedChoice = object{
				"scope":  summary.Scope,
				"active": anyRemembered,
				"label":  summary.Label,
			}
		}
	}
	var sources []versionHealthRow
	if health, ok := i.host.Editions.(frontend.VersionSourceHealth); ok {
		sources = make([]versionHealthRow, len(items))
		for idx, variant := range listed {
			release := variant.Release
			if idx == autoIdx && autoPlaying {
				release = active.release
			}
			if release.ID != "" && !strings.HasPrefix(release.ID, frontend.VersionSelectorPrefix) && !frontend.IsAutoVersionSelector(release.ID) {
				sources[idx] = versionHealthRow{release: release, listed: items[idx]}
				sources[idx].refresh(health, title.Key, items, idx)
			}
		}
	}

	return versionsProjection{
		sources:             sources,
		autoSelectionReason: autoSelectionReason(autoReason, dev.Language),
		selectedVersionID:   selectedID,
		versions:            items,
		rememberedChoice:    rememberedChoice,
		playingVersionID:    playingID,
		playingLabel:        playingLabel,
		stereo3D:            playingStereo,
		cold:                cold,
	}, nil
}

// versionHealthRow retains the row's delivery facts while the recorded source
// health overlays them. Neither the raw release nor this baseline is serialized.
type versionHealthRow struct {
	release frontend.Release
	listed  object
	bad     bool
}

func (s *versionHealthRow) refresh(health frontend.VersionSourceHealth, item frontend.RatingKey, rows []object, idx int) bool {
	if s.listed == nil {
		return false
	}
	bad := health.VersionSourceUnavailable(item, s.release)
	if bad == s.bad {
		return false
	}
	s.bad = bad
	rows[idx] = s.listed
	if bad {
		row := maps.Clone(s.listed)
		row["availability"] = string(frontend.VersionUnavailable)
		setVersionDelivery(row, false, "source_unavailable")
		rows[idx] = row
	}
	return true
}

func (i *instance) refreshVersionHealth(s *playSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i.refreshVersionHealthLocked(s)
}

func (i *instance) refreshVersionHealthLocked(s *playSession) {
	health, ok := i.host.Editions.(frontend.VersionSourceHealth)
	if !ok {
		return
	}
	if !s.ended.IsZero() {
		return
	}
	rows, _ := s.plan["versions"].([]object)
	if len(rows) == 0 || len(rows) != len(s.versionSources) {
		return
	}
	rows = append([]object(nil), rows...)
	changed := false
	for idx := range s.versionSources {
		changed = s.versionSources[idx].refresh(health, s.item, rows, idx) || changed
	}
	if changed {
		s.plan["versions"] = rows
		s.publish("plan")
	}
}

func variantSelectorID(v frontend.ReleaseVariant) string {
	// A populated slot can change release between menu projections. Its
	// handle must name the release the viewer saw. Cold slots keep their
	// discovery handle until there is a release to list.
	if !v.Auto && frontend.IsExplicitVersionSlotSelector(v.ID) {
		if release := frontend.ExactVersionRelease(v.ID, v); release != "" {
			return release
		}
	}
	if v.ID != "" {
		return v.ID
	}
	return v.Release.ID
}

func (i *instance) issueVersionHandles(ctx context.Context, scope frontend.VersionScope, key frontend.RatingKey, variants []frontend.ReleaseVariant) map[string]string {
	if i.host.VersionHandles == nil || len(variants) == 0 {
		return nil
	}
	ids := make([]string, 0, len(variants))
	seen := make(map[string]bool, len(variants))
	for _, v := range variants {
		sel := variantSelectorID(v)
		if sel == "" || seen[sel] {
			continue
		}
		seen[sel] = true
		ids = append(ids, sel)
	}
	if len(ids) == 0 {
		return nil
	}
	if projected, ok := i.host.VersionHandles.(frontend.ProjectedVersionHandles); ok {
		out, _ := projected.IssueProjectedVersions(ctx, scope, key, ids)
		return out
	}
	if batch, ok := i.host.VersionHandles.(frontend.VersionHandleBatch); ok {
		if out, err := batch.IssueBatch(ctx, scope, key, ids); err == nil && len(out) > 0 {
			return out
		}
	}
	out := make(map[string]string, len(ids))
	for _, sel := range ids {
		if h, err := i.host.VersionHandles.Issue(ctx, scope, key, sel); err == nil && h != "" {
			out[sel] = h
		}
	}
	return out
}

func versionPreparing(w http.ResponseWriter, err error, locale string) {
	code, msg, secs := frontend.PlaybackPending(err, locale)
	attempts := 3
	if code == "preparation_pending" {
		attempts = preparationRetryAttempts
	}
	frontend.SetPlaybackRetry(w, "version_preparing", secs)
	send(w, 503, object{"error": object{
		"class":   "source",
		"code":    "version_preparing",
		"message": msg,
		"retry":   object{"allowed": true, "afterSeconds": secs, "maxAttempts": attempts},
	}})
}

func versionDeliveryIntent(c client, negotiated bool) *frontend.PlayIntent {
	if !negotiated {
		return nil
	}
	return &frontend.PlayIntent{
		Options: frontend.DecideOptions{
			DirectPlay: true, DirectStream: c.HLS || c.MSE, AudioStream: -1, SubtitleStream: -1,
			MaxWidth: max(c.MaxWidth, 0), MaxHeight: max(c.MaxHeight, 0), MaxBitrateKbps: clientBitrateKbps(c.MaxBitrate),
		},
		OriginalPlayback: c.OriginalPlayback,
	}
}

func setVersionDelivery(item object, eligible bool, reason string) {
	source := item["availability"]
	item["sourceAvailability"] = source
	switch {
	case reason != "":
		item["deliveryEligibility"] = "ineligible"
		item["availability"] = string(frontend.VersionUnavailable)
		item["unavailableReason"] = reason
		delete(item, "note")
	case eligible:
		item["deliveryEligibility"] = "eligible"
	default:
		item["deliveryEligibility"] = "unknown"
		if source == string(frontend.VersionInstant) || source == string(frontend.VersionCached) {
			item["availability"] = string(frontend.VersionFetch)
		}
	}
}

func formatVersionItem(handle string, v frontend.ReleaseVariant, languages string) object {
	placeholder := v.Release.ID == "" || strings.HasPrefix(v.Release.ID, frontend.VersionSelectorPrefix)
	probed := !placeholder && !v.Info.Estimated && len(v.Info.Streams) > 0

	res := versionResolution(v, placeholder, probed)
	dr := versionDynamicRange(v, placeholder, probed)
	vcodec := versionVideoCodec(v, placeholder)
	audio := versionAudio(v, placeholder, probed)
	source := versionSource(v, placeholder)
	edition := quality.VersionEditionLabel(v.Edition)
	if v.MenuEdition != "" {
		edition = v.MenuEdition
	}
	if edition == "" && !placeholder {
		edition = quality.VersionEditionLabel(v.Release.Info.Edition)
	}
	var sizeBytes int64
	if !placeholder {
		sizeBytes = quality.VersionPayloadSize(v.Release.Size, v.Info)
	}
	langs := versionLanguages(v, placeholder)
	avail := v.Availability
	if avail == "" {
		avail = frontend.VersionFetch
	}

	label := versionHumanLabel(v, placeholder, res, dr, source, edition, audio, sizeBytes)
	if v.ID == frontend.MoreVersionsSelector && placeholder {
		label = quality.MoreVersionsLabel(languages)
	}
	sharedLabel := ""
	if !placeholder && (!probed || v.FixedLabel) {
		sharedLabel = quality.VerifiedVariantLabel(v)
		if sharedLabel != "" {
			label = strings.TrimPrefix(sharedLabel, "Auto · ")
		}
	}
	if v.MenuEdition != "" {
		label = quality.EditionMenuLabel(label, v.MenuEdition)
		if v.Auto {
			label = "Auto · " + label
		}
	}
	item := object{
		"id":           handle,
		"label":        label,
		"recommended":  v.Auto && !v.Remembered,
		"availability": string(avail),
	}
	if !placeholder {
		layout := quality.StereoLayout(v.Release, v.Info)
		if stereo := versionStereo(layout); stereo != nil {
			item["stereo3d"] = stereo
			if sharedLabel == "" {
				label = stereoVersionLabel(label, stereo, languages)
				item["label"] = label
			}
		}
		if frontend.ReleaseDisplayName(v.Release) != "" {
			item["releaseName"] = label
		}
	}
	if v.Remembered {
		item["remembered"] = true
	}
	if v.Pinned {
		item["pinned"] = true
	}
	if res != "" {
		item["resolution"] = res
	}
	if dr != "" {
		item["dynamicRange"] = dr
	}
	if vcodec != "" {
		item["videoCodec"] = vcodec
	}
	if audio != nil {
		item["audio"] = audio
	}
	if probed {
		if summary := mediaSummary(frontend.ItemDetail{Tracks: v.Info.Streams}); summary != nil {
			item["mediaSummary"] = summary
		}
	}
	if source != "" {
		item["source"] = source
	}
	if edition != "" {
		item["edition"] = edition
	}
	if probed && v.Info.Duration > 0 {
		item["durationSeconds"] = v.Info.Duration.Seconds()
	}
	if sizeBytes > 0 {
		item["sizeBytes"] = sizeBytes
	}
	if len(langs) > 0 {
		item["languages"] = langs
	}
	if note := strings.TrimSpace(v.AvailabilityNote); note != "" {
		item["note"] = note
	}
	return item
}

type stereo3D struct {
	Layout  string `json:"layout"`
	Packing string `json:"packing,omitempty"`
}

func versionStereo(layout string) *stereo3D {
	switch layout {
	case "", "2D":
		return nil
	case "HSBS":
		return &stereo3D{Layout: "side-by-side", Packing: "half"}
	case "FSBS":
		return &stereo3D{Layout: "side-by-side", Packing: "full"}
	case "SBS":
		return &stereo3D{Layout: "side-by-side"}
	case "HOU", "TAB-half", "TAB-HALF":
		return &stereo3D{Layout: "top-bottom", Packing: "half"}
	case "FOU":
		return &stereo3D{Layout: "top-bottom", Packing: "full"}
	case "OU", "TAB":
		return &stereo3D{Layout: "top-bottom"}
	case "MVC":
		return &stereo3D{Layout: "multiview"}
	default:
		return &stereo3D{Layout: "other"}
	}
}

func setPlanStereo(plan object, stereo *stereo3D) {
	if stereo != nil {
		plan["stereo3d"] = stereo
	} else {
		delete(plan, "stereo3d")
	}
}

func versionResolution(v frontend.ReleaseVariant, placeholder, probed bool) string {
	if probed {
		if vid := v.Info.Video(); vid != nil && (vid.Width > 0 || vid.Height > 0) {
			return quality.ResolutionLabel(vid.Width, vid.Height)
		}
	}
	if placeholder {
		if v.Auto || v.Release.Info.Height <= 0 {
			return ""
		}
		return quality.ResolutionLabel(0, v.Release.Info.Height)
	}
	if v.Release.Info.Height > 0 {
		return quality.ResolutionLabel(0, v.Release.Info.Height)
	}
	if vid := v.Info.Video(); vid != nil && (vid.Width > 0 || vid.Height > 0) {
		return quality.ResolutionLabel(vid.Width, vid.Height)
	}
	return ""
}

func versionDynamicRange(v frontend.ReleaseVariant, placeholder, probed bool) string {
	if placeholder {
		return ""
	}
	if probed {
		if vid := v.Info.Video(); vid != nil {
			if vid.DolbyVision || vid.DolbyVisionProfile > 0 || (vid.ProbedDolbyVisionProfile != nil && *vid.ProbedDolbyVisionProfile > 0) {
				return "dv"
			}
			transfer := strings.ToLower(strings.TrimSpace(vid.ColorTransfer))
			if transfer == "smpte2084" {
				return "hdr10"
			}
			if transfer == "arib-std-b67" {
				return "hlg"
			}
			return "sdr"
		}
	}
	switch {
	case v.Release.Info.DolbyVision:
		return "dv"
	case v.Release.Info.HDR10:
		return "hdr10"
	default:
		return "sdr"
	}
}

func versionVideoCodec(v frontend.ReleaseVariant, placeholder bool) string {
	if placeholder {
		return ""
	}
	raw := ""
	if !v.Info.SyntheticVideoCodec {
		if vid := v.Info.Video(); vid != nil {
			raw = vid.Codec
		}
	}
	if raw == "" {
		raw = v.Release.Info.VideoCodec
	}
	return normalizeVideoCodec(raw)
}

func normalizeVideoCodec(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hevc", "h265", "h.265", "x265":
		return "hevc"
	case "h264", "h.264", "x264", "avc", "avc1":
		return "h264"
	case "av1", "av01":
		return "av1"
	case "vp9":
		return "vp9"
	case "vc1", "vc-1":
		return "vc1"
	case "mpeg2", "mpeg2video":
		return "mpeg2"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func versionAudio(v frontend.ReleaseVariant, placeholder, probed bool) object {
	if placeholder {
		return nil
	}
	if probed {
		var primary *frontend.StreamInfo
		for idx := range v.Info.Streams {
			st := &v.Info.Streams[idx]
			if st.Type != "audio" || st.Codec == "" {
				continue
			}
			if v.PreferredAudioStream != nil && st.Index == *v.PreferredAudioStream {
				primary = st
				break
			}
			if primary == nil || (st.Default && !primary.Default) {
				primary = st
			}
		}
		if primary != nil {
			codec := normalizeAudioCodec(primary.Codec, primary.Profile)
			if codec != "" {
				out := object{"codec": codec}
				if ch := formatChannelLayout(primary.ChannelLayout, primary.Channels); ch != "" {
					out["channels"] = ch
				}
				probedAtmos := strings.Contains(strings.ToLower(primary.Title), "atmos") || strings.Contains(strings.ToLower(primary.Profile), "atmos")
				sameFamily := audioCodecMatches(codec, normalizeAudioCodec(v.Release.Info.AudioCodec, ""))
				if probedAtmos || (sameFamily && v.Release.Info.Atmos) {
					out["atmos"] = true
				}
				return out
			}
		}
	}
	codec := normalizeAudioCodec(v.Release.Info.AudioCodec, "")
	if codec == "" {
		return nil
	}
	out := object{"codec": codec}
	if ch := strings.TrimSpace(v.Release.Info.Channels); ch != "" {
		out["channels"] = ch
	}
	if v.Release.Info.Atmos {
		out["atmos"] = true
	}
	return out
}

func normalizeAudioCodec(raw, profile string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	p := strings.ToLower(strings.TrimSpace(profile))
	switch s {
	case "eac3", "ec-3", "ec3", "ddp", "dd+", "dolby digital plus":
		return "eac3"
	case "ac3", "ac-3", "dd", "dolby digital":
		return "ac3"
	case "truehd", "mlp":
		return "truehd"
	case "dts-hd", "dts-hd ma", "dtshd", "dca-hd":
		return "dtshd"
	case "dts", "dca":
		if strings.Contains(p, "hd") || strings.Contains(p, "ma") || strings.Contains(p, "hra") {
			return "dtshd"
		}
		return "dts"
	case "aac":
		return "aac"
	case "flac":
		return "flac"
	case "opus":
		return "opus"
	case "mp3":
		return "mp3"
	case "pcm", "lpcm", "pcm_s16le", "pcm_s24le":
		return "pcm"
	default:
		if strings.HasPrefix(s, "pcm_") {
			return "pcm"
		}
		return s
	}
}

func audioCodecMatches(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return (a == "dtshd" && b == "dts") || (a == "dts" && b == "dtshd")
}

func formatChannelLayout(layout string, channels int) string {
	s := strings.ToLower(strings.TrimSpace(layout))
	switch {
	case strings.HasPrefix(s, "7.1"):
		return "7.1"
	case strings.HasPrefix(s, "6.1"):
		return "6.1"
	case strings.HasPrefix(s, "5.1"):
		return "5.1"
	case strings.HasPrefix(s, "5.0"):
		return "5.0"
	case strings.HasPrefix(s, "3.0"):
		return "3.0"
	case strings.HasPrefix(s, "2.0") || s == "stereo":
		return "2.0"
	case strings.HasPrefix(s, "1.0") || s == "mono":
		return "1.0"
	}
	switch channels {
	case 8:
		return "7.1"
	case 7:
		return "6.1"
	case 6:
		return "5.1"
	case 5:
		return "5.0"
	case 3:
		return "3.0"
	case 2:
		return "2.0"
	case 1:
		return "1.0"
	default:
		return ""
	}
}

func versionSource(v frontend.ReleaseVariant, placeholder bool) string {
	if placeholder {
		return ""
	}
	if label := quality.DiscSourceLabel(v.Release, v.DiscFormat); label != "" {
		return label
	}
	if label := frontend.SourceLabel(v.Release.Info.Source); label != "" {
		return label
	}
	if v.Release.Protocol == "local" || strings.HasPrefix(v.Release.ID, "local:") || strings.HasPrefix(v.Release.ID, "local-file:") || strings.HasPrefix(v.Release.ID, "lab:") {
		return "Local"
	}
	return ""
}

func versionLanguages(v frontend.ReleaseVariant, placeholder bool) []string {
	if placeholder {
		return nil
	}
	seen := map[string]bool{}
	out := []string{}
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.EqualFold(raw, "und") || strings.EqualFold(raw, "unknown") {
			return
		}
		base := language.Base(raw)
		if base == "" || base == "und" || seen[base] {
			return
		}
		seen[base] = true
		out = append(out, base)
	}
	for _, st := range v.Info.Streams {
		if st.Type == "audio" {
			add(st.Language)
		}
	}
	if len(out) == 0 {
		for _, lang := range v.Release.Info.Languages {
			add(lang)
		}
	}
	return out
}

func versionHumanLabel(v frontend.ReleaseVariant, placeholder bool, res, dr, source, edition string, audio object, sizeBytes int64) string {
	if placeholder {
		if v.Auto {
			return "Auto"
		}
		if v.ID == v.Release.ID && frontend.IsExplicitVersionSlotSelector(v.ID) && v.Label != "" {
			return v.Label
		}
		if res != "" {
			return res
		}
		return "Standard"
	}
	disc := quality.DiscSourceLabel(v.Release, v.DiscFormat)
	if disc != "" {
		switch {
		case disc == "DVD" && (v.Release.Info.Height <= 576 && (res == "" || res == "480p" || res == "576p")):
			res = "SD"
		case disc == "UHD Blu-ray" && res == "":
			res = "4K"
		}
	}
	var videoParts []string
	if res != "" {
		videoParts = append(videoParts, res)
	}
	switch dr {
	case "dv":
		videoParts = append(videoParts, "Dolby Vision")
	case "hdr10+":
		videoParts = append(videoParts, "HDR10+")
	case "hdr10":
		videoParts = append(videoParts, "HDR10")
	case "hlg":
		videoParts = append(videoParts, "HLG")
	}
	var segments []string
	if disc != "" {
		segments = append(segments, disc)
	} else if source != "" {
		videoParts = append(videoParts, source)
	}
	if len(videoParts) > 0 {
		segments = append(segments, strings.Join(videoParts, " "))
	}
	if edition != "" {
		segments = append(segments, edition)
	}
	if audioPhrase := versionAudioLabel(audio); audioPhrase != "" {
		segments = append(segments, audioPhrase)
	}
	if sizeBytes > 0 {
		if sizePhrase := formatVersionSize(sizeBytes); sizePhrase != "" {
			segments = append(segments, sizePhrase)
		}
	}
	if len(segments) == 0 {
		if v.Auto {
			return "Auto"
		}
		return "Standard"
	}
	return strings.Join(segments, " · ")
}

func versionAudioLabel(audio object) string {
	if audio == nil {
		return ""
	}
	codec, _ := audio["codec"].(string)
	atmos, _ := audio["atmos"].(bool)
	channels, _ := audio["channels"].(string)
	return quality.VersionAudioLabel(frontend.ReleaseInfo{AudioCodec: codec, Atmos: atmos, Channels: channels})
}

func formatVersionSize(n int64) string {
	const (
		mb = 1 << 20
		gb = 1 << 30
	)
	switch {
	case n >= 100*gb:
		return fmt.Sprintf("%.0f GB", float64(n)/float64(gb))
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.0f MB", float64(n)/float64(mb))
	default:
		return ""
	}
}

// pickListed reports whether the release behind the Auto row at autoIdx is
// also listed as its own explicit row.
func pickListed(listed []frontend.ReleaseVariant, autoIdx int) bool {
	id := listed[autoIdx].Release.ID
	if id == "" || strings.HasPrefix(id, frontend.VersionSelectorPrefix) {
		return false
	}
	for idx, variant := range listed {
		if idx != autoIdx && !variant.Auto && variant.Release.ID == id {
			return true
		}
	}
	return false
}

func planActiveVersion(plan frontend.PlayPlan, c client, allowTranscoding *bool) activeVersion {
	intent := versionDeliveryIntent(c, true)
	intent.AllowTranscoding = allowTranscoding
	return activeVersion{caps: plan.VersionCaps, intent: intent, autoReason: plan.AutoSelectionReason, handle: plan.VersionHandle, release: frontend.Release{ID: plan.ReleaseID}, releaseName: plan.ReleaseName, sourceOrigin: plan.SourceOrigin, media: plan.Media, audio: &plan.Decision.AudioStream}
}

func (active activeVersion) variant() frontend.ReleaseVariant {
	release := active.release
	if release.Name == "" && active.releaseName != "" {
		release.Name = active.releaseName
		release.Info = quality.VersionReleaseInfo(active.releaseName)
	}
	return frontend.ReleaseVariant{Release: release, Info: active.media, PreferredAudioStream: active.audio}
}

// pollPlayingRelease refreshes the version menu after a failover or when a
// session probe adds or corrects its stereo layout. The read is live session
// state only and the menu is rebuilt only on a change.
func (i *instance) pollPlayingRelease(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, id string, s *playSession) bool {
	reader, ok := i.host.Sessions.(frontend.PlayingReleaseReader)
	if !ok {
		return false
	}
	s.mu.Lock()
	skip := !s.ended.IsZero() || s.commandActive || s.item == 0 || s.titleID == "" || s.channelID != ""
	before, source, item, caps := s.active, s.source, s.item, s.declaredCaps
	s.mu.Unlock()
	if skip {
		return false
	}
	playing, err := reader.PlayingRelease(ctx, frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "vela"}, id)
	if err != nil || playing.Release.ID == "" {
		return false
	}
	rel, media := playing.Release, playing.Media
	previous := before.variant()
	sameRelease := rel.ID == before.release.ID
	if sameRelease && playing.ReleaseName == before.releaseName && playing.SourceOrigin == before.sourceOrigin {
		video := media.Video()
		if media.Estimated || video == nil || video.Stereo3D == "" ||
			video.Stereo3D == quality.StereoLayout(previous.Release, previous.Info) {
			return false
		}
	}
	next := activeVersion{caps: before.caps, intent: before.intent, handle: before.handle, release: rel, releaseName: playing.ReleaseName, sourceOrigin: playing.SourceOrigin, media: media}
	if sameRelease {
		next.audio = before.audio
	}
	if sameRelease || before.autoReason == frontend.AutoVersionUnavailable {
		next.autoReason = before.autoReason
	} else if before.autoReason != "" {
		next.autoReason = frontend.AutoSourceSelection
	}
	versionPlan := object{}
	cold, sources := i.attachPlaybackVersions(ctx, viewer, device, item, caps, next, versionPlan)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended.IsZero() || s.commandActive || s.source != source || s.active.release.ID != before.release.ID || s.active.handle != before.handle ||
		s.active.releaseName != before.releaseName || s.active.sourceOrigin != before.sourceOrigin ||
		quality.StereoLayout(s.active.variant().Release, s.active.media) != quality.StereoLayout(previous.Release, previous.Info) {
		return false // a command or another refresh moved the session meanwhile
	}
	s.active = next
	applyVersionPlan(s.plan, versionPlan)
	if _, ok := versionPlan["versions"]; ok {
		s.versionsCold = cold
		s.versionSources = sources
	} else {
		stereo, _ := versionPlan["stereo3d"].(*stereo3D)
		setPlanStereo(s.plan, stereo)
	}
	s.publish("plan")
	return true
}
