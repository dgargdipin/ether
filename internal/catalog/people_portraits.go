package catalog

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) hydratePeopleAvailability(ctx context.Context, items []core.Title, facts core.TitleFacts, needsAvailabilityFacts func(core.Title) bool) error {
	if needsAvailabilityFacts == nil || len(items) == 0 {
		return nil
	}
	var availabilityRows []core.Title
	var positions []int
	for n, title := range items {
		if needsAvailabilityFacts(title) {
			availabilityRows = append(availabilityRows, title)
			positions = append(positions, n)
		}
	}
	if err := c.hydrateFacts(ctx, availabilityRows, core.VisibilityFacts&^facts); err != nil {
		return err
	}
	for n, pos := range positions {
		items[pos] = availabilityRows[n]
	}
	return nil
}

// CachedPortraitTitles reads fresh visibility facts and the requested credits,
// never the minute cache. Movie/show portraits need no episode counts, trailers,
// alternate names or other people's credits. The caller owns the policy lease
// and must repeat this read and fence changes before publishing results.
func (c *Catalog) CachedPortraitTitles(ctx context.Context, subjects map[core.RatingKey][]int64, cfg config.Catalog, now time.Time, facts core.TitleFacts, needsAvailabilityFacts func(core.Title) bool) (map[core.RatingKey]core.Title, error) {
	return c.cachedPortraitTitles(ctx, subjects, cfg, now, facts, needsAvailabilityFacts, false, nil)
}

// RecheckPortraitTitles repeats current visibility and named-credit membership.
// Only the initial read needs portrait/IMDb metadata; this result never escapes
// the final membership proof.
func (c *Catalog) RecheckPortraitTitles(ctx context.Context, subjects map[core.RatingKey][]int64, cfg config.Catalog, now time.Time, facts core.TitleFacts, needsAvailabilityFacts func(core.Title) bool) (map[core.RatingKey]core.Title, error) {
	return c.cachedPortraitTitles(ctx, subjects, cfg, now, facts, needsAvailabilityFacts, true, nil)
}

// PagePortraitTitles reads fresh child policy and its distinct parents in the
// same statement. Parents contains zero values for absent or denied rows, so
// the caller only needs a separate read for keys outside this batch.
func (c *Catalog) PagePortraitTitles(ctx context.Context, subjects map[core.RatingKey][]int64, cfg config.Catalog, now time.Time, facts core.TitleFacts, needsAvailabilityFacts func(core.Title) bool, membershipOnly bool) (titles, parents map[core.RatingKey]core.Title, err error) {
	parents = make(map[core.RatingKey]core.Title)
	titles, err = c.cachedPortraitTitles(ctx, subjects, cfg, now, facts, needsAvailabilityFacts, membershipOnly, parents)
	return titles, parents, err
}

func (c *Catalog) cachedPortraitTitles(ctx context.Context, subjects map[core.RatingKey][]int64, cfg config.Catalog, now time.Time, facts core.TitleFacts, needsAvailabilityFacts func(core.Title) bool, membershipOnly bool, parents map[core.RatingKey]core.Title) (map[core.RatingKey]core.Title, error) {
	filter := c.visibilityFilter()
	facts |= c.policyFacts(filter) | core.FactHomeRelease
	parentFacts := facts
	includeParents := false
	var keys, children []core.RatingKey
	fullTitles := make(map[core.RatingKey]bool)
	for key := range subjects {
		switch {
		case key.Kind() == core.KindMovie || key.Kind() == core.KindShow:
			keys = append(keys, key)
		case parents != nil && key.Kind() == core.KindEpisode && !key.Allocated():
			includeParents = true
			keys = append(keys, key)
			facts |= core.FactKeywords
		default:
			children = append(children, key)
		}
	}
	slices.Sort(keys)
	out := make(map[core.RatingKey]core.Title, len(subjects))
	if len(children) > 0 {
		var err error
		out, err = c.CachedCreditTitles(ctx, children, cfg, now)
		if err != nil {
			return nil, err
		}
	}
	// One read for every requested title: the rows are read by one bound
	// key list, so splitting the list would only add statements as more
	// people match.
	if part := keys; len(part) > 0 {
		args := make([]any, len(part))
		for i, k := range part {
			args[i] = int64(k)
		}
		// A viewer's safety policy can need facts even when the catalogue
		// filter is passive.
		items, err := c.readVisibilityRowsWithParents(ctx, args, facts, facts != 0, includeParents, includeParents)
		if err != nil {
			return nil, err
		}
		var parentRows []core.Title
		if includeParents {
			childKeys := make(map[core.RatingKey]bool, len(part))
			for _, key := range part {
				childKeys[key] = true
			}
			// The same show can be a requested title and an episode's
			// parent. Only remove rows that were added for parent policy.
			var requestedParents map[core.RatingKey]bool
			for _, title := range items {
				if childKeys[title.Key] && title.ShowKey != 0 {
					if requestedParents == nil {
						requestedParents = make(map[core.RatingKey]bool)
					}
					requestedParents[title.ShowKey] = true
					parents[title.ShowKey] = core.Title{}
				}
			}
			items = slices.DeleteFunc(items, func(title core.Title) bool {
				if requestedParents[title.Key] {
					parent := title
					if parentFacts&core.FactKeywords == 0 {
						parent.Keywords = nil
					}
					parentRows = append(parentRows, parent)
				}
				return !childKeys[title.Key]
			})
			admitted, err := c.peopleVisibilityFromRows(ctx, parentRows, cfg, now, parentFacts, needsAvailabilityFacts, true)
			if err != nil {
				return nil, err
			}
			for key, title := range admitted {
				parents[key] = title
			}
		}
		var full []core.RatingKey
		items = slices.DeleteFunc(items, func(title core.Title) bool {
			// An episode matched against current release evidence can still
			// need its complete series identity and credit facts.
			if title.Type == core.TypeEpisode && needsAvailabilityFacts != nil && needsAvailabilityFacts(title) {
				full = append(full, title.Key)
				return true
			}
			return false
		})
		if len(full) > 0 {
			titles, err := c.CachedCreditTitles(ctx, full, cfg, now)
			if err != nil {
				return nil, err
			}
			for _, key := range full {
				if title, ok := titles[key]; ok {
					out[key] = title
					fullTitles[key] = true
				}
			}
		}
		if err := c.hydratePeopleAvailability(ctx, items, facts, needsAvailabilityFacts); err != nil {
			return nil, err
		}
		for _, title := range items {
			if !c.cachedListVisible(&title) || !c.creditTitleVisible(ctx, &title, cfg, now, filter) {
				continue
			}
			out[title.Key] = title
		}
	}
	// Exact pairs keep work independent of unrelated credits on the same title.
	var pairs []personKey
	for _, key := range keys {
		if _, ok := out[key]; !ok || fullTitles[key] {
			continue
		}
		seen := map[int64]bool{}
		for _, id := range subjects[key] {
			if id > 0 && !seen[id] {
				pairs = append(pairs, personKey{id, key})
				seen[id] = true
			}
		}
	}
	if len(pairs) > 0 {
		values := make([][2]int64, len(pairs))
		for i, pair := range pairs {
			values[i] = [2]int64{int64(pair.key), pair.person}
		}
		payload, err := json.Marshal(values)
		if err != nil {
			return nil, err
		}
		wanted := `SELECT json_extract(value,'$[0]'), json_extract(value,'$[1]') FROM json_each(?)`
		if store.DialectOf(c.db) == store.Postgres {
			wanted = `SELECT CAST(value->>0 AS BIGINT), CAST(value->>1 AS BIGINT) FROM json_array_elements(CAST(? AS JSON))`
		}
		query := `SELECT cr.key, cr.person_tmdb, cr.kind, cr.name, cr.role, cr.thumb,
			cr.provider_id, COALESCE(p.imdb,''), cr.ord
			FROM wanted w CROSS JOIN catalog_credits cr LEFT JOIN catalog_people p ON p.person_tmdb=cr.person_tmdb
			WHERE cr.key=w.key AND cr.person_tmdb=w.person ORDER BY cr.key,cr.kind,cr.ord`
		if membershipOnly {
			query = `SELECT cr.key, cr.person_tmdb, 'cast', MAX(cr.name), '', '', '', '', 0
				FROM wanted w CROSS JOIN catalog_credits cr
				WHERE cr.key=w.key AND cr.person_tmdb=w.person AND cr.name<>''
				GROUP BY cr.key,cr.person_tmdb`
		}
		rows, err := c.db.QueryContext(ctx, `WITH wanted(key,person) AS (`+wanted+`) `+query, string(payload))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key core.RatingKey
			var person core.Person
			var kind string
			var ord int
			if err := rows.Scan(&key, &person.TMDB, &kind, &person.Name, &person.Role, &person.ThumbPath, &person.ID, &person.IMDB, &ord); err != nil {
				rows.Close()
				return nil, err
			}
			title := out[key]
			switch kind {
			case "director":
				title.Directors = append(title.Directors, person)
			case "writer":
				title.Writers = append(title.Writers, person)
			case "crew":
				title.Crew = append(title.Crew, person)
			default:
				title.Cast = append(title.Cast, person)
			}
			out[key] = title
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
