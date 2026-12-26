package mediabrowser

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
)

// Jellyfin and Emby version picker ("Choose a version"). The Plex frontend
// already lists a title's ranked releases through the shared Variants service
// (frontend.Editions.Variants) and this file offers the same list to the
// MediaBrowser apps: detail and PlaybackInfo list an Auto source first, then
// up to frontend.MaxVariants ranked release variants, each an ordinary
// MediaSource whose Id is the scoped version handle that opens exactly that
// release (the handle machinery already refuses substitutes).
//
// Cost: only single-item detail and PlaybackInfo resolve variants, never a
// list, home row or search. Variants reads the resolver's cached search
// results (it does not spend indexer budget) and the broker resolves each
// release for real only when it is played, so a long play does not
// re-resolve. Ids are a keyed hash of (surface, title, release) and are
// stable for the life of the release.

// detailVariantBudget bounds how long an opened detail page waits for the
// release search it started, matching the Plex frontend's render budget.
// Jellyfin Android TV gets androidTVDetailVariantBudget instead: its
// FullDetailsFragment.onResume timer fires after 750 ms and dereferences
// mBaseItem without a null guard if /Items/{id} has not returned yet.
// RefillSearchCache keeps warming the cache in the background either way.
const (
	detailVariantBudget          = 3 * time.Second
	androidTVDetailVariantBudget = 400 * time.Millisecond
)

// refillDetailSearch starts the title's release search when its cached
// results are missing, as the Plex detail page does, and waits up to
// detailVariantBudget for it so the first open can already list versions.
// The resolver returns nil (nothing to wait for) when results are cached,
// a search is cooling off, or both refill slots are busy. The caller can
// reread the menu from cache if no wait was needed or the refill finished.
func (i *instance) refillDetailSearch(r *http.Request, viewer *frontend.Viewer, clientID string, title frontend.Title) bool {
	if i.host.Editions == nil || r == nil || title.Key.IsPluginKey() || title.Key.IsLocalPersonalKey() || (title.Type != "movie" && title.Type != "episode") {
		return false
	}
	if !title.Released.IsZero() && title.Released.After(time.Now()) {
		return false
	}
	if policy, ok := i.host.Editions.(frontend.VersionDiscoveryPolicy); ok && policy.VersionDiscoveryOnPlay(i.identityContext(r), viewer, &title) {
		return false
	}
	if viewer != nil && i.host.DetailBursts(&i.detailBursts).DetailBurst(viewer.ID, clientID, title.Key) {
		return false
	}
	t := title
	done := i.host.Editions.RefillSearchCache(&t)
	if done == nil {
		return true
	}
	budget := detailVariantBudget
	if frontend.JellyfinAndroidTVClient(device(r).Client) {
		budget = androidTVDetailVariantBudget
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
	case <-r.Context().Done():
	}
	return false
}

// autoVersionName is the label the app shows for the automatic pick; it
// mirrors the Plex frontend's own "Auto" entry.
const autoVersionName = "Auto"

// editionSourceName follows Jellyfin's version suffix convention.
func editionSourceName(label, edition string) string {
	if edition == "" {
		return label
	}
	auto := ""
	if rest, ok := strings.CutPrefix(label, "Auto · "); ok {
		auto, label = "Auto · ", rest
	}
	if label == edition {
		if auto != "" {
			return autoVersionName + " - " + edition
		}
		return edition
	}
	label = strings.TrimPrefix(label, edition+" · ")
	return auto + label + " - " + edition
}

// mediaSourceName uses the shared menu label when the resolver supplies one.
// Legacy sources without a label are described by their release facts.
func mediaSourceName(v frontend.ReleaseVariant) string {
	if label := quality.VerifiedVariantLabel(v); label != "" {
		return editionSourceName(versionPickerCodec(v, label), v.MenuEdition)
	}
	info := v.Release.Info
	video := []string{}
	disc := quality.DiscSourceLabel(v.Release, v.DiscFormat)
	switch {
	case disc == "DVD" && info.Height <= 576:
		video = append(video, "SD")
	case disc == "UHD Blu-ray" || info.Height >= 1800:
		video = append(video, "2160p")
	case info.Height >= 1000:
		video = append(video, "1080p")
	case info.Height >= 700:
		video = append(video, "720p")
	case info.Height > 0:
		video = append(video, strconv.Itoa(info.Height)+"p")
	}
	if source := frontend.SourceLabel(info.Source); source != "" && disc == "" {
		video = append(video, source)
	}
	if codec := quality.FileVideoCodecLabel(v); codec != "" {
		video = append(video, codec)
	}
	if info.DolbyVision {
		video = append(video, "DV")
	} else if info.HDR10 {
		video = append(video, "HDR")
	}
	var parts []string
	if disc != "" {
		parts = append(parts, disc)
	}
	if len(video) > 0 {
		parts = append(parts, strings.Join(video, " "))
	}
	if edition := quality.VersionEditionLabel(v.Edition); edition != "" {
		parts = append(parts, edition)
	} else if edition := quality.VersionEditionLabel(info.Edition); edition != "" {
		parts = append(parts, edition)
	}
	if audio := quality.VersionAudioLabel(info); audio != "" {
		parts = append(parts, audio)
	}
	if langs := quality.VersionLanguageLabel(info); langs != "" {
		parts = append(parts, langs)
	}
	if size := quality.VersionSizeLabel(quality.VersionPayloadSize(v.Release.Size, v.Info)); size != "" {
		parts = append(parts, size)
	}
	name := strings.Join(parts, " · ")
	if name == "" {
		name = "Standard"
	}
	return quality.WithStereoLabel(name, quality.StereoLayout(v.Release, v.Info))
}

func plannedMediaSourceName(plan frontend.PlayPlan) string {
	release := frontend.Release{Name: plan.ReleaseName, Info: quality.VersionReleaseInfo(plan.ReleaseName)}
	return quality.VersionLabelFromMedia(release, plan.Media)
}

// versionPickerCodec keeps the resolver's label and supplies the same codec
// shown in the display filename, when the picker label does not have it.
func versionPickerCodec(v frontend.ReleaseVariant, label string) string {
	if codec := quality.FileVideoCodecLabel(v); !v.FixedLabel && codec != "" && !strings.Contains(label, codec) {
		return label + " · " + codec
	}
	return label
}

// releaseVariants reads the ranked releases for one title, including a
// standalone Auto whose probe facts can still describe the default source.
func (i *instance) releaseVariants(r *http.Request, scope frontend.VersionScope, title frontend.Title) []frontend.ReleaseVariant {
	if i.host.Editions == nil || r == nil || scope.Viewer == nil {
		return nil
	}
	t := title
	ctx := i.identityContext(r)
	if t.Key.IsPluginKey() || t.Key.IsLocalPersonalKey() {
		ctx = frontend.WithLocalResponse(ctx)
	}
	variants, err := i.host.Editions.Variants(ctx, frontend.ResolveRequest{Title: &t, Client: scope.Caps, User: scope.Viewer}, frontend.MaxVariants)
	if err != nil {
		return nil
	}
	return variants
}

func (i *instance) versionMediaSourceDTO(handle string, v frontend.ReleaseVariant) map[string]any {
	source := i.mediaSourceDTO(handle, v.DisplayMedia(0))
	if frontend.IsExplicitVersionSlotSelector(v.ID) &&
		(v.Release.ID == "" || strings.HasPrefix(v.Release.ID, frontend.VersionSelectorPrefix)) {
		delete(source, "Bitrate")
	}
	return source
}

// releaseVersionSource renders one non-Auto variant as a MediaSource whose Id
// is the scoped handle that opens exactly that release. It reuses the same
// handle machinery (and dialect shaping) the edition versions use. It returns
// false when this viewer may not be issued the release, so the source is
// omitted rather than offered with an unusable Id.
//
// choice, when not nil, is the viewer's track selection for v already read
// by prefetchReleaseMenu; nil reads it here.
func (i *instance) releaseVersionSourceWithHandle(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, original string, v frontend.ReleaseVariant, handle string, choice *viewerStreamChoice) (map[string]any, bool) {
	if handle == "" {
		return nil, false
	}
	i.listed.remember(scope, handle, key)
	if offers, ok := i.host.VersionHandles.(frontend.VersionOfferRecorder); ok {
		offers.RememberVersionOffer(scope, handle, v)
	}
	source := i.versionMediaSourceDTO(handle, v)
	source["Name"] = mediaSourceName(v)
	if v.ID == frontend.MoreVersionsSelector {
		source["Name"] = quality.MoreVersionsLabel(scope.Device.Language)
	}
	i.mediaSourceDialect(source)
	if i.protocol == "emby" {
		i.embyMediaSourceDTO(source, ids.RatingKeyGUID(key), v.Info)
	}
	if i.protocol == "jellyfin" {
		i.jellyfinMediaSourceDTO(source, v.Info, false)
	}
	if choice == nil {
		i.viewerStreamDefaults(r, scope.Viewer, key, original, source, v.Info)
	} else if choice.ok {
		i.applyViewerStreams(source, v.Info, choice.selection)
	}
	applyLanguageVersionAudioDefault(source, v.Info, v.ID)
	applyPreferredAudio(source, v.PreferredAudioStream)
	return source, true
}

func (i *instance) detailVersionHandle(r *http.Request, scope frontend.VersionScope, item frontend.RatingKey, release string) string {
	if i.host.VersionHandles == nil {
		return ""
	}
	ctx := i.identityContext(r)
	var handle string
	if preview, ok := i.host.VersionHandles.(frontend.VersionHandlePreview); ok && frontend.QuietIdentity(ctx) {
		handles, _ := preview.PreviewVersionHandles(ctx, scope, item, []string{release})
		handle = handles[release]
	} else {
		handle, _ = i.host.VersionHandles.Issue(ctx, scope, item, release)
	}
	// Infuse sends only the first dash-delimited component of a Home Videos
	// source ID. Use the compact UUID spelling, which the broker also accepts.
	if scope.Protocol == "jellyfin" && item.IsLocalFileKey() && frontend.InfuseJellyfin(scope.Device.Client) {
		handle = strings.ReplaceAll(handle, "-", "")
	}
	i.listed.remember(scope, handle, item)
	return handle
}

func (i *instance) releaseVersionSource(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, original string, v frontend.ReleaseVariant, choice *viewerStreamChoice) (map[string]any, bool) {
	if i.host.VersionHandles == nil || v.Release.ID == "" {
		return nil, false
	}
	handle := i.detailVersionHandle(r, scope, key, v.Release.ID)
	if handle == "" {
		return nil, false
	}
	return i.releaseVersionSourceWithHandle(r, scope, key, original, v, handle, choice)
}

// releaseVersionSources appends one Auto source (today's source) followed by
// each offered non-Auto variant that this viewer may be issued. It returns
// nil when there is no usable version list, so the caller keeps today's
// single-source shape.
func (i *instance) releaseVersionSources(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, title frontend.Title, variants []frontend.ReleaseVariant, auto map[string]any) []any {
	if len(variants) == 1 && variants[0].Auto && auto != nil {
		variant := variants[0]
		i.applyProbedAutoSource(r, scope.Viewer, title, auto, variant)
		info := variant.Info
		if size := mediaSourceSize(info); size > 0 && auto["Size"] == nil {
			auto["Size"] = size
		}
		i.applyVersionMediaFacts(auto, ids.RatingKeyGUID(key), variants[0].DisplayMedia(title.Runtime))
		if _, hasChapters := auto["Chapters"]; !hasChapters && !info.Estimated {
			addChapters(auto, info)
		}
	}
	return i.releaseVersionSourcesWith(r, scope, key, title, variants, auto, nil)
}

// applyProbedAutoSource upgrades a single Auto source with verified menu
// facts. A resolved plan still owns its stream indexes and defaults.
func (i *instance) applyProbedAutoSource(r *http.Request, viewer *frontend.Viewer, title frontend.Title, source map[string]any, variant frontend.ReleaseVariant) {
	if variant.Info.Estimated || source["SupportsProbing"] == true {
		return
	}
	i.applyVersionMediaFacts(source, ids.RatingKeyGUID(title.Key), variant.Info)
	if source["SupportsProbing"] == true {
		i.viewerStreamDefaults(r, viewer, title.Key, title.Language, source, variant.Info)
		applyPreferredAudio(source, variant.PreferredAudioStream)
	}
}

// applyVersionMediaFacts fills an Auto source from its version, preferring
// probed facts over estimates. Keep probed facts from an existing plan.
func (i *instance) applyVersionMediaFacts(source map[string]any, itemID string, info frontend.MediaInfo) {
	if source == nil || source["SupportsProbing"] == true {
		return
	}
	if size := mediaSourceSize(info); size > 0 {
		source["Size"] = size
	}
	if !info.HasPlayableMedia() {
		return
	}
	id, _ := source["Id"].(string)
	dto := i.mediaSourceDTO(id, info)
	delete(source, "Bitrate")
	for _, field := range []string{"MediaStreams", "Container", "RunTimeTicks", "Bitrate", "Chapters", "SupportsProbing"} {
		if val, ok := dto[field]; ok {
			source[field] = val
		}
	}
	if i.protocol == "emby" {
		i.embyMediaSourceDTO(source, itemID, info)
	}
	if i.protocol == "jellyfin" {
		i.jellyfinMediaSourceDTO(source, info, false)
	}
}

// hasMediaStreams reports whether a MediaSource already lists its streams.
func hasMediaStreams(source map[string]any) bool {
	if existing, ok := source["MediaStreams"].([]any); ok && len(existing) > 0 {
		return true
	}
	if existing, ok := source["MediaStreams"].([]map[string]any); ok && len(existing) > 0 {
		return true
	}
	return false
}

// releaseVersionSourcesWith renders a resolved version menu. PlaybackInfo can
// pass prefetched handles and track choices to avoid doing those reads twice.
func (i *instance) releaseVersionSourcesWith(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, title frontend.Title, variants []frontend.ReleaseVariant, auto map[string]any, prefetch *releaseMenuPrefetch) []any {
	if len(variants) < 2 {
		return nil
	}
	if prefetch != nil && !prefetch.wait(len(variants)) {
		prefetch = nil
	}
	choice := func(n int) *viewerStreamChoice {
		if prefetch == nil {
			return nil
		}
		return &prefetch.choices[n]
	}
	out := make([]any, 0, len(variants))
	compactLabels := make(map[string]bool, len(variants))
	if auto != nil {
		auto["Name"] = autoVersionName
		hadProbedStreams := auto["SupportsProbing"] == true
		for n, v := range variants {
			if v.Auto {
				if v.MenuEdition != "" {
					auto["Name"] = editionSourceName(quality.VariantLabel(v), v.MenuEdition)
				}
				if compactMediaBrowserVersion(v) {
					auto["Name"] = compactMediaBrowserName(v, scope.Device.Language, compactLabels)
				}
				i.applyVersionMediaFacts(auto, ids.RatingKeyGUID(key), v.DisplayMedia(title.Runtime))
				if !hadProbedStreams && auto["SupportsProbing"] == true {
					if c := choice(n); c == nil {
						i.viewerStreamDefaults(r, scope.Viewer, key, title.Language, auto, v.Info)
					} else if c.ok {
						i.applyViewerStreams(auto, v.Info, c.selection)
					}
					applyPreferredAudio(auto, v.PreferredAudioStream)
				}
				break
			}
		}
		out = append(out, auto)
	}
	var batched map[string]string
	if batch, ok := i.host.VersionHandles.(frontend.VersionHandleBatch); ok {
		if releases := menuReleases(variants); len(releases) > 0 {
			if prefetch != nil && prefetch.issueErr == nil && prefetch.handles != nil {
				batched = prefetch.handles
			} else {
				start := time.Now()
				batched, _ = i.issueMenuHandles(r, scope, key, batch, releases)
				if prefetch != nil {
					prefetch.issueTook += time.Since(start)
				}
			}
		}
	}
	offered := 0
	usedFiles := versionDisplayFiles(title, auto)
	usedLabels := map[string]bool{autoVersionName: true}
	for n, v := range variants {
		if v.Auto {
			continue
		}
		var (
			source map[string]any
			ok     bool
		)
		if batched != nil {
			source, ok = i.releaseVersionSourceWithHandle(r, scope, key, title.Language, v, batched[v.Release.ID], choice(n))
		} else {
			source, ok = i.releaseVersionSource(r, scope, key, title.Language, v, choice(n))
		}
		if !ok {
			continue
		}
		name := source["Name"].(string)
		if compactMediaBrowserVersion(v) && v.ID != frontend.MoreVersionsSelector {
			name = versionPickerCodec(v, compactMediaBrowserName(v, scope.Device.Language, compactLabels))
		}
		source["Name"] = quality.DistinctVersionLabel(name, usedLabels)
		fileMedia := v.Info
		if fileMedia.Container == "" {
			fileMedia.Container = v.Release.Info.Container
		}
		versionDisplayFile(source, title, quality.FileVersionLabel(v), fileMedia, usedFiles)
		out = append(out, source)
		offered++
	}
	if offered == 0 {
		return nil
	}
	return out
}

func compactMediaBrowserVersion(v frontend.ReleaseVariant) bool {
	return v.Availability != "" || frontend.IsExplicitVersionSlotSelector(v.ID)
}

func compactMediaBrowserName(v frontend.ReleaseVariant, language string, used map[string]bool) string {
	edition := v.MenuEdition
	v.MenuEdition = ""
	return editionSourceName(quality.CompactVersionMenuLabel(v, language, "", false, used), edition)
}

// menuReleases lists the distinct non-Auto releases a version list issues
// handles for, in variant order.
func menuReleases(variants []frontend.ReleaseVariant) []string {
	releases := make([]string, 0, len(variants))
	seen := make(map[string]bool, len(variants))
	for _, v := range variants {
		if v.Auto || v.Release.ID == "" || seen[v.Release.ID] {
			continue
		}
		seen[v.Release.ID] = true
		releases = append(releases, v.Release.ID)
	}
	return releases
}

// issueMenuHandles issues (or, for a quiet read, previews) the handles of a
// version list in one batch.
func (i *instance) issueMenuHandles(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, batch frontend.VersionHandleBatch, releases []string) (map[string]string, error) {
	ctx := i.identityContext(r)
	if frontend.QuietIdentity(ctx) {
		// The published menu can lose a selector during a refresh. Keep
		// eligible siblings from the same policy check instead of falling
		// back to a new playback preview for each selector.
		if available, ok := i.host.VersionHandles.(frontend.AvailableVersionHandles); ok {
			handles, err := available.IssueAvailableVersions(ctx, scope, key, releases)
			if errors.Is(err, frontend.ErrNotFound) {
				return map[string]string{}, nil
			}
			return handles, err
		}
		if preview, ok := i.host.VersionHandles.(frontend.VersionHandlePreview); ok {
			return preview.PreviewVersionHandles(ctx, scope, key, releases)
		}
	}
	if available, ok := batch.(frontend.AvailableVersionHandleBatch); ok {
		batched, err := available.IssueAvailable(ctx, scope, key, releases)
		if batched == nil {
			batched = map[string]string{}
		}
		return batched, err
	}
	return batch.IssueBatch(ctx, scope, key, releases)
}

// releaseMenuPrefetch is the version list's handle batch and per-variant
// track defaults, started once PlaybackInfo's plan settled that the list is
// sent, so they run alongside the session open, the stream start and the
// subtitle wait instead of after them. Fields other than done are written by
// its goroutines before done closes and read by the handler only after wait.
type releaseMenuPrefetch struct {
	done chan struct{}
	// handles and issueErr are the batch result; handles stays nil when no
	// batch ran ahead (no batch capability or no release).
	handles  map[string]string
	issueErr error
	// choices holds one track selection per variant, by index.
	choices      []viewerStreamChoice
	issueTook    time.Duration
	defaultsTook time.Duration
	// waited and consumed are the handler's own bookkeeping.
	waited   time.Duration
	consumed bool
}

// prefetchReleaseMenu starts the reads (and the handle batch's write) that
// releaseVersionSourcesWith would otherwise do after the stream started.
// Each goroutine works on its own copy of the variants' facts.
func (i *instance) prefetchReleaseMenu(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, original string, variants []frontend.ReleaseVariant) *releaseMenuPrefetch {
	if len(variants) < 2 {
		return nil
	}
	p := &releaseMenuPrefetch{done: make(chan struct{}), choices: make([]viewerStreamChoice, len(variants))}
	media := make([]frontend.MediaInfo, len(variants))
	for n, v := range variants {
		media[n] = v.Info
		media[n].Streams = slices.Clone(v.Info.Streams)
	}
	releases := menuReleases(variants)
	var wg sync.WaitGroup
	if batch, ok := i.host.VersionHandles.(frontend.VersionHandleBatch); ok && len(releases) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			p.handles, p.issueErr = i.issueMenuHandles(r, scope, key, batch, releases)
			p.issueTook = time.Since(start)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		start := time.Now()
		for n := range media {
			p.choices[n].selection, p.choices[n].ok = i.selectViewerStreams(r, scope.Viewer, key, original, media[n])
		}
		p.defaultsTook = time.Since(start)
	}()
	go func() {
		wg.Wait()
		close(p.done)
	}()
	return p
}

// wait blocks until the prefetch finished and reports whether it belongs to
// a list of n variants.
func (p *releaseMenuPrefetch) wait(n int) bool {
	if p == nil {
		return false
	}
	start := time.Now()
	<-p.done
	p.waited += time.Since(start)
	p.consumed = true
	return len(p.choices) == n
}

// issueReleaseHandle returns the scoped handle for one release, or "" when
// this viewer cannot be issued it.
// autoSwitchPlan plans Auto's switch to release exactly as a client pick of
// that version is planned: through its scoped handle and exact release. The
// session is then bound to the handle returned as the MediaSource Id, so the
// stream the client opens with it matches the session.
func (i *instance) autoSwitchPlan(ctx context.Context, r *http.Request, scope frontend.VersionScope, base frontend.PlanRequest, release string) (frontend.PlanRequest, frontend.PlayPlan, string, bool) {
	handle := i.issueReleaseHandle(r, scope, base.Item, release)
	if handle == "" {
		return base, frontend.PlayPlan{}, "", false
	}
	alt := base
	alt.Version, alt.ResolvedRelease = handle, release
	alt.Intent.ExactVersion, alt.Intent.AutoVersion = true, true
	plan, err := i.host.Sessions.Plan(ctx, alt)
	if err != nil || plan.Estimated || plan.Media.Estimated {
		return base, frontend.PlayPlan{}, "", false
	}
	return alt, plan, handle, true
}

// tryCompatibleRelease probes other ranked releases after Auto's actual
// source failed negotiation. Estimates can omit the tracks that decide
// compatibility, so only a successful foreground plan can replace Auto.
func (i *instance) tryCompatibleRelease(ctx context.Context, r *http.Request, scope frontend.VersionScope, base frontend.PlanRequest, variants []frontend.ReleaseVariant) (frontend.PlanRequest, frontend.PlayPlan, string, string) {
	for _, variant := range variants[1:] {
		if ctx.Err() != nil {
			break
		}
		if variant.Release.ID == "" || variant.Release.ID == variants[0].Release.ID {
			continue
		}
		if alt, plan, handle, ok := i.autoSwitchPlan(ctx, r, scope, base, variant.Release.ID); ok {
			return alt, plan, variant.Release.ID, handle
		}
	}
	return base, frontend.PlayPlan{}, "", ""
}

func (i *instance) issueReleaseHandle(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, release string) string {
	if i.host.VersionHandles == nil || release == "" {
		return ""
	}
	handle, err := i.host.VersionHandles.Issue(i.identityContext(r), scope, key, release)
	if err != nil {
		return ""
	}
	return handle
}

// authorizePlaybackItem verifies that key is visible to viewer on this surface
// using the same single-lookup path as item detail (StoredItem when available,
// avoiding full detail enrichment). When Experience is unset (minimal unit
// hosts), it reports allowed so isolated handler tests keep their setup.
func (i *instance) authorizePlaybackItem(r *http.Request, v *frontend.Viewer, key frontend.RatingKey) (frontend.Title, bool) {
	if i.host.Experience == nil {
		return frontend.Title{}, true
	}
	if key == 0 || v == nil {
		return frontend.Title{}, false
	}
	detail, err := i.storedItem(r, v, key)
	return detail.Title, err == nil
}

func (i *instance) storedItem(r *http.Request, v *frontend.Viewer, key frontend.RatingKey) (frontend.ItemDetail, error) {
	req := frontend.ItemRequest{Viewer: v, Device: device(r), Key: key}
	if stored, ok := i.host.Experience.(interface {
		StoredItem(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error)
	}); ok {
		return stored.StoredItem(i.identityContext(r), req)
	}
	return i.host.Experience.Item(i.identityContext(r), req)
}

// playbackTitle loads the title facts the variants service needs. It uses
// StoredItem when available to avoid full detail enrichment on PlaybackInfo.
func (i *instance) playbackTitle(r *http.Request, v *frontend.Viewer, key frontend.RatingKey) (frontend.Title, bool) {
	if i.host.Experience == nil || key == 0 || v == nil {
		return frontend.Title{}, false
	}
	title, ok := i.authorizePlaybackItem(r, v, key)
	if !ok || title.Title == "" {
		return frontend.Title{}, false
	}
	return title, true
}

// selectedVersionSource describes an authorized version opened as its own
// item. Ranked releases can have a handle even when the base detail has no
// matching edition. Swiftfin needs a source on the item before PlaybackInfo.
func (i *instance) selectedVersionSource(r *http.Request, scope frontend.VersionScope, title frontend.Title, key frontend.RatingKey, handle, releaseID string, variants []frontend.ReleaseVariant) map[string]any {
	for _, candidate := range variants {
		if !candidate.Auto && (candidate.Release.ID == releaseID || candidate.ID == releaseID) {
			if source, ok := i.releaseVersionSourceWithHandle(r, scope, key, title.Language, candidate, handle, nil); ok {
				return source
			}
		}
	}
	// PlaybackInfo can discover the requested copy's tracks when there are
	// no stored facts for it.
	return i.mediaSourceDTO(handle, frontend.MediaInfo{Estimated: true})
}

func (i *instance) unselectedVersionSources(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, title frontend.Title, variants []frontend.ReleaseVariant, selector string) []any {
	auto := i.defaultMediaSource(withListMediaEstimate(r), scope.Viewer, "", key)
	auto["Name"] = autoVersionName
	remaining := withoutSelectedVersion(variants, selector)
	if sources := i.releaseVersionSourcesWith(r, scope, key, title, remaining, auto, nil); sources != nil {
		return sources
	}
	if len(remaining) == 1 && remaining[0].Auto {
		info := remaining[0].Info
		i.applyVersionMediaFacts(auto, ids.RatingKeyGUID(key), info)
		i.viewerStreamDefaults(r, scope.Viewer, key, title.Language, auto, info)
		applyPreferredAudio(auto, remaining[0].PreferredAudioStream)
	}
	return []any{auto}
}

// versionFirstSources keeps the requested handle first and replaces any
// duplicate entry from the menu. The selected source owns its own tracks.
func versionFirstSources(selected map[string]any, menu []any) []any {
	handle, _ := selected["Id"].(string)
	out := make([]any, 1, len(menu)+1)
	out[0] = selected
	for _, raw := range menu {
		source := raw.(map[string]any)
		id, _ := source["Id"].(string)
		if !sameVersionHandle(id, handle) {
			out = append(out, source)
		}
	}
	return out
}

// withoutSelectedVersion keeps Auto and the alternatives to the explicit
// release or slot. An offered slot can acquire a concrete release after the
// viewer picks it, so match both selector forms.
func withoutSelectedVersion(variants []frontend.ReleaseVariant, selector string) []frontend.ReleaseVariant {
	return slices.DeleteFunc(slices.Clone(variants), func(v frontend.ReleaseVariant) bool {
		return !v.Auto && (v.ID == selector || v.Release.ID == selector)
	})
}

func detailVersionSelector(version frontend.Version) string {
	if version.ReleaseID != "" && !frontend.IsAutoVersionSelector(version.ID) {
		return version.ReleaseID
	}
	return version.ID
}

func detailMenuVariant(v frontend.Version, auto bool) frontend.ReleaseVariant {
	return frontend.ReleaseVariant{
		ID: v.ID, Auto: auto, Label: v.Name, MenuEdition: v.MenuEdition,
		Availability: v.Display.Availability, Info: v.Media,
		Release: frontend.Release{ID: v.ReleaseID, Info: v.Display.ReleaseInfo, Size: v.Display.Size},
	}
}

// detailSources builds the MediaSources list for a single item page. With an
// selected Jellyfin version the same menu is shown with that copy first.
// Returns nil when no source applies.
func (i *instance) detailSources(r *http.Request, v *frontend.Viewer, token string, d *frontend.ItemDetail, key frontend.RatingKey, versionID, releaseID string) []any {
	keepMenu := versionID != "" && i.protocol == "jellyfin"
	fullMenu := releaseID == "" || keepMenu
	var selected map[string]any
	sources := make([]any, 0, len(d.Versions))
	var defaultSource map[string]any
	scope, scopeOK := i.listScope(r, v)
	if keepMenu || (fullMenu && scopeOK && i.host.Editions != nil &&
		(key.Kind() == frontend.KindMovie || key.Kind() == frontend.KindEpisode) &&
		(len(d.Versions) == 0 || strings.HasPrefix(d.Versions[0].ID, frontend.VersionSelectorPrefix))) {
		noteChangingVersionMenu(r)
	}
	if fullMenu && len(d.Versions) == 0 && scopeOK {
		if keepMenu {
			variants := i.releaseVariants(r, scope, d.Title)
			i.warmRankedSourceTracks(r, scope, d, variants, releaseID)
			selected = i.selectedVersionSource(r, scope, d.Title, key, versionID, releaseID, variants)
			if len(variants) == 0 {
				return []any{selected}
			}
			return versionFirstSources(selected, i.unselectedVersionSources(r, scope, key, d.Title, variants, releaseID))
		}
		i.refillDetailSearch(r, v, scope.Device.ID, d.Title)
		defaultSource = i.defaultMediaSource(r, v, token, key)
		variants := i.releaseVariants(r, scope, d.Title)
		i.warmRankedSourceTracks(r, scope, d, variants, "")
		if versionSources := i.releaseVersionSources(r, scope, key, d.Title, variants, defaultSource); versionSources != nil {
			return versionSources
		}
	}
	if releaseID == "" && scopeOK && v != nil && scope.Device.ID != "" &&
		len(d.Versions) > 0 && strings.HasPrefix(d.Versions[0].ID, frontend.VersionSelectorPrefix) &&
		i.refillDetailSearch(r, v, scope.Device.ID, d.Title) &&
		slices.ContainsFunc(d.Versions, func(version frontend.Version) bool {
			return version.ReleaseID == "" || strings.HasPrefix(version.ReleaseID, frontend.VersionSelectorPrefix)
		}) {
		// Read the same cache-only detail projection again so release facts
		// can fill the slots while unfilled slots keep their selectors.
		ctx := frontend.WithColdDetail(i.identityContext(r), key)
		refreshed, err := i.host.Experience.Item(ctx, frontend.ItemRequest{Viewer: v, Device: scope.Device, Key: key, VersionsOnly: true})
		if err == nil {
			if len(refreshed.Versions) >= len(d.Versions) {
				d.Versions = refreshed.Versions
			} else {
				// Fill the existing slots even when this read found too few
				// sources to replace the menu in full.
				d.Versions = slices.Clone(d.Versions)
				for _, version := range refreshed.Versions {
					if version.ReleaseID == "" || strings.HasPrefix(version.ReleaseID, frontend.VersionSelectorPrefix) {
						continue
					}
					if n := slices.IndexFunc(d.Versions, func(old frontend.Version) bool { return old.ID == version.ID }); n >= 0 {
						d.Versions[n] = version
					}
				}
			}
		}
	}
	if scopeOK {
		i.warmListedSourceTracks(r, scope, d, releaseID)
	}
	// The authorized item projection already chose these sources. Issuing
	// them through a second menu read can miss a fresh search or use different
	// client capabilities and silently omit the selected versions.
	var projectedHandles map[string]string
	if projected, ok := i.host.VersionHandles.(frontend.ProjectedVersionHandles); ok &&
		fullMenu && scopeOK && len(d.Versions) > 0 &&
		strings.HasPrefix(d.Versions[0].ID, frontend.VersionSelectorPrefix) && !frontend.QuietIdentity(i.identityContext(r)) {
		selectors := make([]string, 0, len(d.Versions)-1)
		for _, version := range d.Versions[1:] {
			selectors = append(selectors, detailVersionSelector(version))
		}
		if len(selectors) > 0 {
			projectedHandles, _ = projected.IssueProjectedVersions(i.identityContext(r), scope, key, selectors)
		}
	}
	var admittedHandles map[string]string
	admittedBatch := false
	if source, ok := i.host.VersionHandles.(frontend.AvailableVersionHandles); ok && scopeOK {
		var selectors []string
		seen := make(map[string]bool, len(d.Versions))
		for n, version := range d.Versions {
			chosen := keepMenu && !frontend.IsAutoVersionSelector(version.ID) && (version.ID == releaseID || version.ReleaseID == releaseID)
			if chosen || !fullMenu && version.ID != releaseID && version.ReleaseID != releaseID ||
				n == 0 && fullMenu && strings.HasPrefix(version.ID, frontend.VersionSelectorPrefix) {
				continue
			}
			selector := detailVersionSelector(version)
			if projectedHandles[selector] == "" && !seen[selector] {
				seen[selector] = true
				selectors = append(selectors, selector)
			}
		}
		if len(selectors) > 0 {
			var err error
			admittedHandles, err = source.IssueAvailableVersions(i.identityContext(r), scope, key, selectors)
			admittedBatch = err == nil
		}
	}
	needDefault := !scopeOK || len(d.Versions) == 0
	// autoListed is set once the Auto slot is listed: it is the item's
	// default source, so a version whose handle cannot be issued must not
	// add that same source a second time.
	autoListed := false
	usedLabels := map[string]bool{autoVersionName: true}
	compactLabels := make(map[string]bool, len(d.Versions))
	compactMenu := fullMenu && len(d.Versions) > 1 && d.Versions[0].ID == frontend.KindAutoVersionID &&
		slices.ContainsFunc(d.Versions, func(v frontend.Version) bool { return v.Display.Availability != "" || v.Display.FileLabel != "" })
	var usedFiles map[string]bool
	for n, version := range d.Versions {
		chosen := keepMenu && !frontend.IsAutoVersionSelector(version.ID) && (version.ID == releaseID || version.ReleaseID == releaseID)
		if (!fullMenu && version.ID != releaseID && version.ReleaseID != releaseID) || (chosen && selected != nil) {
			continue
		}
		// The first configured slot is Auto. Keep MediaBrowser's default
		// item identity for it; explicit alternatives still use scoped handles.
		if n == 0 && fullMenu && scopeOK && strings.HasPrefix(version.ID, frontend.VersionSelectorPrefix) {
			autoRequest := r
			if keepMenu {
				autoRequest = withListMediaEstimate(r)
			}
			auto := i.defaultMediaSource(autoRequest, v, token, key)
			hadProbedStreams := auto["SupportsProbing"] == true
			i.applyVersionMediaFacts(auto, ids.RatingKeyGUID(d.Title.Key), version.Media)
			usedFiles = versionDisplayFiles(d.Title, auto)
			name := version.Name
			if name == "" {
				name = autoVersionName
			}
			name = editionSourceName(name, version.MenuEdition)
			if compactMenu {
				name = compactMediaBrowserName(detailMenuVariant(version, true), scope.Device.Language, compactLabels)
			}
			auto["Name"] = name
			usedLabels[name] = true
			if !hadProbedStreams && auto["SupportsProbing"] == true {
				// The Auto slot is what the web client plays by default, so it
				// needs the viewer's track choice as much as a named version.
				i.viewerStreamDefaults(r, v, key, d.Title.Language, auto, version.Media)
				applyPreferredAudio(auto, version.PreferredAudioStream)
			}
			sources = append(sources, auto)
			autoListed = true
			continue
		}
		if !scopeOK {
			break
		}
		// A row describing a concrete file must keep that file when opened.
		// A cold slot has no release yet and can still discover its first copy.
		selector := detailVersionSelector(version)
		handle := projectedHandles[selector]
		if chosen {
			handle = versionID
		}
		if handle == "" && admittedBatch {
			handle = admittedHandles[selector]
			if scope.Protocol == "jellyfin" && key.IsLocalFileKey() && frontend.InfuseJellyfin(scope.Device.Client) {
				handle = strings.ReplaceAll(handle, "-", "")
			}
		}
		if handle != "" {
			i.listed.remember(scope, handle, key)
		} else if !admittedBatch {
			handle = i.detailVersionHandle(r, scope, key, selector)
		}
		if handle == "" {
			needDefault = true
			continue
		}
		if projectedHandles[selector] != "" || (selector == version.ID && frontend.VersionSlotLanguage(selector) != "") {
			if offers, ok := i.host.VersionHandles.(frontend.VersionOfferRecorder); ok {
				variant := frontend.ReleaseVariant{ID: version.ID, Label: version.Name, Info: version.Media}
				if selector != version.ID || !frontend.IsExplicitVersionSlotSelector(selector) {
					variant.Release.ID = selector
				}
				offers.RememberVersionOffer(scope, handle, variant)
			}
		}
		source := i.mediaSourceDTO(handle, version.Media)
		name := version.Name
		if name == "" {
			name = quality.VersionLabelFromMedia(frontend.Release{}, version.Media)
		}
		name = editionSourceName(name, version.MenuEdition)
		if compactMenu {
			name = compactMediaBrowserName(detailMenuVariant(version, false), scope.Device.Language, compactLabels)
		}
		source["Name"] = quality.DistinctVersionLabel(name, usedLabels)
		i.versionSourceFacts(source, version)
		plan := frontend.PlanRequest{Viewer: v, Device: scope.Device, Protocol: i.protocol, Item: key, Version: handle, Caps: scope.Caps, Intent: frontend.PlayIntent{Estimate: true, ExactVersion: true, AllowVersionFallback: true, KeepVersion: true, Options: frontend.DecideOptions{DirectPlay: true}}}
		if path := i.lazySourceURL(r, token, plan); path != "" {
			source["Path"] = path
		}
		if len(sources) == 0 {
			usedFiles = versionDisplayFiles(d.Title, source)
		} else {
			versionDisplayFile(source, d.Title, quality.VersionFileLabel(version), version.Media, usedFiles)
		}
		if i.protocol == "jellyfin" {
			offerJellyfinStatic(source, frontend.DecideOptions{DirectPlay: true, DirectStream: true})
		}
		i.mediaSourceDialect(source)
		if i.protocol == "emby" {
			i.embyMediaSourceDTO(source, ids.RatingKeyGUID(d.Title.Key), version.Media)
		}
		if i.protocol == "jellyfin" {
			i.jellyfinMediaSourceDTO(source, version.Media, false)
		}
		i.viewerStreamDefaults(r, v, key, d.Title.Language, source, version.Media)
		applyLanguageVersionAudioDefault(source, version.Media, version.ID)
		applyPreferredAudio(source, version.PreferredAudioStream)
		if chosen {
			selected = source
		} else {
			sources = append(sources, source)
		}
	}
	if needDefault && fullMenu && !autoListed {
		if defaultSource == nil {
			defaultSource = i.defaultMediaSource(r, v, token, key)
		}
		if len(d.Versions) == 1 && !keepMenu {
			info := d.Versions[0].Media
			hadProbedStreams := defaultSource["SupportsProbing"] == true
			i.applyVersionMediaFacts(defaultSource, ids.RatingKeyGUID(key), info)
			if !hadProbedStreams && defaultSource["SupportsProbing"] == true {
				i.viewerStreamDefaults(r, v, key, d.Title.Language, defaultSource, info)
				applyPreferredAudio(defaultSource, d.Versions[0].PreferredAudioStream)
			}
		}
		sources = append(sources, defaultSource)
	}
	if keepMenu {
		if selected == nil {
			variants := i.releaseVariants(r, scope, d.Title)
			i.warmRankedSourceTracks(r, scope, d, variants, releaseID)
			selected = i.selectedVersionSource(r, scope, d.Title, key, versionID, releaseID, variants)
		}
		return versionFirstSources(selected, sources)
	}
	if len(sources) == 0 {
		return nil
	}
	return sources
}
