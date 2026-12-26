package catalog

import (
	"context"
	"regexp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var joinedTitleSeparator = regexp.MustCompile(`(?i)[&+,/]|\s+and\s+`)

// joinedRootTitles checks the same local and discovery indexes as ordinary
// search. It returns the candidate keys together so policy and detail reads
// can use one batch across all the component titles.
func (c *Catalog) joinedRootTitles(ctx context.Context, query string, wantMovie, wantTV, indexed, skipRelease, unfiltered bool, limit int) ([]core.RatingKey, map[core.RatingKey]float64, []core.Title, [][]core.RatingKey) {
	var localExact func(string) []core.RatingKey
	if indexed {
		localExact = func(text string) []core.RatingKey {
			keys, _, names := c.searchKeys(parseSearchQuery(text), wantMovie, wantTV, limit, false)
			return slices.DeleteFunc(keys, func(key core.RatingKey) bool { return names[key] == "" })
		}
	}
	return c.resolveJoinedRootTitles(ctx, query, wantMovie, wantTV, skipRelease, unfiltered, limit, localExact)
}

func (c *Catalog) resolveJoinedRootTitles(ctx context.Context, query string, wantMovie, wantTV, skipRelease, unfiltered bool, limit int,
	localExact func(string) []core.RatingKey,
) ([]core.RatingKey, map[core.RatingKey]float64, []core.Title, [][]core.RatingKey) {
	separators := joinedTitleSeparator.FindAllStringIndex(query, 5)
	if len(separators) == 0 || len(separators) >= 5 {
		return nil, nil, nil, nil
	}
	type matches struct {
		keys []core.RatingKey
		tail []core.Title
	}
	cache := make(map[string]matches)
	probe := func(text string) matches {
		if found, ok := cache[text]; ok {
			return found
		}
		var found matches
		if text != "" && ctx.Err() == nil {
			sq := parseSearchQuery(text)
			if localExact != nil {
				found.keys = localExact(text)
			}
			exact := ExactTitleMatcher(text)
			hits, _ := c.searchTail(sq, wantMovie, wantTV, limit)
			for _, entry := range hits {
				t := entry.Title
				if !t.Adult && exact(t) && !c.inLibrary(t.Key) && (unfiltered || skipRelease || entry.DateUnknown || t.IsReleased(c.now())) {
					t.SearchScore = 1
					found.tail = append(found.tail, t)
				}
			}
		}
		cache[text] = found
		return found
	}
	whole := probe(query)
	if len(whole.keys)+len(whole.tail) > 0 {
		return nil, nil, nil, nil
	}
	// Longer components are tried first so punctuation inside a title can
	// survive, for example the comma in "Paris, Texas & Seeds".
	var split func(int, int) ([]matches, bool)
	split = func(start, next int) ([]matches, bool) {
		if start > 0 {
			if found := probe(strings.TrimSpace(query[start:])); len(found.keys)+len(found.tail) > 0 {
				return []matches{found}, true
			}
		}
		for i := len(separators) - 1; i >= next; i-- {
			found := probe(strings.TrimSpace(query[start:separators[i][0]]))
			if len(found.keys)+len(found.tail) == 0 {
				continue
			}
			if rest, ok := split(separators[i][1], i+1); ok {
				return append([]matches{found}, rest...), true
			}
		}
		return nil, false
	}
	parts, ok := split(0, 0)
	if !ok {
		return nil, nil, nil, nil
	}
	var keys []core.RatingKey
	var tail []core.Title
	var groups [][]core.RatingKey
	scores := make(map[core.RatingKey]float64)
	for _, part := range parts {
		group := slices.Clone(part.keys)
		for _, t := range part.tail {
			group = append(group, t.Key)
		}
		groups = append(groups, group)
		for _, key := range part.keys {
			if _, exists := scores[key]; !exists {
				keys = append(keys, key)
				scores[key] = 1
			}
		}
		tail = append(tail, part.tail...)
	}
	return keys, scores, tail, groups
}

// searchJoinedRanks accepts a split only if every component has an admitted
// representative. Read all admitted exact keys for each component so neither
// split recognition nor the final page/count loses matches to a candidate cap.
func (c *Catalog) searchJoinedRanks(ctx context.Context, query string, types []core.MediaType, filters []core.Filter,
	authorizeLive func(context.Context, []core.Title) ([]core.Title, error),
) ([]core.TitleSearchKey, []core.Title, bool, error) {
	if !joinedTitleSeparator.MatchString(query) {
		return nil, nil, false, nil
	}
	if _, year := searchTitleYear(query); year != 0 {
		return nil, nil, false, nil
	}
	movie, show := slices.Contains(types, core.TypeMovie), slices.Contains(types, core.TypeShow)
	if !movie && !show {
		return nil, nil, false, nil
	}
	rootTypes := make([]core.MediaType, 0, 2)
	if movie {
		rootTypes = append(rootTypes, core.TypeMovie)
	}
	if show {
		rootTypes = append(rootTypes, core.TypeShow)
	}
	policy, values, err := c.searchRootAdmission(ctx, filters, "t.key")
	if err != nil {
		return nil, nil, false, err
	}
	_, local := localSearchScope(ctx)
	var lexiconErr error
	probe := func(text string) []core.RatingKey {
		if lexiconErr != nil {
			return nil
		}
		arms, err := c.storedPostingArms(ctx, parseSearchQuery(text), rootTypes, core.ScopedSearch(ctx), true)
		if err != nil {
			lexiconErr = err
			return nil
		}
		source := c.renderStoredPostingRanks(ctx, arms, policy, values, 0, false)
		if source.sql == "" {
			return nil
		}
		sql := "SELECT key FROM (" + source.sql + ") exact_matches"
		if text == query {
			// A visible literal title wins over the joined reading.
			sql += " LIMIT 1"
		}
		db := c.metadataReader(ctx)
		rows, err := store.QueryRead(ctx, db, store.PlanOnce(db, sql), source.args...)
		if err != nil {
			lexiconErr = err
			return nil
		}
		defer rows.Close()
		var keys []core.RatingKey
		for rows.Next() {
			var key core.RatingKey
			if err := rows.Scan(&key); err != nil {
				lexiconErr = err
				return nil
			}
			keys = append(keys, key)
		}
		lexiconErr = rows.Err()
		return keys
	}
	keys, scores, tail, groups := c.resolveJoinedRootTitles(ctx, query, movie, show, local, false, 20, probe)
	if lexiconErr != nil {
		return nil, nil, false, lexiconErr
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	if len(groups) == 0 {
		return nil, nil, false, nil
	}
	if core.ScopedSearch(ctx) {
		tail = nil
	}
	if authorizeLive != nil && len(tail) > 0 {
		var err error
		tail, err = authorizeLive(ctx, tail)
		if err != nil {
			return nil, nil, false, err
		}
	}
	name := strings.Join(parseSearchQuery(query).words, " ")
	admitted := make(map[core.RatingKey]bool, len(keys)+len(tail))
	out := make([]core.TitleSearchKey, 0, len(keys))
	for _, key := range keys {
		admitted[key] = true
		out = append(out, core.TitleSearchKey{Key: key, Score: scores[key], NameRank: core.ExactTitleName})
	}
	for i := range tail {
		tail[i].SearchExactName = name
		admitted[tail[i].Key] = true
	}
	for _, group := range groups {
		if !slices.ContainsFunc(group, func(key core.RatingKey) bool { return admitted[key] }) {
			return nil, nil, false, nil
		}
	}
	return out, tail, true, nil
}

func hasEveryJoinedTitle(items []core.Title, groups [][]core.RatingKey) bool {
	for _, keys := range groups {
		if !slices.ContainsFunc(items, func(t core.Title) bool { return slices.Contains(keys, t.Key) }) {
			return false
		}
	}
	return true
}

// Reserve the best match for each component, then fill the rest of the
// window in score order. Preserve that order among the selected results.
func rankJoinedTitles(items []core.Title, groups [][]core.RatingKey, limit int, name string) []core.Title {
	selected := make(map[core.RatingKey]bool, min(limit, len(items)))
	for _, group := range groups {
		if i := slices.IndexFunc(items, func(t core.Title) bool { return slices.Contains(group, t.Key) }); i >= 0 {
			selected[items[i].Key] = true
		}
	}
	for _, t := range items {
		if len(selected) >= limit {
			break
		}
		selected[t.Key] = true
	}
	out := make([]core.Title, 0, min(limit, len(items)))
	for _, t := range items {
		if selected[t.Key] && len(out) < limit {
			t.SearchExactName = name
			out = append(out, t)
		}
	}
	return out
}

// Check the small candidate set with the same membership conditions as
// scoped title search. Both media kinds share this bounded read.
func (c *Catalog) filterJoinedTitleScope(ctx context.Context, scope core.Filter, items []core.Title) ([]core.Title, error) {
	if len(items) == 0 {
		return items, nil
	}
	var arms []string
	var args []any
	for _, kind := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		var keys []any
		for _, t := range items {
			if t.Type == kind {
				keys = append(keys, int64(t.Key))
			}
		}
		if len(keys) == 0 {
			continue
		}
		where, membership, err := c.scopedSearchMembership(ctx, scope, kind)
		if err != nil {
			return nil, err
		}
		arms = append(arms, "SELECT t.key FROM catalog_titles t WHERE t.key IN ("+placeholders(len(keys))+") AND ("+where+")")
		args = append(args, keys...)
		args = append(args, membership...)
	}
	if len(arms) == 0 {
		return nil, nil
	}
	rows, err := c.db.QueryContext(ctx, strings.Join(arms, " UNION ALL "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	allowed := make(map[core.RatingKey]bool, len(items))
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		allowed[core.RatingKey(key)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(items, func(t core.Title) bool { return !allowed[t.Key] }), nil
}
