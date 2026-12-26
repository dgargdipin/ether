package collections

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The Collection Studio API, used by internal/admin.

// ListSpecs returns every collection, owner-made first, then built-ins.
func (s *Service) ListSpecs(ctx context.Context) ([]core.CollectionSpec, error) {
	rows, err := s.loadRows(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]core.CollectionSpec, 0, len(rows))
	plugins, err := s.etherRowPlugins(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		v, visible := s.etherStudioView(r, plugins)
		if !visible {
			continue
		}
		if key, ok := localFacetSpec(r.spec); ok {
			// One count over the facet's titles; on an error the stored
			// count stands.
			if n, err := s.facetCount(ctx, key); err == nil {
				v.ItemCount = n
				if v.Limit > 0 {
					v.ItemCount = min(v.ItemCount, v.Limit)
				}
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// ListSpecsLight returns every collection's stored descriptor without
// counting facet items (used by Home
// Designer's AvailableRows, which only reads id, name, mediaType).
func (s *Service) ListSpecsLight(ctx context.Context) ([]core.CollectionSpec, error) {
	rows, err := s.loadRows(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]core.CollectionSpec, 0, len(rows))
	plugins, err := s.etherRowPlugins(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if v, visible := s.etherStudioView(r, plugins); visible {
			out = append(out, v)
		}
	}
	return out, nil
}

// AddonImportCounts counts only collections managed by the requested imports.
// The browse group is written with the spec and has a matching storage index.
func (s *Service) AddonImportCounts(ctx context.Context, addonIDs []string) (managed, removed map[string]int, err error) {
	managed, removed = map[string]int{}, map[string]int{}
	if len(addonIDs) == 0 {
		return managed, removed, nil
	}
	groups := make([]string, len(addonIDs))
	for i, id := range addonIDs {
		groups[i] = "addon:" + id
	}
	raw, err := json.Marshal(groups)
	if err != nil {
		return nil, nil, err
	}
	wanted := `SELECT value FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		wanted = `SELECT value FROM json_array_elements_text(CAST(? AS JSON))`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT spec_json FROM collections_specs
		WHERE browse_group<>'' AND browse_group IN (`+wanted+`)`, string(raw))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, nil, err
		}
		var spec core.CollectionSpec
		if err := json.Unmarshal(raw, &spec); err != nil || spec.AddonSync == nil {
			continue
		}
		id := spec.AddonSync.AddonID
		managed[id]++
		if spec.AddonSync.Removed {
			removed[id]++
		}
	}
	return managed, removed, rows.Err()
}

// GetSpec returns one collection by id (number or built-in slug).
func (s *Service) GetSpec(ctx context.Context, id string) (*core.CollectionSpec, error) {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, err
	}
	var plugins map[string]EtherRowPlugin
	if src, dynamic := etherSource(row.spec); dynamic && row.builtin {
		if _, fromPlugin := etherRowPlugin(src); fromPlugin {
			plugins, err = s.etherRowPlugins(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	v, visible := s.etherStudioView(row, plugins)
	if !visible {
		return nil, core.ErrNotFound
	}
	return &v, nil
}

// CreateSpec validates, saves and builds a new collection. The build is
// bounded; if it runs long it finishes in the background.
func (s *Service) CreateSpec(ctx context.Context, sp core.CollectionSpec) (*core.CollectionSpec, error) {
	s.normalizeScope(ctx, &sp)
	if err := s.validate(&sp); err != nil {
		return nil, err
	}
	row, err := s.insertRow(ctx, sp, 0)
	if err != nil {
		return nil, err
	}
	return s.afterSave(ctx, row)
}

// CreateSpecDeferred validates and saves a new collection without starting an
// immediate background build. Bulk imports use this so importing hundreds of
// remote catalogues lets the scheduler build them in bounded batches instead
// of launching a burst of concurrent upstream requests.
func (s *Service) CreateSpecDeferred(ctx context.Context, sp core.CollectionSpec) (*core.CollectionSpec, error) {
	s.normalizeScope(ctx, &sp)
	if err := s.validate(&sp); err != nil {
		return nil, err
	}
	row, err := s.insertRow(ctx, sp, 0)
	if err != nil {
		return nil, err
	}
	v := row.view()
	return &v, nil
}

// UpdateSpec replaces a collection. An Ether row keeps its original source kind.
func (s *Service) UpdateSpec(ctx context.Context, id string, sp core.CollectionSpec) (*core.CollectionSpec, error) {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.prepareUpdate(ctx, row, &sp); err != nil {
		return nil, err
	}
	if _, dynamic := etherSource(sp); dynamic {
		s.resolveEtherRowRuleNames(ctx, &sp)
	}
	keepBuild := row.buildHash != "" && !row.lastBuilt.IsZero() && membershipSpecEqual(row.spec, sp)
	if err := s.updateRow(ctx, row.id, sp, keepBuild); err != nil {
		return nil, err
	}
	s.forgetRowMemo(ctx)
	s.changed(row.id)
	row, err = s.rowByID(ctx, idString(row.id))
	if err != nil {
		return nil, err
	}
	if keepBuild {
		v := row.view()
		return &v, nil
	}
	return s.afterSave(ctx, row)
}

// prepareUpdate applies the Studio's validation rules to an existing collection.
func (s *Service) prepareUpdate(ctx context.Context, row *specRow, sp *core.CollectionSpec) error {
	if src, dynamic := etherSource(row.spec); row.builtin && dynamic {
		next, ok := etherSource(*sp)
		if !ok || next.Kind != src.Kind || next.List != src.List {
			return &ValidationError{Fields: map[string]string{"sources": "Keep this collection’s Ether row source"}}
		}
	}
	s.normalizeScope(ctx, sp)
	// If the owner swapped away from the synced add-on catalogue source,
	// detach the add-on sync metadata automatically.
	if sp.AddonSync != nil {
		wantKind := "plugin:" + sp.AddonSync.AddonID + "/" + sp.AddonSync.CatalogKey
		hasSyncedSource := false
		for _, src := range sp.Sources {
			if src.Kind == wantKind {
				hasSyncedSource = true
				break
			}
		}
		if !hasSyncedSource {
			sp.AddonSync = nil
		}
	}
	// Allow unchanged removed add-on sources so owners can hide from browse, rename
	// or reorganize a collection whose catalogue disappeared from its add-on.
	var allowMissing map[string]bool
	if row.spec.AddonSync != nil && row.spec.AddonSync.Removed {
		prevPlugins := map[string]bool{}
		for _, src := range row.spec.Sources {
			if strings.HasPrefix(src.Kind, "plugin:") {
				prevPlugins[src.Kind] = true
			}
		}
		if len(prevPlugins) > 0 {
			allowMissing = prevPlugins
		}
	}
	if err := s.validateWithExisting(sp, allowMissing); err != nil {
		return err
	}
	return nil
}

// UpdateSpecFromAddonSync applies a manifest-sync mutation to an existing
// collection, preserving built members whenever membership inputs did not
// change and optionally updating stored warnings (for example when a catalogue
// is removed from or restored by its add-on).
func (s *Service) UpdateSpecFromAddonSync(ctx context.Context, id string, mutate func(sp *core.CollectionSpec, prevWarnings []string) (warnings []string, setWarnings bool)) (*core.CollectionSpec, error) {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if row.builtin {
		return nil, core.ErrNotFound
	}
	sp := cloneSpec(row.spec)
	warnings, setWarnings := mutate(&sp, append([]string(nil), row.warnings...))
	s.normalizeScope(ctx, &sp)
	allowMissing := map[string]bool{}
	if sp.AddonSync != nil && sp.AddonSync.Removed {
		for _, src := range sp.Sources {
			if strings.HasPrefix(src.Kind, "plugin:") {
				allowMissing[src.Kind] = true
			}
		}
	}
	if err := s.validateWithExisting(&sp, allowMissing); err != nil {
		return nil, err
	}
	keepBuild := row.buildHash != "" && !row.lastBuilt.IsZero() && membershipSpecEqual(row.spec, sp)
	if err := s.updateRowWarnings(ctx, row.id, sp, keepBuild, warnings, setWarnings); err != nil {
		return nil, err
	}
	s.changed(row.id)
	fresh, err := s.rowByID(ctx, idString(row.id))
	if err != nil {
		return nil, err
	}
	v := fresh.view()
	return &v, nil
}

// membershipSpecEqual reports whether two normalized specs evaluate to the same
// persisted member set and order. Presentation and publication edits (targets,
// schedule, artwork, rotate, description, visibility, refresh) do not invalidate
// existing built members.
func membershipSpecEqual(a, b core.CollectionSpec) bool {
	type key struct {
		WatchOrder    bool
		ContentScope  []string
		MediaType     string                  `json:"mediaType"`
		Sources       []core.CollectionSource `json:"sources"`
		Match         string                  `json:"match"`
		Rules         []core.CollectionRule   `json:"rules"`
		Exclude       []core.CollectionRule   `json:"exclude"`
		ExcludeKeys   []string                `json:"excludeKeys"`
		Sort          string                  `json:"sort"`
		SortDesc      bool                    `json:"sortDesc"`
		Limit         int                     `json:"limit"`
		LocalOnly     bool                    `json:"localOnly"`
		ReleaseMode   string                  `json:"releaseMode"`
		LookaheadDays int                     `json:"lookaheadDays"`
		RandomName    string                  `json:"randomName,omitempty"`
	}
	makeKey := func(sp core.CollectionSpec) key {
		k := key{
			WatchOrder:    sp.WatchOrder,
			ContentScope:  sp.ContentScope,
			MediaType:     sp.MediaType,
			Sources:       sp.Sources,
			Match:         sp.Match,
			Rules:         sp.Rules,
			Exclude:       sp.Exclude,
			ExcludeKeys:   sp.ExcludeKeys,
			Sort:          sp.Sort,
			SortDesc:      sp.SortDesc,
			Limit:         sp.Limit,
			LocalOnly:     sp.LocalOnly,
			ReleaseMode:   sp.ReleaseMode,
			LookaheadDays: sp.LookaheadDays,
		}
		if sp.Sort == "random" {
			k.RandomName = sp.Name
		}
		return k
	}
	ja, errA := json.Marshal(makeKey(a))
	jb, errB := json.Marshal(makeKey(b))
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

func (s *Service) remoteBuildGate() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remoteGate == nil {
		s.remoteGate = make(chan struct{}, 2)
	}
	return s.remoteGate
}

func (s *Service) afterSave(ctx context.Context, row *specRow) (*core.CollectionSpec, error) {
	if _, dynamic := etherSource(row.spec); dynamic {
		return s.GetSpec(ctx, row.publicID())
	}
	if hasRemoteListSource(row.spec) {
		gate := s.remoteBuildGate()
		s.background.Start(func(parent context.Context) {
			select {
			case gate <- struct{}{}:
			case <-parent.Done():
				return
			}
			defer func() { <-gate }()
			bctx, cancel := context.WithTimeout(parent, 2*time.Minute)
			defer cancel()
			_, _ = s.build(bctx, row)
		})
		v := row.view()
		return &v, nil
	}
	bctx, cancel := context.WithTimeout(ctx, s.buildBudget)
	_, err := s.build(bctx, row)
	cancel()
	if err != nil {
		// build keeps running for other callers; the scheduler retries.
		s.log.Debug("collections: initial build did not finish", "id", row.publicID(), "err", err)
	}
	fresh, err := s.rowByID(ctx, idString(row.id))
	if err != nil {
		return nil, err
	}
	v := fresh.view()
	return &v, nil
}

// DeleteSpec deletes an owner collection.
func (s *Service) DeleteSpec(ctx context.Context, id string) error {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return err
	}
	if err := s.deleteSpecRow(ctx, row); err != nil {
		return err
	}
	s.forgetRowMemo(ctx)
	s.changed(row.id)
	return nil
}

// DeleteSpecIf removes an owner collection only while its spec still matches
// and the caller's usage check succeeds under the page save lock.
func (s *Service) DeleteSpecIf(ctx context.Context, id string, unchanged func(core.CollectionSpec) bool, unused func() bool) error {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return err
	}
	if row.builtin {
		return conflictError{ErrBuiltIn}
	}
	if !unchanged(row.view()) {
		return conflictError{errors.New("This collection has changed.")}
	}
	if err := s.deleteRowMatching(ctx, row.id, row, func() error {
		if !unused() {
			return conflictError{errors.New("This collection is used on a page.")}
		}
		return nil
	}); err != nil {
		return err
	}
	s.forgetRowMemo(ctx)
	s.changed(row.id)
	return nil
}

func (s *Service) deleteSpecRow(ctx context.Context, row *specRow) error {
	if row.builtin {
		return conflictError{ErrBuiltIn}
	}
	return s.deleteRow(ctx, row.id)
}

// Rebuild evaluates a collection now.
func (s *Service) Rebuild(ctx context.Context, id string) (*core.CollectionSpec, error) {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, dynamic := etherSource(row.spec); dynamic {
		sp := row.view()
		if s.resolveEtherRowRuleNames(ctx, &sp) {
			if err := s.writeSpecUpdate(ctx, row.id, sp, true, nil, false, row); err != nil {
				return nil, err
			}
			s.forgetRowMemo(ctx)
			s.changed(row.id)
		}
		return s.GetSpec(ctx, row.publicID())
	}
	s.invalidate(row.id)
	ctx = context.WithValue(ctx, freshListContextKey{}, true)
	if _, err := s.build(ctx, row); err != nil {
		return nil, err
	}
	fresh, err := s.rowByID(ctx, idString(row.id))
	if err != nil {
		return nil, err
	}
	v := fresh.view()
	return &v, nil
}

// SavedBuild reads the shared titles and time from the same persisted build.
// It does not evaluate the spec or refresh its sources.
func (s *Service) SavedBuild(ctx context.Context, id string) ([]core.Title, time.Time, error) {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, time.Time{}, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT s.last_built_at, s.item_count, m.key, COALESCE(p.token, '')
		FROM collections_specs s
		LEFT JOIN collections_members m ON m.spec_id=s.id AND m.shared=1
		LEFT JOIN collections_plugin_members p ON p.spec_id=m.spec_id AND p.pos=m.pos
		WHERE s.id=? ORDER BY m.pos`, row.id)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer rows.Close()
	var builtAt int64
	var count int
	var rawRows []storedMemberRow
	for rows.Next() {
		var key sql.NullInt64
		var itemRef string
		if err := rows.Scan(&builtAt, &count, &key, &itemRef); err != nil {
			return nil, time.Time{}, err
		}
		if key.Valid && len(rawRows) < count {
			rawRows = append(rawRows, storedMemberRow{specID: row.id, key: core.RatingKey(key.Int64), shared: 1, itemRef: itemRef})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, err
	}
	resolved, err := s.resolveStoredMemberRows(ctx, rawRows)
	if err != nil {
		return nil, time.Time{}, err
	}
	keys := make([]core.RatingKey, 0, len(resolved))
	for _, r := range resolved {
		keys = append(keys, r.key)
	}
	items, err := s.serveMemberTitles(ctx, keys, true)
	return items, unixStamp(builtAt), err
}

// Preview evaluates an unsaved spec and returns the first n titles. It
// reads only the catalogue titles the spec's rules could match.
func (s *Service) Preview(ctx context.Context, sp core.CollectionSpec, n int) (*core.CollectionPreview, error) {
	return s.preview(ctx, sp, n, false)
}

// PreviewBuild evaluates the same sources as Preview, with membership before
// display truncation and before per-viewer rules and ordering are applied.
func (s *Service) PreviewBuild(ctx context.Context, sp core.CollectionSpec, n int) (*core.CollectionPreview, error) {
	return s.preview(ctx, sp, n, true)
}

func (s *Service) preview(ctx context.Context, sp core.CollectionSpec, n int, compareBuild bool) (*core.CollectionPreview, error) {
	started := time.Now()
	if n <= 0 || n > 200 {
		n = 60
	}
	s.normalizeScope(ctx, &sp)
	// A preview is of an unsaved draft: everything must be valid except
	// that it may not have a name yet.
	named := sp
	if named.Name == "" {
		named.Name = "Untitled"
	}
	if err := s.validate(&named); err != nil {
		return nil, err
	}
	if IsSearchPreview(ctx) && describesNothing(named) {
		return &core.CollectionPreview{Items: []core.Title{}, Warnings: []string{}}, nil
	}
	if _, dynamic := etherSource(named); dynamic {
		var viewer *core.User
		if auth := s.authDep(); auth != nil {
			viewer, _ = auth.Owner(ctx)
		}
		items, err := s.etherRowTitles(ctx, named, viewer)
		if err != nil {
			return nil, err
		}
		return &core.CollectionPreview{Total: len(items), Items: items[:min(n, len(items))], Warnings: []string{}, TookMs: time.Since(started).Milliseconds()}, nil
	}
	pluginPreview := false
	for _, src := range named.Sources {
		if backgroundOnlySource(src) {
			pluginPreview = true
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			break
		}
	}
	ctx = context.WithValue(ctx, previewContextKey{}, true)
	res, err := s.evaluate(ctx, named, evalOptions{seed: named.Name})
	if err != nil {
		if pluginPreview && errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("plugin list preview timed out: %w", err)
		}
		return nil, err
	}
	keys := res.keys
	var buildItems []core.Title
	if compareBuild && !res.incomplete {
		count := min(len(keys), res.itemCount())
		buildItems = make([]core.Title, 0, count)
		for _, key := range keys {
			if len(buildItems) == count {
				break
			}
			if e := res.snap.entries[key]; e != nil && !res.unshared[key] {
				buildItems = append(buildItems, e.card())
			}
		}
	}
	warnings := res.warnings
	if len(res.personal)+len(res.personalX) > 0 {
		var owner *core.User
		if auth := s.authDep(); auth != nil {
			owner, _ = auth.Owner(ctx)
		}
		if owner != nil {
			keys = s.filterForUser(ctx, keys, personalRules{include: res.personal, exclude: res.personalX, any: res.spec.Match == MatchAny, unshared: res.unshared}, &core.User{ID: owner.ID}, res.snap)
			warnings = append(warnings, "watched and in-progress rules are shown for "+firstNonEmpty(owner.Title, owner.Username, "the owner")+"; each viewer sees their own")
		} else {
			warnings = append(warnings, "watched and in-progress rules are applied per viewer in Plex")
		}
	}
	total := len(keys)
	if res.total > len(res.keys) {
		total += res.total - len(res.keys)
	}
	matchedTotal := total
	if sp.Limit > 0 && total > sp.Limit {
		total = sp.Limit
	}
	if sp.Limit > 0 && len(keys) > sp.Limit {
		keys = keys[:sp.Limit]
	}
	if sp.Sort == "personal" {
		warnings = append(warnings, "shown by popularity; each viewer gets their own order")
	}
	if sp.Rotate != nil && sp.Rotate.Size > 0 && sp.Rotate.Size < total {
		warnings = append(warnings, fmt.Sprintf("Plex shows a rotating %d of these %d, changing %s", sp.Rotate.Size, total, sp.Rotate.Every))
	}
	if len(keys) > n {
		keys = keys[:n]
	}
	items := make([]core.Title, 0, len(keys))
	for _, k := range keys {
		if e := res.snap.entries[k]; e != nil {
			items = append(items, e.card())
		}
	}
	if warnings == nil {
		warnings = []string{}
	}
	preview := &core.CollectionPreview{Total: total, MatchedTotal: matchedTotal, Items: items, Warnings: warnings, TookMs: time.Since(started).Milliseconds(), BuildItems: buildItems}
	for _, rules := range [][]core.CollectionRule{sp.Rules, sp.Exclude} {
		for _, rule := range rules {
			if rule.Field == "popularity" {
				preview.PopularityRange = s.popularityRange(ctx)
				return preview, nil
			}
		}
	}
	return preview, nil
}

// popularitySample is how many scores the catalogue's popularity range is
// read from.
const popularitySample = 256

// popularityRange is the middle 80% of the catalogue's positive popularity
// scores, a hint for writing popularity rules. It is estimated from a fixed
// sample spread across the catalogue (catalog.Mirror.PopularitySample), so
// it reads the same number of rows whatever the catalogue's size.
func (s *Service) popularityRange(ctx context.Context) *core.CollectionPopularityRange {
	sample, err := s.mirror.PopularitySample(ctx, popularitySample)
	if err != nil || len(sample) == 0 {
		return nil
	}
	slices.Sort(sample)
	n := len(sample)
	return &core.CollectionPopularityRange{Low: sample[(n-1)/10], High: sample[(n-1)*9/10]}
}

// Templates returns the curated starting points.
func (s *Service) Templates() []core.CollectionTemplate { return Templates() }

// ---------------------------------------------------------------------------
// Artwork

// ErrNoArtwork means no poster could be produced (no renderer, no members).
var ErrNoArtwork = fmt.Errorf("no artwork for this collection: %w", core.ErrNotFound)

// Artwork renders (or fetches, for tmdb/custom modes) a collection's
// poster at width w. It returns the image, its content type and when it
// last changed.
func (s *Service) Artwork(ctx context.Context, id string, w int) ([]byte, string, time.Time, error) {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	if autoNetworkPoster(row.spec) {
		return s.artworkFor(ctx, row, nil, w)
	}
	if src, dynamic := etherSource(row.spec); dynamic && row.spec.Artwork.Mode != "custom" {
		return s.etherRowArtwork(ctx, row, src, w)
	}
	keys, ms, err := s.serveWithMembers(ctx, row, nil, true)
	if err != nil {
		keys = nil
	}
	return s.artworkFor(ctx, row.withMembership(ms), keys, w)
}

// CollectionArtwork serves generated posters to Plex for owner collections
// (the thumb/poster elements). ok is false for anything else, so the
// caller falls back to TMDB artwork.
func (s *Service) CollectionArtwork(ctx context.Context, user *core.User, key core.RatingKey, element string, w int) ([]byte, string, bool, error) {
	if key.Kind() != core.KindSmart {
		return nil, "", false, nil
	}
	if key.IsHomeNetwork() {
		switch element {
		case "thumb", "poster", "composite", "network-fallback-poster":
		default:
			return nil, "", false, nil
		}
		card, err := s.Get(ctx, user, key)
		if err != nil {
			return nil, "", false, err
		}
		if card.LogoIsWordmark && element != "network-fallback-poster" && s.images != nil {
			data, ct, err := s.images.GetRaster(ctx, card.LogoPath, w)
			if err == nil {
				return data, ct, true, nil
			}
		}
		fallback := card.PosterPath
		if card.LogoIsWordmark {
			fallback = card.NetworkFallbackLogo
		}
		if s.art == nil {
			return nil, "", false, nil
		}
		data, ct, err := s.networkPoster(ctx, card.Title, fallback, "", w)
		return data, ct, err == nil, err
	}
	if s.art == nil {
		return nil, "", false, nil
	}
	base, section := s.collectionSection(ctx, key)
	row, err := s.rowByKey(ctx, base)
	if err != nil || !visible(row, user) || section != "" && row.spec.MediaType != MediaMixed {
		return nil, "", false, nil
	}
	switch element {
	case "thumb", "poster", "composite":
	case "art", "background":
		if row.spec.Artwork.Mode != "custom" || strings.TrimSpace(row.spec.Artwork.URL) == "" {
			return nil, "", false, nil
		}
	default:
		return nil, "", false, nil
	}
	if (element == "thumb" || element == "poster" || element == "composite") && s.images != nil &&
		(row.spec.Artwork.Mode == "" || row.spec.Artwork.Mode == "auto") {
		art := s.networkCollectionArtwork(ctx, row.spec)
		if art.LogoIsWordmark {
			if data, ct, err := s.images.GetRaster(ctx, art.LogoPath, w); err == nil {
				return data, ct, true, nil
			}
		}
	}
	if autoNetworkPoster(row.spec) {
		data, ct, _, err := s.artworkFor(ctx, row, nil, w)
		return data, ct, err == nil, err
	}
	keys, err := s.serve(ctx, row, user, true)
	if err != nil {
		return nil, "", false, nil
	}
	keys = s.sectionKeysFor(ctx, keys, section)
	data, ct, _, err := s.artworkFor(ctx, row, keys, w)
	if err != nil {
		return nil, "", false, nil
	}
	return data, ct, true, nil
}

// posterWidths are the widths collection posters are rendered at. Requests
// snap up to one of them, so a client asking for every width from 150 to
// 2560 shares a handful of cached renders instead of filling the poster
// cache (and the CPU) with one render per width.
var posterWidths = []int{150, 300, 450, 600, 900, 1200, 1920, 2560}

func posterWidth(w int) int {
	if w <= 0 {
		return 0 // the renderer's default
	}
	for _, b := range posterWidths {
		if w <= b {
			return b
		}
	}
	return posterWidths[len(posterWidths)-1]
}

func (s *Service) artworkFor(ctx context.Context, row *specRow, keys []core.RatingKey, w int) ([]byte, string, time.Time, error) {
	w = posterWidth(w)
	stamp := row.stamp()
	art := row.spec.Artwork
	if autoNetworkPoster(row.spec) {
		data, ct, err := s.networkPoster(ctx, row.spec.Name, networkLogos[strings.ToLower(row.spec.Name)], art.Accent, w)
		return data, ct, stamp, err
	}
	if s.images != nil {
		switch art.Mode {
		case "custom":
			var data []byte
			var ct string
			var err error
			if strings.HasPrefix(art.URL, "/") {
				data, ct, err = s.images.Get(ctx, art.URL, w)
			} else {
				data, ct, err = s.images.GetURL(ctx, art.URL)
			}
			if err == nil {
				return data, ct, stamp, nil
			}
			s.log.Debug("collections: custom artwork", "id", row.publicID(), "err", err)
		case "tmdb":
			if p := s.tmdbCollectionPoster(ctx, row.spec); p != "" {
				if data, ct, err := s.images.Get(ctx, p, w); err == nil {
					return data, ct, stamp, nil
				}
			}
		}
	}
	if (art.Mode == "" || art.Mode == "auto") && len(keys) == 1 {
		if s.images != nil && !keys[0].IsPluginKey() {
			if titles, err := s.mirror.ArtSummary(ctx, keys[:1]); err == nil && len(titles) == 1 && titles[0].PosterPath != "" {
				title := titles[0]
				if data, ct, err := s.images.GetPoster(ctx, &title, title.PosterPath, w); err == nil {
					return data, ct, stamp, nil
				}
			}
		}
		if s.art != nil && s.pluginMemberPoster != nil && keys[0].IsPluginKey() {
			poster := s.pluginMemberPoster(ctx, keys[0])
			if data, ct, err := s.art.ReadMemberPoster(ctx, poster, w); err == nil {
				return data, ct, stamp, nil
			}
		}
	}
	if s.art == nil {
		return nil, "", time.Time{}, ErrNoArtwork
	}
	req := artwork.PosterRequest{Title: row.spec.Name, Mode: art.Mode, Accent: art.Accent, Width: w}
	if req.Mode == "tmdb" || req.Mode == "custom" {
		req.Mode = "auto"
	}
	// Members are read a chunk at a time until the poster has its six
	// posters and three backdrops, and no further than artworkMemberReads.
	var memberArt map[core.RatingKey]core.Title
	for i, k := range keys {
		if i == artworkMemberReads {
			break
		}
		if i%artworkMemberChunk == 0 {
			chunk := keys[i:min(i+artworkMemberChunk, len(keys))]
			catKeys, _ := splitPluginKeys(chunk)
			memberArt = map[core.RatingKey]core.Title{}
			if titles, err := s.mirror.ArtSummary(ctx, catKeys); err == nil {
				for _, t := range titles {
					memberArt[t.Key] = t
				}
			}
		}
		var poster, backdrop string
		if t, ok := memberArt[k]; ok {
			poster, backdrop = t.PosterPath, t.BackdropPath
		}
		if k.IsPluginKey() && !artwork.ValidPath(poster) && s.pluginMemberPoster != nil {
			poster = s.pluginMemberPoster(ctx, k)
		}
		if poster != "" && len(req.Posters) < 6 {
			req.Posters = append(req.Posters, poster)
		}
		if artwork.ValidPath(backdrop) && len(req.Backdrops) < 3 {
			req.Backdrops = append(req.Backdrops, backdrop)
		}
		if len(req.Posters) >= 6 && len(req.Backdrops) >= 3 {
			break
		}
	}
	req.Subtitle = subtitleFor(row.spec, len(keys))
	data, ct, err := s.art.Poster(ctx, req)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	return data, ct, stamp, nil
}

// artworkMemberChunk is how many members one artwork read looks up, and
// artworkMemberReads how many a generated poster looks through at most.
const (
	artworkMemberChunk = 24
	artworkMemberReads = 10 * artworkMemberChunk
)

// subtitleFor is the small caps line on a generated collection poster.
// It names the kind, never a count: the poster is shared by every viewer,
// and each sees a different number of titles after their own access and
// rating rules, so a baked-in count ("100 FILMS") disagreed with the count
// their app shows.
func subtitleFor(sp core.CollectionSpec, n int) string {
	switch sp.MediaType {
	case MediaMovie:
		if n == 1 {
			return "FILM"
		}
		return "FILMS"
	case MediaShow:
		return "SERIES"
	}
	return "COLLECTION"
}

// tmdbCollectionPoster finds the poster of the spec's TMDB collection.
func (s *Service) tmdbCollectionPoster(ctx context.Context, sp core.CollectionSpec) string {
	for _, src := range sp.Sources {
		if src.Kind != "tmdbCollection" || src.ID <= 0 {
			continue
		}
		if art, err := s.mirror.CollectionArt(ctx, src.ID); err == nil && art.PosterPath != "" {
			return art.PosterPath
		}
	}
	return ""
}

func autoNetworkPoster(spec core.CollectionSpec) bool {
	return strings.HasPrefix(spec.TemplateID, "network-") && (spec.Artwork.Mode == "" || spec.Artwork.Mode == "auto")
}

func (s *Service) networkPoster(ctx context.Context, name, logo, accent string, width int) ([]byte, string, error) {
	if s.art == nil {
		return nil, "", ErrNoArtwork
	}
	req := artwork.PosterRequest{Title: name, Mode: "auto", Accent: accent, Width: posterWidth(width)}
	if logo != "" {
		req.Posters = []string{logo}
	}
	return s.art.Poster(ctx, req)
}
