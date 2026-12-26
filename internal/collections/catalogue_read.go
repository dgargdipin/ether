package collections

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// namedReadChunk bounds the keys one read of named titles binds.
const namedReadChunk = 500

// ruleSnapshot reads the catalogue an evaluation uses: with a catalogue
// source, the titles its rules could match (catalogueRulesFilter), plus
// the titles named by its sources, pushdown and providers. Titles the
// filter leaves out fail the rules, so the evaluation keeps what it would
// keep reading the whole catalogue.
//
// Under match "any" with per-viewer rules a title may match for a viewer
// alone, so the build keeps every catalogue title; an upcoming or mixed
// spec also reads every title released after now, since refreshing it can
// change what it matches.
func (s *Service) ruleSnapshot(ctx context.Context, sp core.CollectionSpec, rules, excludes []*rule, ec *evalCtx, hasCatalog, anyPersonal bool, named []core.RatingKey, now time.Time) (*snapshot, error) {
	// Preview cards omit credits. Only person rules need them to determine
	// membership, including when the rule appears in the exclusions.
	personRule := func(r *rule) bool { return r.field == "person" }
	withCredits := !IsPreview(ctx) || slices.ContainsFunc(rules, personRule) || slices.ContainsFunc(excludes, personRule)
	var items []catalogItem
	if hasCatalog {
		f := admitAll
		if !anyPersonal {
			f = catalogueRulesFilter(store.DialectOf(s.db), rules, excludes, sp.Match, ec)
		}
		where, args := f.where, f.args
		if sp.ReleaseMode == "upcoming" || sp.ReleaseMode == "mixed" {
			where = "(" + where + ") OR t.released_ts>?"
			args = append(slices.Clone(args), now.Unix())
		}
		read, err := s.mirror.SnapshotWhere(ctx, now, where, args, withCredits)
		if err != nil {
			return nil, err
		}
		for _, item := range read {
			items = append(items, catalogItem{item.Title, item.Detailed})
		}
	}
	read := map[core.RatingKey]bool{}
	for _, item := range items {
		read[item.title.Key] = true
	}
	var keys []core.RatingKey
	for _, k := range named {
		if k.IsPluginKey() || read[k] || (k.Kind() != core.KindMovie && k.Kind() != core.KindShow) {
			continue
		}
		read[k] = true
		keys = append(keys, k)
	}
	more, err := s.namedCatalogue(ctx, keys, now, withCredits)
	if err != nil {
		return nil, err
	}
	items = append(items, more...)
	// The catalogue's order: most popular first, then key.
	slices.SortFunc(items, func(a, b catalogItem) int {
		if a.title.Popularity != b.title.Popularity {
			if a.title.Popularity > b.title.Popularity {
				return -1
			}
			return 1
		}
		return compareKeys(a.title.Key, b.title.Key)
	})
	snap := &snapshot{entries: make(map[core.RatingKey]*entry, len(items)), order: make([]*entry, 0, len(items)), builtAt: now}
	in := newInterner()
	for _, item := range items {
		e := entryFromTitle(item.title, in, now)
		e.detail = e.detail || item.detailed
		snap.entries[e.key] = e
		snap.order = append(snap.order, e)
	}
	return snap, nil
}

// namedCatalogue reads the browsable catalogue titles among keys, which
// must be movie or show keys, namedReadChunk at a time by primary key.
func (s *Service) namedCatalogue(ctx context.Context, keys []core.RatingKey, now time.Time, withCredits bool) ([]catalogItem, error) {
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	var items []catalogItem
	for start := 0; start < len(keys); start += namedReadChunk {
		part := keys[start:min(start+namedReadChunk, len(keys))]
		args := make([]any, len(part))
		for i, k := range part {
			args[i] = int64(k)
		}
		read, err := s.mirror.SnapshotWhere(ctx, now, "t.key IN ("+store.Placeholders(len(part))+")", args, withCredits)
		if err != nil {
			return nil, err
		}
		for _, item := range read {
			items = append(items, catalogItem{item.Title, item.Detailed})
		}
	}
	return items, nil
}

type catalogItem struct {
	title    core.Title
	detailed bool
}

func compareKeys(a, b core.RatingKey) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
