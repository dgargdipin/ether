package catalog

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// ScheduledEpisodes is deliberately separate from Children/Get: discovery,
// autoplay, downloads and playback must never acquire future episodes through it.
func (c *Catalog) ScheduledEpisodes(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	if !c.config().ShowUpcomingEpisodes || key.Kind() != core.KindSeason && key.Kind() != core.KindEpisode {
		return nil, core.ErrNotFound
	}
	if items, ok := c.exportSchedule(ctx, key); ok {
		return items, ctx.Err()
	}
	parent, show, order, err := c.orderForParent(ctx, key)
	if err != nil {
		return nil, err
	}
	if parent == nil || show == nil || show.Adult || parent.Adult {
		return nil, core.ErrNotFound
	}
	if key.Kind() == core.KindEpisode {
		if err := c.projectSingle(ctx, parent); err != nil {
			return nil, err
		}
		date := parent.EpisodeAirDate
		if !date.IsZero() && date.After(c.now()) {
			return []core.Title{*parent}, nil
		}
		return []core.Title{}, nil
	}
	if err := c.projectSingle(ctx, parent); err != nil {
		return nil, err
	}
	if !c.visibleTitle(parent) {
		return nil, core.ErrNotFound
	}

	if providerLayout(show, order) {
		season, err := c.orderSeasonByKey(ctx, show.Key, order, key)
		if errors.Is(err, core.ErrNotFound) {
			return []core.Title{}, nil
		}
		if err != nil {
			return nil, err
		}
		if season.Season <= 0 {
			return nil, core.ErrNotFound
		}
		page, err := c.orderedEpisodePage(ctx, show, order, season.Season, 0, scheduledSeasonLimit, true)
		return page.Items, err
	}
	if parent.Season <= 0 {
		return nil, core.ErrNotFound
	}
	out, err := c.scanTitleKeys(ctx, `SELECT `+titleCols+` FROM catalog_titles
 WHERE type='episode' AND show_key=? AND season=? AND key<5000000000000000 AND adult=0 AND released_ts>?
 ORDER BY episode LIMIT ?`, show.Key, parent.Season, c.now().Unix(), scheduledSeasonLimit)
	if err != nil {
		return nil, err
	}
	if err := c.hydrateSlice(ctx, out); err != nil {
		return nil, err
	}
	if err := c.ProjectEpisodeTitles(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

const scheduledSeasonLimit = 1000

// ScheduledSeasonBatch reads the stored future tail for canonical seasons
// in one series. Other episode orders retain their existing schedule reader.
func (c *Catalog) ScheduledSeasonBatch(ctx context.Context, showKey core.RatingKey, keys []core.RatingKey) (map[core.RatingKey][]core.Title, bool, error) {
	out := make(map[core.RatingKey][]core.Title, len(keys))
	if !c.config().ShowUpcomingEpisodes || len(keys) == 0 {
		return out, true, nil
	}
	if showKey.Allocated() {
		return nil, false, nil
	}
	show, err := c.storedTitle(ctx, showKey)
	if err != nil {
		return nil, false, nil
	}
	var order core.EpisodeOrder
	if c.canProjectAlternateOrders() {
		effective, err := c.effectiveEpisodeOrder(ctx, show)
		if err != nil {
			return nil, false, err
		}
		order = effective.Order
	} else {
		effective, err := c.episodeLibraryDefault(ctx, show)
		if err != nil {
			return nil, false, err
		}
		order = effective.LibraryDefault
	}
	if providerLayout(show, order) {
		return nil, false, nil
	}
	if show.Adult {
		return out, true, nil
	}
	stored, err := c.readStoredBatch(ctx, keys)
	if err != nil {
		return nil, false, err
	}
	byNumber := make(map[int]core.RatingKey, len(stored))
	var numbers []string
	for _, key := range keys {
		if key.Allocated() {
			return nil, false, nil
		}
		row, found := stored[key]
		if !found || row.t.Adult {
			continue
		}
		season := row.t
		if season.ShowKey != showKey || season.Season != key.Season() || key.Parent() != showKey {
			return nil, false, nil
		}
		if season.Season > 0 && c.visibleTitle(&season) && byNumber[season.Season] == 0 {
			numbers = append(numbers, strconv.Itoa(season.Season))
			byNumber[season.Season] = key
		}
	}
	if len(numbers) == 0 {
		return out, true, nil
	}
	selected, err := c.scanTitleKeys(ctx, `SELECT `+titleCols+` FROM (
 SELECT catalog_titles.*,ROW_NUMBER() OVER (PARTITION BY season ORDER BY episode) AS season_position
 FROM catalog_titles WHERE type='episode' AND show_key=? AND season IN (`+strings.Join(numbers, ",")+`)
 AND key<5000000000000000 AND adult=0 AND released_ts>?
) scheduled WHERE season_position<=? ORDER BY season,season_position`, showKey, c.now().Unix(), scheduledSeasonLimit)
	if err != nil {
		return nil, false, err
	}
	if err := c.hydrateSlice(ctx, selected); err != nil {
		return nil, false, err
	}
	seasons := make([]int, len(selected))
	for n, title := range selected {
		seasons[n] = title.Season
	}
	if err := c.ProjectEpisodeTitles(ctx, selected); err != nil {
		return nil, false, err
	}
	for n, title := range selected {
		key := byNumber[seasons[n]]
		if key != 0 {
			out[key] = append(out[key], title)
		}
	}
	return out, true, nil
}

func (c *Catalog) refreshProviderSchedule(ctx context.Context, show *core.Title, order core.EpisodeOrder) error {
	seasons, err := c.ensureOrderManifest(ctx, show, order)
	if err != nil {
		return err
	}
	var newest []orderSeason
	for i := len(seasons) - 1; i >= 0 && len(newest) < 2; i-- {
		if seasons[i].Season > 0 {
			newest = append(newest, seasons[i])
		}
	}
	for i, season := range newest {
		if i > 0 {
			d := metadataDate(newest[0].AirDate)
			if !d.IsZero() && !d.After(c.now()) {
				break
			}
		}
		if err := c.ensureOrderSeason(ctx, show, order, season); err != nil {
			return err
		}
	}
	return nil
}
