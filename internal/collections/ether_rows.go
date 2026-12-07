package collections

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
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
	load func(context.Context, *core.User, core.RowSource, string) ([][]core.Title, error)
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

func (s *Service) RegisterEtherRow(info core.RowSourceInfo, load func(context.Context, *core.User, core.RowSource, string) ([][]core.Title, error)) error {
	if _, exists := s.kindRegistry().Lookup(EtherRowSource(info.Kind)); exists {
		return nil
	}
	return s.RegisterSourceKind(etherRowKind{info: info, load: load})
}

// EnsureEtherRow saves the original template alongside the editable record.
// Both inserts are idempotent across restarts and safe to retry after a
// page save fails. IDs are disjoint from ordinary and shipped collections.
func (s *Service) EnsureEtherRow(ctx context.Context, id, title string, src core.CollectionSource, description, previousID string) error {
	if src.Kind == EtherRowSource("shelf") && src.List != "" {
		title, description = pluginShelfCopy(title, description, src)
	}
	sp := core.CollectionSpec{Name: title, Description: description, MediaType: MediaMixed, Sources: []core.CollectionSource{src}, Sort: "source", Refresh: RefreshLive}
	Normalize(&sp)
	raw, err := specJSON(sp)
	if err != nil {
		return err
	}
	hash := sha256.Sum256([]byte(id))
	key := int64(binary.BigEndian.Uint64(hash[:8])&((1<<48)-1)) + etherRowIDBase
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
	currentRaw, err := specJSON(current)
	if err != nil {
		return err
	}
	args := append([]any{key, id, now, now}, specDocumentArgs(currentRaw)...)
	if _, err := tx.ExecContext(ctx, `INSERT INTO collections_specs(id,slug,builtin,created_at,updated_at,spec_json,browse_group,browse_rank,browse_type,browse_mode)
		VALUES(?,?,1,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, args...); err != nil {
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
	if oldDefault != "" {
		var saved, previous core.CollectionSpec
		if err := json.Unmarshal([]byte(savedRaw), &saved); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(oldDefault), &previous); err != nil {
			return err
		}
		if saved.Name == previous.Name {
			saved.Name = title
		}
		if saved.Description == previous.Description {
			saved.Description = description
		}
		nextRaw, err := specJSON(saved)
		if err != nil {
			return err
		}
		if nextRaw != savedRaw {
			res, err := tx.ExecContext(ctx, `UPDATE collections_specs SET spec_json=? WHERE id=? AND spec_json=?`, nextRaw, key, savedRaw)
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
	return s.UpdateSpec(ctx, row.publicID(), sp)
}

// EtherRowSpec shares the existing request-memoized collection descriptors.
func (s *Service) EtherRowSpec(ctx context.Context, id string) *core.CollectionSpec {
	rows, _ := reqmemo.Do(ctx, fmt.Sprintf("ether-row-specs:%p", s), func() (map[string]*core.CollectionSpec, error) {
		rows, err := s.readSpecRows(ctx, " WHERE id>=? AND builtin=1", etherRowIDBase)
		out := map[string]*core.CollectionSpec{}
		for _, row := range rows {
			if row.builtin && strings.HasPrefix(row.slug, "ether-row-") {
				out[row.slug] = &row.spec
			}
		}
		return out, err
	})
	return rows[id]
}

// FilterEtherRow applies the collection's rules to one already eligible row.
// It reads only these candidates, preserving episodes, source metadata and
// source order. Each generated shelf is filtered and limited independently.
func (s *Service) FilterEtherRow(ctx context.Context, sp core.CollectionSpec, viewer *core.User, now time.Time, titles []core.Title) ([]core.Title, error) {
	if len(sp.Rules)+len(sp.Exclude) == 0 && sp.Sort == "source" && sp.Limit == 0 &&
		sp.Rotate == nil && sp.MediaType == MediaMixed {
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
	var snap *snapshot
	if s.idx != nil {
		snap = s.idx.current()
	}
	for i, t := range titles {
		show := t.Type == core.TypeShow || t.Type == core.TypeSeason || t.Type == core.TypeEpisode
		if sp.MediaType == MediaMovie && t.Type != core.TypeMovie || sp.MediaType == MediaShow && !show {
			continue
		}
		entry := entryFromTitle(t, in)
		if snap != nil && snap.entries[t.Key] != nil {
			entry = snap.entries[t.Key]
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
	for _, r := range all {
		switch {
		case r.field == "watchProvider":
			ec.providers[r], _ = s.providerSet(ctx, &sp, r, slices.Contains(rules, r), rules, func(string, ...any) {})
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
		keys = s.personalOrder(ctx, 0, sp.ID, viewer, keys)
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
	rows, err := row.load(ctx, viewer, core.RowSource{Kind: row.info.Kind, Params: src.Params}, src.List)
	if err != nil {
		return nil, err
	}
	var out []core.Title
	seen := map[core.RatingKey]bool{}
	for _, titles := range rows {
		items, err := s.FilterEtherRow(ctx, sp, viewer, s.now(), titles)
		if err != nil {
			return nil, err
		}
		for _, title := range items {
			if !seen[title.Key] {
				seen[title.Key] = true
				out = append(out, title)
			}
		}
	}
	return out, nil
}
