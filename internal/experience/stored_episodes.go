package experience

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// StoredEpisodeDeps let a recursive episode listing read the catalogue's
// stored episodes in key order instead of walking every series. All are
// required for that path; without them the listing walks the library.
type StoredEpisodeDeps struct {
	// Page returns stored, aired, non-adult episodes after a key, in key
	// order, of the series a browse filter admits.
	Page func(context.Context, core.Filter, core.RatingKey, int) ([]core.Title, error)
	// Count counts Page's whole set.
	Count func(context.Context, core.Filter) (int, error)
	// Unranked reports that no stored episode has a popularity.
	Unranked func(context.Context) (bool, error)
	// Customized reports that the viewer, or the owner's defaults, change
	// some series' episode set (an episode group or hidden specials).
	Customized func(context.Context, *core.User) (bool, error)
	// Searchable reports that the stored episode names match the visible layout.
	Searchable func() bool
	// HiddenSpecials is the viewer layout’s membership exclusion for aired episodes.
	HiddenSpecials func(context.Context, *core.User) ([]core.RatingKey, error)
	// ShowReady checks the canonical mirror before returning a whole-show page.
	ShowReady func(context.Context, core.RatingKey) (bool, error)
}

func (d StoredEpisodeDeps) complete() bool {
	return d.Page != nil && d.Count != nil && d.Unranked != nil && d.Customized != nil
}

// storedEpisodeBatch is the episodes read per step.
const storedEpisodeBatch = 500

// maxStoredEpisodeBatches bounds the reads behind one page. The SQL already
// carries the viewer's exclusions, so the in-process check drops little; a
// page it thins out ends short instead of walking the library.
const maxStoredEpisodeBatches = 8

// episodeCursorTTL bounds how long a page end is remembered for the next
// page of the same listing.
const episodeCursorTTL = 5 * time.Minute

type episodeCursor struct {
	after core.RatingKey
	at    time.Time
}

// episodeCursors remember where a listing's page ended, so a client paging
// through every episode (StartIndex 0, 400, 800, ...) continues from the
// last key instead of re-reading the episodes before it.
type episodeCursors struct {
	mu sync.Mutex
	m  map[string]episodeCursor
}

func (c *episodeCursors) get(key string) (core.RatingKey, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || time.Since(e.at) > episodeCursorTTL {
		return 0, false
	}
	return e.after, true
}

func (c *episodeCursors) put(key string, after core.RatingKey) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= 4096 {
		c.m = map[string]episodeCursor{}
	}
	c.m[key] = episodeCursor{after: after, at: time.Now()}
}

// storedEpisodePage answers a recursive, episodes-only listing of a series
// library from the stored episodes, in key order: one bounded read per page,
// with no season refresh or provider lookup for series the page never
// reaches. It applies only where that order is the sorted order (popularity,
// which no episode has, ties by key) and the episode set is the
// catalogue's: no custom episode order and a filter-free query. A restricted
// viewer's exclusions go into the series predicate, so the total counts only
// what they may see. ok is false otherwise.
func (s *Service) storedEpisodePage(ctx context.Context, v *core.User, library *Library, q frontend.ItemQuery) (core.Page, bool, error) {
	d := s.d.StoredEpisodes
	// The show filter below is built from the viewer alone, so a request
	// scoped to one library's rules, sources or collection membership must
	// keep the indexed/walk paths that carry that scope into SQL.
	scoped := filterHasLibraryScope(q.Filter) || q.Filter.IncludeKeys != nil
	if !d.complete() || library == nil || library.Type != core.TypeShow || !q.Recursive || len(q.Types) != 1 || q.Types[0] != core.TypeEpisode ||
		q.Watched != nil || q.Favorite != nil || q.Season != nil || q.AdjacentTo != 0 || q.StartAt != 0 || q.Limit <= 0 ||
		q.Sort != core.SortPopularity || scoped || !plainRecursiveFilter(q.Filter, library.Type) || s.d.ParentTitles == nil {
		return core.Page{}, false, nil
	}
	show := core.Filter{Type: core.TypeShow, MaxContentRating: v.MaxContentRating}
	var availabilityInSQL bool
	if s.d.PageExclusions != nil {
		ex := s.d.PageExclusions(ctx, v, core.TypeEpisode)
		if ex.Err != nil {
			return core.Page{}, false, ex.Err
		}
		availabilityInSQL = ex.AvailabilityInSQL || ex.Availability.HiddenShowSeq != 0
		var fits, none bool
		show, fits, none = viewerBrowseFilter(show, v, ex, core.TypeShow)
		if !fits {
			return core.Page{}, false, nil
		}
		if none {
			return core.Page{Items: []core.Title{}}, true, nil
		}
	}
	if ViewerRestricted(s.d.Visibility.Policy, v) {
		if s.d.PageExclusions == nil {
			return core.Page{}, false, nil
		}
		if !library.Virtual {
			if id, ok := s.d.Visibility.SectionFor(core.TypeEpisode); !ok || !SectionAllowed(v, id) {
				return core.Page{Items: []core.Title{}}, true, nil
			}
		}
	}
	if unranked, err := d.Unranked(ctx); err != nil || !unranked {
		return core.Page{}, false, err
	}
	if custom, err := d.Customized(ctx, v); err != nil || custom {
		return core.Page{}, false, err
	}
	var total int
	if !q.NoTotal {
		var err error
		total, err = d.Count(ctx, show)
		if err != nil {
			return core.Page{}, false, err
		}
	}
	offset := max(q.Offset, 0)
	listing := fmt.Sprintf("%d|%s|%+v", v.ID, library.Type, show)
	var after core.RatingKey
	skip := offset
	if offset > 0 {
		if key, ok := s.cursors.get(fmt.Sprintf("%s|%d", listing, offset)); ok {
			after, skip = key, 0
		}
	}
	items := make([]core.Title, 0, q.Limit)
	visq := q
	if visq.Filter.Type == library.Type {
		visq.Filter.Type = ""
	}
	for reads := 0; len(items) < q.Limit && reads < maxStoredEpisodeBatches; reads++ {
		batch, err := d.Page(ctx, show, after, storedEpisodeBatch)
		if err != nil {
			return core.Page{}, false, err
		}
		if len(batch) == 0 {
			break
		}
		after = batch[len(batch)-1].Key
		kept, err := s.visibleEpisodes(ctx, v, batch, visq, availabilityInSQL, library.Virtual)
		if err != nil {
			return core.Page{}, false, err
		}
		for _, title := range kept {
			if skip > 0 {
				skip--
				continue
			}
			if len(items) == q.Limit {
				break
			}
			items = append(items, title)
		}
		if len(batch) < storedEpisodeBatch {
			break
		}
	}
	if len(items) == q.Limit {
		s.cursors.put(fmt.Sprintf("%s|%d", listing, offset+len(items)), items[len(items)-1].Key)
	}
	end := offset + len(items)
	if total == core.ItemTotalMatchLimit && core.BoundedItemTotals(ctx) && len(items) == q.Limit {
		end++
	}
	return core.Page{Items: items, Total: max(total, end)}, true, nil
}

// visibleEpisodes keeps the episodes of batch the viewer may see, by the
// checks the library walk applies: the series is visible, and the episode
// is visible under it and matches the query. When skipSectionCheck is true,
// the caller already authorized a virtual/custom library so canonical section
// membership is not re-checked.
func (s *Service) visibleEpisodes(ctx context.Context, v *core.User, batch []core.Title, q frontend.ItemQuery, availabilityInSQL, skipSectionCheck bool) ([]core.Title, error) {
	batch = s.d.Visibility.Listed(core.WithCatalogViewer(ctx, v), batch)
	return s.visibleEpisodeRows(ctx, v, batch, q, availabilityInSQL, skipSectionCheck)
}

// visibleEpisodeRows checks viewer access after season visibility has been applied.
func (s *Service) visibleEpisodeRows(ctx context.Context, v *core.User, batch []core.Title, q frontend.ItemQuery, availabilityInSQL, skipSectionCheck bool) ([]core.Title, error) {
	if len(batch) == 0 {
		return batch, nil
	}
	keys := make([]core.RatingKey, 0, 8)
	seen := map[core.RatingKey]bool{}
	for _, t := range batch {
		if t.ShowKey != 0 && !seen[t.ShowKey] {
			seen[t.ShowKey] = true
			keys = append(keys, t.ShowKey)
		}
	}
	var parents map[core.RatingKey]core.Title
	var err error
	scope, scoped := core.LibraryVisibilityScope(ctx)
	local := scoped && len(scope.CatalogueSources) == 1 && core.IsLocalCatalogueSource(scope.CatalogueSources[0])
	// The indexed page and its total already describe stored episodes.
	// Resolving parents through Get can queue a season fill and change that
	// set on the next request. Authorize against the stored parent facts.
	storedParents := availabilityInSQL || core.LocalResponse(ctx) && len(q.Filter.ReleasedFilters) > 0
	if !local && storedParents && s.d.VisibilityRows != nil {
		parents, err = s.d.VisibilityRows(ctx, keys, core.VisibilityFacts)
	} else {
		parents, err = s.d.ParentTitles(ctx, keys)
	}
	if err != nil {
		return nil, err
	}
	policyRows := make([]core.Title, 0, len(batch)+len(parents))
	policyRows = append(policyRows, batch...)
	for _, parent := range parents {
		policyRows = append(policyRows, parent)
	}
	ctx = s.preparePageVisibility(ctx, v, policyRows)
	vis := s.d.Visibility
	if skipSectionCheck {
		vis = withoutSectionCheck(vis)
	}
	shown := map[core.RatingKey]bool{}
	published := !availabilityInSQL && core.PublishedAvailability(ctx)
	if published {
		parentRows := make([]core.Title, 0, len(parents))
		for key, parent := range parents {
			if parent.Key == key {
				parentRows = append(parentRows, parent)
			}
		}
		var visible []core.Title
		if skipSectionCheck {
			visible = vis.VisibleTitles(ctx, v, parentRows)
		} else {
			visible, err = s.visibleCandidates(ctx, v, parentRows)
			if err != nil {
				return nil, err
			}
		}
		for _, parent := range visible {
			shown[parent.Key] = true
		}
	} else {
		for k, parent := range parents {
			switch {
			case availabilityInSQL:
				shown[k] = parent.Key == k && vis.Playable(ctx, v, &parent)
			case skipSectionCheck:
				shown[k] = parent.Key == k && vis.Visible(ctx, v, &parent)
			default:
				shown[k] = parent.Key == k && s.visible(ctx, v, &parent)
			}
		}
	}
	vis.GetTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		title, ok := parents[key]
		if !ok || title.Key != key {
			return nil, core.ErrNotFound
		}
		return &title, nil
	}
	out := make([]core.Title, 0, len(batch))
	for i := range batch {
		title := batch[i]
		if !shown[title.ShowKey] {
			continue
		}
		if !skipSectionCheck {
			id, ok := vis.SectionFor(title.Type)
			if !ok || !SectionAllowed(v, id) {
				continue
			}
		}
		if published {
			out = append(out, title)
		} else if availabilityInSQL && vis.Playable(ctx, v, &title) || !availabilityInSQL && vis.Visible(ctx, v, &title) {
			out = append(out, title)
		}
	}
	if published {
		out = vis.VisibleTitles(ctx, v, out)
	}
	// An unscoped canonical page has already proved the same section,
	// inherited policy and availability used for its card watch data.
	if memo := frontend.RequestMemoFrom(ctx); memo != nil && !scoped && !skipSectionCheck && !ViewerRestricted(s.d.Visibility.Policy, v) {
		memo.Mu.Lock()
		if memo.Viewer != nil && memo.Viewer.ID == v.ID {
			if memo.Visible == nil {
				memo.Visible = make(map[core.RatingKey]bool, len(out))
			}
			for _, episode := range out {
				memo.Visible[episode.Key] = true
			}
		}
		memo.Mu.Unlock()
	}
	return s.filterTitleCandidates(ctx, v, out, q)
}
