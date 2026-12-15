package collections

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const memberDDL = `
CREATE TABLE collections_plugin_members (
    spec_id BIGINT NOT NULL,
    pos BIGINT NOT NULL,
    shared INTEGER NOT NULL,
    plugin_id TEXT NOT NULL,
    kind_key TEXT NOT NULL,
    item_ref TEXT NOT NULL,
    token TEXT NOT NULL,
    PRIMARY KEY (spec_id, pos)
);
CREATE INDEX collections_plugin_members_scope ON collections_plugin_members(spec_id, plugin_id, kind_key, shared, token, item_ref);
`
	store.Register("collections", 24, memberDDL)
	store.Register("collections", 25, `CREATE INDEX collections_plugin_members_parts ON collections_plugin_members(spec_id,plugin_id,kind_key,token) WHERE shared=1 AND token<>item_ref;`)

	store.Register("collections", 26, `
ALTER TABLE collections_plugin_members ADD COLUMN part_pos BIGINT NOT NULL DEFAULT -1;
WITH numbered AS (
    SELECT spec_id,pos,ROW_NUMBER() OVER(PARTITION BY spec_id,plugin_id,kind_key ORDER BY pos)-1 AS ordinal
    FROM collections_plugin_members WHERE shared=1 AND token<>item_ref
)
UPDATE collections_plugin_members AS p SET part_pos=n.ordinal FROM numbered n WHERE p.spec_id=n.spec_id AND p.pos=n.pos;
CREATE INDEX collections_plugin_parts_page ON collections_plugin_members(spec_id,plugin_id,kind_key,part_pos,token) WHERE part_pos>=0;
`)
	store.Register("collections", 27, `
ALTER TABLE collections_plugin_members ADD COLUMN part_title TEXT NOT NULL DEFAULT '';
ALTER TABLE collections_plugin_members ADD COLUMN part_title_pos BIGINT NOT NULL DEFAULT -1;
UPDATE collections_plugin_members SET part_title_pos=part_pos WHERE part_pos>=0;
CREATE INDEX collections_plugin_parts_title_page ON collections_plugin_members(spec_id,plugin_id,kind_key,part_title_pos,token) WHERE part_title_pos>=0;
`)
}

// PluginItemIdentity records the durable plugin item identity persisted on
// collections_members alongside its current RatingKey(seq).
type PluginItemIdentity struct {
	PluginID  string
	KindKey   string
	ItemRef   core.ItemRef
	LibraryID core.LibraryID
	// A part has its own persistent rating key. Its parent ref is used for
	// policy and ancestry, never to substitute the parent for this member.
	Part      bool
	PartTitle string
	PartIndex int
}

type pluginCollectionIndexWriter interface {
	ReplaceCollectionPicksTx(context.Context, *sql.Tx, int64, []core.CollectionItemPick) error
}

// PluginCatalog supplies plugin-backed items to the collection engine for
// candidate gathering, hand-picked resolution, serving hydration, and search.
type PluginCatalog interface {
	// ResolveTokens maps durable ItemRef strings ("pk:<plugin>:<kind>:<id>")
	// or plugin RatingKey strings to their current live PluginKey(seq).
	ResolveTokens(ctx context.Context, tokens []string) (map[string]core.RatingKey, error)
	// Identities returns durable (plugin_id, kind_key, item_ref, library_id)
	// metadata for live plugin RatingKeys.
	Identities(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]PluginItemIdentity, error)
	// Titles projects live plugin RatingKeys into core.Titles.
	Titles(ctx context.Context, keys []core.RatingKey) ([]core.Title, error)
	// CandidateTitles returns projected browsable plugin items matching scopes
	// ("all", "plugin:<plugin_id>:<kind_key>", or "library:<id>").
	CandidateTitles(ctx context.Context, scopes []string) ([]core.Title, error)
	// SearchTitles searches active plugin libraries (all when mediaType == "",
	// or one "plugin:<plugin_id>:<kind_key>" kind).
	SearchTitles(ctx context.Context, query string, mediaType core.MediaType, limit int) ([]core.Title, error)
}

// WithPluginCatalog wires plugin item resolution, evaluation, and hydration.
func WithPluginCatalog(pc PluginCatalog) Option {
	return func(s *Service) { s.SetPluginCatalog(pc) }
}

// SetPluginCatalog installs or updates the PluginCatalog after construction.
func (s *Service) SetPluginCatalog(pc PluginCatalog) {
	s.depsMu.Lock()
	s.plugins = pc
	s.depsMu.Unlock()
}

func (s *Service) pluginCatalog() PluginCatalog {
	s.depsMu.RLock()
	defer s.depsMu.RUnlock()
	return s.plugins
}

func isPluginMediaType(raw string) bool {
	_, _, ok := core.ParsePluginMediaType(raw)
	return ok
}

func canonicalPluginMediaType(raw string) (string, bool) {
	pluginID, kindKey, ok := core.ParsePluginMediaType(raw)
	if !ok {
		return "", false
	}
	return string(core.PluginMediaType(pluginID, kindKey)), true
}

func isValidHandPickToken(raw string) bool {
	raw = strings.TrimSpace(raw)
	if rk, err := core.ParseRatingKey(raw); err == nil {
		return rk.Kind() == core.KindMovie || rk.Kind() == core.KindShow || rk.IsPluginItemKey()
	}
	if ref, err := core.ParseItemRef(raw); err == nil && ref.Valid() {
		return true
	}
	return false
}

func isPluginHandPickToken(raw string) bool {
	raw = strings.TrimSpace(raw)
	if rk, err := core.ParseRatingKey(raw); err == nil {
		return rk.IsPluginKey()
	}
	ref, err := core.ParseItemRef(raw)
	return err == nil && ref.Valid()
}

func hasPluginHandPick(sp core.CollectionSpec) bool {
	for _, src := range sp.Sources {
		if src.Kind != "titles" {
			continue
		}
		for _, k := range src.Keys {
			if isPluginHandPickToken(k) {
				return true
			}
		}
	}
	return false
}

func (s *Service) effectiveScopes(sp core.CollectionSpec) []string {
	if len(sp.ContentScope) > 0 {
		return sp.ContentScope
	}
	return scopeForType(sp.MediaType)
}

func (s *Service) specIncludesPluginContent(ctx context.Context, sp core.CollectionSpec) bool {
	if isPluginMediaType(sp.MediaType) {
		return true
	}
	var sections map[int]core.MediaType
	for _, scope := range s.effectiveScopes(sp) {
		if scope == "all" || isPluginMediaType(scope) {
			return true
		}
		if id, ok := core.ParseCollectionLibraryScope(scope); ok && s.librarySections != nil {
			if sections == nil {
				sections = s.librarySections(ctx)
			}
			if isPluginMediaType(string(sections[int(id)])) {
				return true
			}
		}
	}
	return false
}

func entryMatchesSpecType(sp core.CollectionSpec, e *entry, sections map[int]core.MediaType) bool {
	if e == nil {
		return false
	}
	if sp.WatchOrder {
		return e.key.Kind() == core.KindMovie || e.key.Kind() == core.KindEpisode
	}
	kind := e.effectiveKind()
	if sp.MediaType == MediaMovie || sp.MediaType == MediaShow || isPluginMediaType(sp.MediaType) {
		return core.MatchesCollectionContentKind(sp.MediaType, e.key, e.typ, kind)
	}
	// MediaMixed: match against ContentScope (defaulting to movie+show when omitted).
	scopes := sp.ContentScope
	if len(scopes) == 0 {
		return !e.key.IsPluginKey() && (e.typ == core.TypeMovie || e.typ == core.TypeShow)
	}
	for _, scope := range scopes {
		switch {
		case scope == "all":
			if e.key.IsPluginKey() {
				return kind != ""
			}
			return e.typ == core.TypeMovie || e.typ == core.TypeShow
		case core.MatchesCollectionContentKind(scope, e.key, e.typ, kind):
			return true
		default:
			if id, ok := core.ParseCollectionLibraryScope(scope); ok {
				if e.libraryID == id {
					return true
				}
				if sections != nil && sections[int(id)] != "" && sections[int(id)] == kind {
					return true
				}
			}
		}
	}
	return false
}

type storedMemberRow struct {
	specID  int64
	key     core.RatingKey
	shared  int
	itemRef string
}

func (s *Service) resolveStoredMemberRows(ctx context.Context, rows []storedMemberRow) ([]storedMemberRow, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	pc := s.pluginCatalog()
	if pc == nil {
		return rows, nil
	}
	var refs []string
	seenRef := make(map[string]bool)
	for _, r := range rows {
		if r.itemRef != "" && !seenRef[r.itemRef] {
			seenRef[r.itemRef] = true
			refs = append(refs, r.itemRef)
		}
	}
	if len(refs) == 0 {
		return rows, nil
	}
	resolved, err := pc.ResolveTokens(ctx, refs)
	if err != nil {
		return nil, err
	}
	type specKey struct {
		specID int64
		key    core.RatingKey
	}
	seenOut := make(map[specKey]bool, len(rows))
	out := make([]storedMemberRow, 0, len(rows))
	for _, r := range rows {
		if r.itemRef != "" {
			rk := resolved[r.itemRef]
			if rk == 0 {
				continue
			}
			r.key = rk
		}
		sk := specKey{specID: r.specID, key: r.key}
		if seenOut[sk] {
			continue
		}
		seenOut[sk] = true
		out = append(out, r)
	}
	return out, nil
}

// resolveMemberSet re-resolves cached plugin member ItemRefs against the live
// PluginCatalog so in-memory memberSets stay accurate when plugin items are
// re-indexed onto new seq numbers or deleted without rebuilding the collection.
func (s *Service) resolveMemberSet(ctx context.Context, ms *memberSet) (*memberSet, error) {
	if ms == nil || len(ms.itemRefs) == 0 {
		return ms, nil
	}
	pc := s.pluginCatalog()
	if pc == nil {
		return ms, nil
	}
	var refs []string
	seenRef := make(map[string]bool)
	for _, ref := range ms.itemRefs {
		if ref != "" && !seenRef[ref] {
			seenRef[ref] = true
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return ms, nil
	}
	resolved, err := pc.ResolveTokens(ctx, refs)
	if err != nil {
		return nil, err
	}
	changed := false
	for i, k := range ms.keys {
		if i < len(ms.itemRefs) && ms.itemRefs[i] != "" {
			if resolved[ms.itemRefs[i]] != k {
				changed = true
				break
			}
		}
	}
	if !changed {
		return ms, nil
	}
	newKeys := make([]core.RatingKey, 0, len(ms.keys))
	newRefs := make([]string, 0, len(ms.keys))
	var newUnshared map[core.RatingKey]bool
	seenKey := make(map[core.RatingKey]bool, len(ms.keys))
	for i, k := range ms.keys {
		var ref string
		if i < len(ms.itemRefs) {
			ref = ms.itemRefs[i]
		}
		wasUnshared := ms.unshared[k]
		if ref != "" {
			rk := resolved[ref]
			if rk == 0 {
				continue
			}
			k = rk
		}
		if seenKey[k] {
			continue
		}
		seenKey[k] = true
		newKeys = append(newKeys, k)
		newRefs = append(newRefs, ref)
		if wasUnshared {
			if newUnshared == nil {
				newUnshared = make(map[core.RatingKey]bool)
			}
			newUnshared[k] = true
		}
	}
	return &memberSet{
		keys:      newKeys,
		itemRefs:  newRefs,
		personal:  ms.personal,
		personalX: ms.personalX,
		unshared:  newUnshared,
		spec:      ms.spec,
		builtAt:   ms.builtAt,
		changedAt: ms.changedAt,
		hash:      ms.hash,
		loadedAt:  ms.loadedAt,
	}, nil
}

func splitPluginKeys(keys []core.RatingKey) (catalogKeys, pluginKeys []core.RatingKey) {
	for _, k := range keys {
		if k.IsPluginKey() {
			pluginKeys = append(pluginKeys, k)
		} else {
			catalogKeys = append(catalogKeys, k)
		}
	}
	return catalogKeys, pluginKeys
}

func mergeTitlesInOrder(keys []core.RatingKey, groups ...[]core.Title) []core.Title {
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	if total == 0 {
		return []core.Title{}
	}
	byKey := make(map[core.RatingKey]core.Title, total)
	for _, g := range groups {
		for _, t := range g {
			byKey[t.Key] = t
		}
	}
	out := make([]core.Title, 0, len(keys))
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, k := range keys {
		if seen[k] {
			continue
		}
		if t, ok := byKey[k]; ok {
			seen[k] = true
			out = append(out, t)
		}
	}
	return out
}

func (s *Service) memberTitles(ctx context.Context, keys []core.RatingKey, includeFuture bool) ([]core.Title, error) {
	if len(keys) == 0 {
		return []core.Title{}, nil
	}
	catKeys, plugKeys := splitPluginKeys(keys)
	load := s.mirror.Titles
	if includeFuture {
		load = s.mirror.TitlesIncludingFuture
	}
	if len(plugKeys) == 0 {
		return load(ctx, keys)
	}
	var catTitles []core.Title
	if len(catKeys) > 0 {
		var err error
		catTitles, err = load(ctx, catKeys)
		if err != nil {
			return nil, err
		}
	}
	var plugTitles []core.Title
	if pc := s.pluginCatalog(); pc != nil {
		var err error
		plugTitles, err = pc.Titles(ctx, plugKeys)
		if err != nil {
			return nil, err
		}
	}
	return mergeTitlesInOrder(keys, catTitles, plugTitles), nil
}

func (s *Service) serveMemberTitles(ctx context.Context, keys []core.RatingKey, includeFuture bool) ([]core.Title, error) {
	if len(keys) == 0 {
		return []core.Title{}, nil
	}
	catKeys, plugKeys := splitPluginKeys(keys)
	if len(plugKeys) == 0 {
		return s.mirror.ServeTitles(ctx, keys, includeFuture)
	}
	var catTitles []core.Title
	if len(catKeys) > 0 {
		var err error
		catTitles, err = s.mirror.ServeTitles(ctx, catKeys, includeFuture)
		if err != nil {
			return nil, err
		}
	}
	var plugTitles []core.Title
	if pc := s.pluginCatalog(); pc != nil {
		var err error
		plugTitles, err = pc.Titles(ctx, plugKeys)
		if err != nil {
			return nil, err
		}
	}
	return mergeTitlesInOrder(keys, catTitles, plugTitles), nil
}

func (s *Service) snapshotMemberTitles(ctx context.Context, keys []core.RatingKey, includeFuture bool) ([]core.Title, error) {
	if len(keys) == 0 {
		return []core.Title{}, nil
	}
	catKeys, plugKeys := splitPluginKeys(keys)
	load := loadTitles
	if includeFuture {
		load = loadCollectionTitles
	}
	if len(plugKeys) == 0 {
		return load(ctx, s.db, keys)
	}
	var catTitles []core.Title
	if len(catKeys) > 0 {
		var err error
		catTitles, err = load(ctx, s.db, catKeys)
		if err != nil {
			return nil, err
		}
	}
	var plugTitles []core.Title
	if pc := s.pluginCatalog(); pc != nil {
		var err error
		plugTitles, err = pc.Titles(ctx, plugKeys)
		if err != nil {
			return nil, err
		}
	}
	return mergeTitlesInOrder(keys, catTitles, plugTitles), nil
}

func (s *Service) artSummaryTitles(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	catKeys, plugKeys := splitPluginKeys(keys)
	if len(plugKeys) == 0 {
		return s.mirror.ArtSummary(ctx, keys)
	}
	var catTitles []core.Title
	if len(catKeys) > 0 {
		catTitles, _ = s.mirror.ArtSummary(ctx, catKeys)
	}
	var plugTitles []core.Title
	if pc := s.pluginCatalog(); pc != nil {
		plugTitles, _ = pc.Titles(ctx, plugKeys)
	}
	return mergeTitlesInOrder(keys, catTitles, plugTitles), nil
}

func (s *Service) validMemberKeys(ctx context.Context, keys []core.RatingKey, includeFuture bool) ([]core.RatingKey, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	catKeys, plugKeys := splitPluginKeys(keys)
	if len(plugKeys) == 0 {
		return s.mirror.ValidKeys(ctx, keys, includeFuture)
	}
	validSet := make(map[core.RatingKey]bool, len(keys))
	if len(catKeys) > 0 {
		validCat, err := s.mirror.ValidKeys(ctx, catKeys, includeFuture)
		if err != nil {
			return nil, err
		}
		for _, k := range validCat {
			validSet[k] = true
		}
	}
	if pc := s.pluginCatalog(); pc != nil {
		ids, err := pc.Identities(ctx, plugKeys)
		if err != nil {
			return nil, err
		}
		for k, id := range ids {
			if id.ItemRef != "" {
				validSet[k] = true
			}
		}
	} else {
		for _, k := range plugKeys {
			validSet[k] = true
		}
	}
	out := make([]core.RatingKey, 0, len(validSet))
	seen := make(map[core.RatingKey]bool, len(validSet))
	for _, k := range keys {
		if validSet[k] && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out, nil
}

func (s *Service) sectionKeysFor(ctx context.Context, keys []core.RatingKey, typ core.MediaType) []core.RatingKey {
	if typ == "" {
		return keys
	}
	if canonical, ok := canonicalPluginMediaType(string(typ)); ok {
		var plugKeys []core.RatingKey
		for _, k := range keys {
			if k.IsPluginKey() {
				plugKeys = append(plugKeys, k)
			}
		}
		if len(plugKeys) == 0 {
			return nil
		}
		pc := s.pluginCatalog()
		if pc == nil {
			return plugKeys
		}
		ids, err := pc.Identities(ctx, plugKeys)
		if err != nil {
			return nil
		}
		out := make([]core.RatingKey, 0, len(plugKeys))
		for _, k := range keys {
			if id, ok := ids[k]; ok && string(core.PluginMediaType(id.PluginID, id.KindKey)) == canonical {
				out = append(out, k)
			}
		}
		return out
	}
	return sectionKeys(keys, typ)
}

func mergeSearchResults(primary, secondary []core.Title, limit int) []core.Title {
	if len(secondary) == 0 {
		if len(primary) > limit {
			return primary[:limit]
		}
		return primary
	}
	if len(primary) == 0 {
		if len(secondary) > limit {
			return secondary[:limit]
		}
		return secondary
	}
	// Reserve room for matching plugin items when TMDB returns a full page so
	// mixed-scope hand-pick searches surface both movies/shows and plugin items.
	plugQuota := min(len(secondary), max(4, limit/3))
	catQuota := limit - plugQuota
	out := make([]core.Title, 0, limit)
	seen := make(map[core.RatingKey]bool, limit)
	for _, t := range primary {
		if len(out) >= catQuota {
			break
		}
		if !seen[t.Key] {
			seen[t.Key] = true
			out = append(out, t)
		}
	}
	for _, t := range secondary {
		if len(out) >= limit {
			break
		}
		if !seen[t.Key] {
			seen[t.Key] = true
			out = append(out, t)
		}
	}
	for _, t := range primary {
		if len(out) >= limit {
			break
		}
		if !seen[t.Key] {
			seen[t.Key] = true
			out = append(out, t)
		}
	}
	return out
}

func specHasNonCatalogScopes(sp core.CollectionSpec) bool {
	if isPluginMediaType(sp.MediaType) {
		return true
	}
	return slices.ContainsFunc(sp.ContentScope, func(scope string) bool {
		return scope == "all" || isPluginMediaType(scope)
	})
}

// sectionCollectionKey uses the lowest assigned library ID for a kind when
// multiple libraries expose it. That assignment is persisted with the library.
func (s *Service) sectionCollectionKey(ctx context.Context, key core.RatingKey, kind core.MediaType) core.RatingKey {
	if !isPluginMediaType(string(kind)) || s.librarySections == nil {
		return core.SectionCollectionKey(key, kind)
	}
	var id core.LibraryID
	for candidate, media := range s.librarySections(ctx) {
		if media == kind && candidate > 0 && (id == 0 || core.LibraryID(candidate) < id) {
			id = core.LibraryID(candidate)
		}
	}
	return core.PluginSectionCollectionKey(key, id)
}

func (s *Service) collectionSection(ctx context.Context, key core.RatingKey) (core.RatingKey, core.MediaType) {
	base, id, plugin := key.PluginCollectionSection()
	if legacyBase, slot, legacy := key.LegacyPluginCollectionSection(); legacy {
		return legacyBase, s.resolveLegacyPluginSection(ctx, slot)
	}
	if !plugin {
		return key.CollectionSection()
	}
	if s.librarySections != nil {
		if kind := s.librarySections(ctx)[int(id)]; isPluginMediaType(string(kind)) {
			return base, kind
		}
	}
	// A removed library never widens an old section key to a full collection.
	return base, "unavailable"
}

// Prior keys identify a kind by a hash slot. Pin the mapping the first time a
// unique installed kind claims the slot, so later installs cannot change it.
func (s *Service) resolveLegacyPluginSection(ctx context.Context, slot int64) core.MediaType {
	const unavailable core.MediaType = "unavailable"
	if s.librarySections == nil {
		return unavailable
	}
	active := s.librarySections(ctx)
	history := active
	if source, ok := s.pluginCatalog().(interface {
		LegacyKindSections(context.Context) (map[int]core.MediaType, error)
	}); ok {
		all, err := source.LegacyKindSections(ctx)
		if err != nil {
			return unavailable
		}
		if all != nil {
			history = all
		}
	}
	// Old registration order was process-local. Any collision that could
	// have reached this slot makes the identity ambiguous, even after the
	// former owner has been withdrawn. Never trust the old replay table.
	starts := make(map[int64][]core.MediaType)
	seen := make(map[core.MediaType]bool)
	for _, kind := range history {
		if !isPluginMediaType(string(kind)) || seen[kind] {
			continue
		}
		seen[kind] = true
		start := core.LegacyPluginSectionSlot(kind)
		starts[start] = append(starts[start], kind)
	}
	if len(starts[slot]) != 1 {
		return unavailable
	}
	prior := 0
	for distance := 1; distance < len(seen); distance++ {
		start := (slot - int64(distance) + core.LegacyPluginSectionSlots) % core.LegacyPluginSectionSlots
		prior += len(starts[start])
		if prior > distance {
			return unavailable
		}
	}
	kind := starts[slot][0]
	for id, current := range active {
		if history[id] == kind && current == kind {
			return kind
		}
	}
	return unavailable
}
