package collections

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

const etherRowPrefix = "ether-row:"
const etherRowIDBase = 1_000_000

// EtherRowSource is the collection source ID for an Ether row generator.
func EtherRowSource(kind string) string { return etherRowPrefix + kind }

func etherSource(sp core.CollectionSpec) (core.CollectionSource, bool) {
	if len(sp.Sources) == 1 && strings.HasPrefix(sp.Sources[0].Kind, etherRowPrefix) {
		return sp.Sources[0], true
	}
	return core.CollectionSource{}, false
}

type etherRowKind struct {
	info core.RowSourceInfo
	load func(context.Context, *core.User, core.RowSource, string, core.CollectionSpec) ([][]core.Title, error)
}

func (k etherRowKind) ID() string { return EtherRowSource(k.info.Kind) }

func (k etherRowKind) Describe() KindDescribe {
	desc := KindDescribe{
		Label: extend.Text{Source: k.info.Title},
		Hint:  extend.Text{Source: k.info.Description}, Editor: "etherRow", Order: 90, Defaults: "{}",
	}
	for _, p := range k.info.Params {
		kind := p.Type
		switch kind {
		case core.ParamChoice:
			kind = "select"
		case core.ParamCount:
			kind = "number"
		}
		f := extend.ParamField{Name: p.Key, Kind: kind, Label: extend.Text{Source: p.Label}, Required: p.Required, Placeholder: p.Default}
		for _, c := range p.Choices {
			f.Options = append(f.Options, extend.ParamOption{Value: c.Value, Label: extend.Text{Source: c.Label}})
		}
		desc.Params = append(desc.Params, f)
	}
	return desc
}

func (k etherRowKind) Validate(ve *ValidationError, path string, src core.CollectionSource) {
	if err := k.info.ValidateParams(src.Params); err != nil {
		ve.add(path, err.Error())
	}
}

// Ether rows are gathered with a viewer, on the dynamic serving path.
func (k etherRowKind) Gather(g *Gather) {
	g.Fail(errors.New("Ether rows are filled for each viewer"))
}

func (s *Service) RegisterEtherRow(info core.RowSourceInfo, load func(context.Context, *core.User, core.RowSource, string, core.CollectionSpec) ([][]core.Title, error)) error {
	if _, exists := s.kindRegistry().Lookup(EtherRowSource(info.Kind)); exists {
		return nil
	}
	return s.RegisterSourceKind(etherRowKind{info: info, load: load})
}

func etherRowStableID(id string) int64 {
	hash := sha256.Sum256([]byte(id))
	return int64(binary.BigEndian.Uint64(hash[:8])&((1<<48)-1)) + etherRowIDBase
}

func repairPluginShelfScope(sp *core.CollectionSpec, src core.CollectionSource) {
	saved, ok := etherSource(*sp)
	if ok && saved.Kind == src.Kind && saved.List == src.List && sp.MediaType == MediaMixed &&
		(len(sp.ContentScope) == 0 || slices.Equal(sp.ContentScope, []string{MediaMovie, MediaShow})) {
		sp.ContentScope = []string{"all"}
	}
}

type etherRowSnapshotKey struct{}

type etherRowSaved struct {
	slug, template string
}

// WithEtherRowSnapshot reads every saved built-in row and its template in one
// query, for a batch of EnsureEtherRow calls (start-up registers every row
// source): a row whose template is unchanged then costs nothing. Rows the
// batch ensures are written as before. On error ctx is returned unchanged.
func (s *Service) WithEtherRowSnapshot(ctx context.Context) context.Context {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id,s.slug,COALESCE(m.v,'') FROM collections_specs s LEFT JOIN collections_meta m ON m.k='default:'||s.slug WHERE s.builtin=1`)
	if err != nil {
		return ctx
	}
	defer rows.Close()
	saved := map[int64]etherRowSaved{}
	for rows.Next() {
		var id int64
		var row etherRowSaved
		if err := rows.Scan(&id, &row.slug, &row.template); err != nil {
			return ctx
		}
		saved[id] = row
	}
	if rows.Err() != nil {
		return ctx
	}
	return context.WithValue(ctx, etherRowSnapshotKey{}, saved)
}

// EnsureEtherRow saves the original template alongside the editable record.
// Both inserts are idempotent across restarts and safe to retry after a
// page save fails. IDs are disjoint from ordinary and shipped collections.
func (s *Service) EnsureEtherRow(ctx context.Context, id, title string, src core.CollectionSource, description, previousID string) error {
	pluginShelf := src.Kind == EtherRowSource("shelf") && src.List != ""
	var scope []string
	if pluginShelf {
		title, description = pluginShelfCopy(title, description, src)
		scope = []string{"all"}
	}
	sp := core.CollectionSpec{Name: title, Description: description, MediaType: MediaMixed, ContentScope: scope, Sources: []core.CollectionSource{src}, Sort: "source", Refresh: RefreshLive}
	Normalize(&sp)
	raw, err := specJSON(sp)
	if err != nil {
		return err
	}
	key := etherRowStableID(id)
	if saved, ok := ctx.Value(etherRowSnapshotKey{}).(map[int64]etherRowSaved); ok {
		// The batch read every built-in row once. A row already saved under
		// this ID with this template has nothing to change.
		if row, found := saved[key]; found && row.slug == id && row.template == raw {
			return nil
		}
	} else {
		// A standalone call has no snapshot of the built-in rows.
		var savedSlug, savedDefault string
		err = s.db.QueryRowContext(ctx, `SELECT s.slug,COALESCE(m.v,'')
FROM collections_specs s LEFT JOIN collections_meta m ON m.k=?
WHERE s.id=?`, "default:"+id, key).Scan(&savedSlug, &savedDefault)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && savedSlug == id && savedDefault == raw {
			return nil
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now().Unix()
	// A legacy shelf key could be shared by different plugins. Start each
	// scoped shelf with the old rules, then let owners edit them independently.
	current := sp
	if previousID != "" {
		var oldRaw, oldDefault string
		err := tx.QueryRowContext(ctx, `SELECT s.spec_json,COALESCE(m.v,'')
FROM collections_specs s LEFT JOIN collections_meta m ON m.k=?
WHERE s.slug=? AND s.builtin=1`, "default:"+previousID, previousID).Scan(&oldRaw, &oldDefault)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if err := json.Unmarshal([]byte(oldRaw), &current); err != nil {
				return err
			}
			var previous core.CollectionSpec
			if oldDefault != "" {
				if err := json.Unmarshal([]byte(oldDefault), &previous); err != nil {
					return err
				}
			}
			if previous.Name == "" || current.Name == previous.Name {
				current.Name = title
			}
			current.Sources = []core.CollectionSource{src}
			if current.Description == "" {
				current.Description = description
			}
		}
	}
	if pluginShelf {
		repairPluginShelfScope(&current, src)
	}
	currentRaw, err := specJSON(current)
	if err != nil {
		return err
	}
	args := append([]any{key, id, now, now}, specDocumentArgs(currentRaw)...)
	if _, err := tx.ExecContext(ctx, `INSERT INTO collections_specs(id,slug,builtin,created_at,updated_at,spec_json,browse_group,browse_rank,browse_type,browse_mode,card_name_folded)
		VALUES(?,?,1,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, args...); err != nil {
		return err
	}
	var slug, savedRaw string
	if err := tx.QueryRowContext(ctx, `SELECT slug,spec_json FROM collections_specs WHERE id=?`, key).Scan(&slug, &savedRaw); err != nil {
		return err
	}
	if slug != id {
		return fmt.Errorf("Ether row collection ID collision: %s and %s", id, slug)
	}
	var oldDefault string
	err = tx.QueryRowContext(ctx, `SELECT v FROM collections_meta WHERE k=?`, "default:"+id).Scan(&oldDefault)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if oldDefault == raw {
		return tx.Commit()
	}
	if oldDefault != "" || pluginShelf {
		var saved, previous core.CollectionSpec
		if err := json.Unmarshal([]byte(savedRaw), &saved); err != nil {
			return err
		}
		if oldDefault != "" {
			if err := json.Unmarshal([]byte(oldDefault), &previous); err != nil {
				return err
			}
			if saved.Name == previous.Name {
				saved.Name = title
			}
			if saved.Description == previous.Description {
				saved.Description = description
			}
		}
		if pluginShelf {
			// Startup ensures each declared shelf by ID. Repair its legacy
			// scope in the same transaction as the new reset template.
			repairPluginShelfScope(&saved, src)
		}
		nextRaw, err := specJSON(saved)
		if err != nil {
			return err
		}
		if nextRaw != savedRaw {
			res, err := tx.ExecContext(ctx, `UPDATE collections_specs SET spec_json=?,card_name_folded=? WHERE id=? AND spec_json=?`, nextRaw, foldedCardName(nextRaw), key, savedRaw)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n != 1 {
				return fmt.Errorf("Ether row collection %s changed during refresh", id)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO collections_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, "default:"+id, raw); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.forgetRowMemo(ctx)
	return nil
}

// ResetEtherRow restores the built-in's original options and collection rules.
func (s *Service) ResetEtherRow(ctx context.Context, id string) (*core.CollectionSpec, error) {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, err
	}
	var raw string
	err = s.db.QueryRowContext(ctx, `SELECT v FROM collections_meta WHERE k=?`, "default:"+row.publicID()).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || !row.builtin {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var sp core.CollectionSpec
	if err := json.Unmarshal([]byte(raw), &sp); err != nil {
		return nil, err
	}
	if src, dynamic := etherSource(sp); dynamic {
		if k, ok := s.kindRegistry().Lookup(src.Kind); ok {
			if kind, ok := k.(etherRowKind); ok {
				sp.Sources[0].Params = kind.info.WithRequiredParamDefaults(src.Params)
			}
		}
	}
	return s.UpdateSpec(ctx, row.publicID(), sp)
}

// EtherRowSpec shares the existing request-memoized collection descriptors.
func (s *Service) EtherRowSpec(ctx context.Context, id string) *core.CollectionSpec {
	rows, _ := s.etherRowSpecs(ctx)
	return rows[id]
}

// EtherRowRevision invalidates new visits when saved built-in row settings
// change, including two edits within the same timestamp tick.
func (s *Service) EtherRowRevision(ctx context.Context) (string, error) {
	specs, err := s.etherRowSpecs(ctx)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	for _, id := range slices.Sorted(maps.Keys(specs)) {
		if err := enc.Encode(specs[id]); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func (s *Service) etherRowSpecs(ctx context.Context) (map[string]*core.CollectionSpec, error) {
	return reqmemo.Do(ctx, fmt.Sprintf("ether-row-specs:%p", s), func() (map[string]*core.CollectionSpec, error) {
		rows, err := s.readSpecRows(ctx, " WHERE id>=? AND builtin=1", etherRowIDBase)
		out := map[string]*core.CollectionSpec{}
		for _, row := range rows {
			if row.builtin && strings.HasPrefix(row.slug, "ether-row-") {
				out[row.slug] = &row.spec
			}
		}
		return out, err
	})
}

// resolveEtherRowRuleNames stores the names needed for local matching at
// save or explicit rebuild time. Serving can evaluate the saved rules offline.
func (s *Service) resolveEtherRowRuleNames(ctx context.Context, sp *core.CollectionSpec) bool {
	changed := false
	for _, group := range []*[]core.CollectionRule{&sp.Rules, &sp.Exclude} {
		rules := slices.Clone(*group)
		for i := range rules {
			var kind string
			switch rules[i].Field {
			case "keyword":
				kind = "keyword"
			case "studio":
				kind = "company"
			case "network":
				kind = "network"
			default:
				continue
			}
			r, err := compileRule(rules[i])
			if err != nil {
				continue // Older saved rules may no longer validate.
			}
			resolved := false
			for j, rf := range r.refs {
				if rf.ID <= 0 || rf.Name != "" {
					continue
				}
				got, err := s.names.resolve(ctx, kind, rf, "")
				if err == nil && got.Name != "" {
					r.refs[j] = got
					resolved = true
				}
			}
			if resolved {
				var value any = r.refs
				if len(r.refs) == 1 {
					value = r.refs[0]
				}
				rules[i].Value, _ = json.Marshal(value)
				changed = true
			}
		}
		*group = rules
	}
	return changed
}

// FilterEtherRow applies the collection's rules to one already eligible row.
// It reads only these candidates, preserving episodes, source metadata and
// source order. Each generated shelf is filtered and limited independently.
func (s *Service) FilterEtherRow(ctx context.Context, sp core.CollectionSpec, viewer *core.User, now time.Time, titles []core.Title) ([]core.Title, error) {
	seen := make(map[core.RatingKey]bool, len(titles))
	unique := make([]core.Title, 0, len(titles))
	for _, title := range titles {
		if !seen[title.Key] {
			seen[title.Key] = true
			unique = append(unique, title)
		}
	}
	titles = unique
	if removed := excludedKeySet(sp.ExcludeKeys); len(removed) > 0 {
		titles = slices.DeleteFunc(titles, func(t core.Title) bool { return removed[t.Key] })
	}
	if sp.HasUnrestrictedRowContent() && len(sp.Rules)+len(sp.Exclude) == 0 && sp.Sort == "source" && sp.Limit == 0 &&
		sp.Rotate == nil {
		return titles, nil
	}
	rules, err := compileRules(sp.Rules)
	if err != nil {
		return nil, err
	}
	excludes, err := compileRules(sp.Exclude)
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = s.now()
	}
	ec := &evalCtx{now: now, status: map[core.RatingKey]core.WatchStatus{}, providers: map[*rule]map[core.RatingKey]bool{}}
	all := append(slices.Clone(rules), excludes...)
	if st := s.stateDep(); st != nil && viewer != nil && slices.ContainsFunc(all, (*rule).personal) {
		keys := make([]core.RatingKey, len(titles))
		for i, t := range titles {
			keys[i] = t.Key
		}
		states, err := st.GetMany(ctx, viewer.ID, keys)
		if err != nil {
			return nil, err
		}
		if states != nil {
			ec.status = states
		}
	}
	in := newInterner()
	cands := make([]*cand, 0, len(titles))
	// Rules read the catalogue's facts for its own titles (credits,
	// keywords, studios), which a row's source titles may not carry.
	var catKeys []core.RatingKey
	for _, t := range titles {
		if !t.Key.IsPluginKey() && (t.Key.Kind() == core.KindMovie || t.Key.Kind() == core.KindShow) {
			catKeys = append(catKeys, t.Key)
		}
	}
	catalogued := map[core.RatingKey]*entry{}
	if s.mirror != nil && len(rules)+len(excludes) > 0 && len(catKeys) > 0 {
		items, err := s.namedCatalogue(ctx, catKeys, now, true)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			e := entryFromTitle(item.title, in, now)
			e.detail = e.detail || item.detailed
			catalogued[e.key] = e
		}
	}
	scopes := sp.ContentScope
	if len(scopes) == 0 && !sp.HasUnrestrictedRowContent() {
		scopes = []string{sp.MediaType}
	}
	var sourcePlugin string
	if src, ok := etherSource(sp); ok && (slices.Contains(scopes, MediaMovie) || slices.Contains(scopes, MediaShow)) {
		sourcePlugin, _ = etherRowPlugin(src)
	}
	var libraries []string
	for _, scope := range scopes {
		if _, ok := core.ParseCollectionLibraryScope(scope); ok {
			libraries = append(libraries, scope)
		}
	}
	var members map[core.RatingKey]bool
	if len(libraries) > 0 {
		keys := make([]core.RatingKey, len(titles))
		for i, t := range titles {
			keys[i] = t.Key
		}
		members, err = s.scopedMembers(ctx, core.CollectionSpec{ContentScope: libraries}, keys)
		if err != nil {
			return nil, err
		}
	}
	presentedMovies := core.CollectionRowPresentedMovies(ctx)
	for i, t := range titles {
		entry := entryFromTitle(t, in, now)
		if e := catalogued[t.Key]; e != nil {
			entry = e
		}
		typ := t.Type
		if typ == core.TypeSeason || typ == core.TypeEpisode {
			typ = core.TypeShow
		}
		if !sp.HasUnrestrictedRowContent() && !members[t.Key] {
			kind := entry.effectiveKind()
			// Movie and show scopes still admit items from this row's own plugin.
			plugin, _, _ := core.ParsePluginMediaType(string(kind))
			ownPluginItem := sourcePlugin != "" && t.Key.IsPluginKey() && plugin == sourcePlugin
			if !ownPluginItem && !slices.ContainsFunc(scopes, func(scope string) bool {
				return (scope == MediaMovie && presentedMovies[t.Key]) ||
					core.MatchesCollectionContentKind(scope, t.Key, typ, kind)
			}) {
				continue
			}
		}
		cands = append(cands, &cand{e: entry, order: i})
	}
	air := map[string]map[core.RatingKey]int64{}
	loadDates := func(field string) (map[core.RatingKey]int64, error) {
		if dates, ok := air[field]; ok {
			return dates, nil
		}
		keys := make([]core.RatingKey, 0, len(cands))
		for _, c := range cands {
			if c.e.typ == core.TypeShow {
				keys = append(keys, c.e.key)
			}
		}
		dates, err := catalog.NewMirror(s.db, nil).ShowAirDates(ctx, keys, now, field == "latestSeasonPremiere")
		air[field] = dates
		return dates, err
	}
	var searchKeys []core.RatingKey
	for index, r := range all {
		switch {
		case r.class == classTitleText:
			if ec.titleMatches == nil {
				ec.titleMatches = map[string]map[core.RatingKey]bool{}
				searchKeys = make([]core.RatingKey, 0, len(cands))
				for _, c := range cands {
					searchKeys = append(searchKeys, c.e.key)
				}
			}
			if _, loaded := ec.titleMatches[r.text]; !loaded {
				matches, err := catalog.NewMirror(s.db, nil).MatchTitleSearchKeys(ctx, r.text, searchKeys)
				if err != nil {
					return nil, err
				}
				ec.titleMatches[r.text] = matches
			}
		case r.field == "watchProvider":
			set, complete := s.publishedProviderSet(ctx, sp, index, r, index < len(rules), rules)
			if !complete {
				return nil, errIncompleteBuild
			}
			ec.providers[r] = set
		case r.airDateRule():
			dates, err := loadDates(r.field)
			if err != nil {
				return nil, err
			}
			if ec.airMatches == nil {
				ec.airMatches = map[*rule]map[core.RatingKey]bool{}
			}
			matches := map[core.RatingKey]bool{}
			q := r.airDateQuery(now)
			for key, date := range dates {
				if q.MatchTimestamp(date) {
					matches[key] = true
				}
			}
			ec.airMatches[r] = matches
		}
	}
	kept := slices.DeleteFunc(cands, func(c *cand) bool {
		return !matchesRules(c, rules, sp.Match, ec) || slices.ContainsFunc(excludes, func(r *rule) bool { return r.match(c.e, ec) })
	})
	if sp.Sort == "latestEpisode" || sp.Sort == "latestSeasonPremiere" {
		dates, err := loadDates(sp.Sort)
		if err != nil {
			return nil, err
		}
		for _, c := range kept {
			c.airDate = dates[c.e.key]
		}
	}
	sortCands(kept, sp.Sort, sp.SortDesc, randomSeed(sp.ID, sp, now))
	keys := make([]core.RatingKey, len(kept))
	byKey := make(map[core.RatingKey]core.Title, len(kept))
	for i, c := range kept {
		keys[i] = c.e.key
		byKey[c.e.key] = titles[c.order]
	}
	if sp.Sort == "personal" && viewer != nil {
		keys = s.personalOrder(ctx, 0, sp.ID, viewer, keys, false)
	}
	if sp.Limit > 0 && len(keys) > sp.Limit {
		keys = keys[:sp.Limit]
	}
	if sp.Rotate != nil && sp.Rotate.Size > 0 {
		keys = rotate(keys, sp.Rotate.Size, sp.Rotate.Every, sp.ID, now)
	}
	out := make([]core.Title, 0, len(keys))
	for _, key := range keys {
		out = append(out, byKey[key])
	}
	return out, nil
}

type etherRowServingKey struct{}

func (s *Service) etherRowTitles(ctx context.Context, sp core.CollectionSpec, viewer *core.User) ([]core.Title, error) {
	if ctx.Value(etherRowServingKey{}) != nil {
		return nil, nil
	}
	ctx = context.WithValue(ctx, etherRowServingKey{}, true)
	src, _ := etherSource(sp)
	kind, ok := s.kindRegistry().Lookup(src.Kind)
	if !ok {
		return nil, core.ErrNotFound
	}
	row, ok := kind.(etherRowKind)
	if !ok {
		return nil, core.ErrNotFound
	}
	rows, err := row.load(ctx, viewer, core.RowSource{Kind: row.info.Kind, Params: row.info.WithRequiredParamDefaults(src.Params)}, src.List, sp)
	if err != nil {
		return nil, err
	}
	var out []core.Title
	seen := map[core.RatingKey]bool{}
	for _, titles := range rows {
		for _, title := range titles {
			if !seen[title.Key] {
				seen[title.Key] = true
				out = append(out, title)
			}
		}
	}
	return out, nil
}
