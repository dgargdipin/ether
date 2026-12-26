package catalog

import (
	"context"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// RankedHistoryTitles resolves a bounded top-history window with Get's normal
// refresh and visibility rules. Submit the window to the year checker once.
func (c *Catalog) RankedHistoryTitles(ctx context.Context, keys []core.RatingKey) []core.Title {
	if len(keys) > 4 {
		c.PreloadStored(ctx, keys)
	}
	type result struct {
		title *core.Title
		err   error
	}
	results := make([]result, len(keys))
	slots := make(chan struct{}, 8)
	var reads sync.WaitGroup
	for i, key := range keys {
		slots <- struct{}{}
		reads.Go(func() {
			defer func() { <-slots }()
			results[i].title, results[i].err = c.getVisibleTitle(ctx, key)
		})
	}
	reads.Wait()
	titles := make([]core.Title, 0, len(results))
	var movies []core.Title
	for _, r := range results {
		if r.title == nil {
			continue
		}
		if r.title.Type == core.TypeMovie {
			movies = append(movies, *r.title)
		}
		if r.err == nil {
			titles = append(titles, *r.title)
		}
	}
	c.kickMovieYears(movies)
	return titles
}

// StoredHistoryTitles resolves a history window from the mirror in batches.
// The history renderer applies the viewer's current policy and may fall back
// to a saved snapshot for an owner when the catalogue row has gone away.
func (c *Catalog) StoredHistoryTitles(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	aliases, err := c.ResolveTitleAliases(ctx, keys)
	if err != nil {
		return nil, err
	}
	current := make([]core.RatingKey, 0, len(keys))
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		if alias := aliases[key]; alias != 0 {
			key = alias
		}
		if !seen[key] {
			seen[key] = true
			current = append(current, key)
		}
	}
	stored, err := c.readStoredBatch(ctx, current)
	if err != nil {
		return nil, err
	}
	titles := make([]core.Title, 0, len(stored))
	for _, key := range current {
		if row, ok := stored[key]; ok {
			titles = append(titles, row.t)
		} else if title, ok := c.summaryTitle(key); ok {
			titles = append(titles, title)
		}
	}
	if err := c.ProjectEpisodeTitles(ctx, titles); err != nil {
		return nil, err
	}
	visibility, err := c.unscopedListReleaseFacts(ctx, titles)
	if err != nil {
		return nil, err
	}
	var needsSource []*core.Title
	admitted := make(map[core.RatingKey]bool, len(titles))
	for i := range titles {
		t := &titles[i]
		if c.visibleTitleAt(visibility, t) {
			admitted[t.Key] = true
		} else if !t.Adult {
			needsSource = append(needsSource, t)
		}
	}
	pinned, err := c.historyPinnedChildren(ctx, needsSource)
	if err != nil {
		return nil, err
	}
	var needsOwned []core.RatingKey
	for _, t := range needsSource {
		if (t.Type == core.TypeShow && pinned[t.Key] != nil) || (t.Type == core.TypeSeason && pinned[t.ShowKey][t.Season]) {
			admitted[t.Key] = true
		} else {
			needsOwned = append(needsOwned, t.Key)
		}
	}
	owned, err := c.ArrLibraryDownloadedMany(ctx, needsOwned)
	if err != nil {
		return nil, err
	}
	out := titles[:0]
	for _, title := range titles {
		if admitted[title.Key] || owned[title.Key] {
			out = append(out, title)
		}
	}
	return out, nil
}

// historyPinnedChildren loads the shows and seasons with a pinned, non-adult
// episode in one read, limited to the containers that need this exception.
func (c *Catalog) historyPinnedChildren(ctx context.Context, titles []*core.Title) (map[core.RatingKey]map[int]bool, error) {
	if c.playbackPins.Load() == nil {
		return nil, nil
	}
	var shows []core.RatingKey
	for _, t := range titles {
		switch t.Type {
		case core.TypeShow:
			shows = append(shows, t.Key)
		case core.TypeSeason:
			shows = append(shows, t.ShowKey)
		}
	}
	if len(shows) == 0 {
		return nil, nil
	}
	filter, args := c.keyMembership("ep.show_key", false, shows)
	rows, err := c.db.QueryContext(ctx, `SELECT DISTINCT ep.show_key, ep.season
		FROM resolver_pins rp JOIN catalog_titles ep ON ep.key=rp.rating_key
		WHERE ep.type='episode' AND ep.adult=0 AND `+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pinned := make(map[core.RatingKey]map[int]bool)
	for rows.Next() {
		var show core.RatingKey
		var season int
		if err := rows.Scan(&show, &season); err != nil {
			return nil, err
		}
		if pinned[show] == nil {
			pinned[show] = make(map[int]bool)
		}
		pinned[show][season] = true
	}
	return pinned, rows.Err()
}
