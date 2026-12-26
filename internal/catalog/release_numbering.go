package catalog

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ReleaseEpisodeLayout reads only one show's indexed local rows. It never
// fetches metadata, and incomplete seasons remain explicitly unknown.
func (c *Catalog) ReleaseEpisodeLayout(ctx context.Context, show core.RatingKey) (core.EpisodeLayout, error) {
	t, err := c.storedTitle(ctx, show)
	if errors.Is(err, core.ErrNotFound) {
		return c.canonicalReleaseEpisodeLayout(ctx, show)
	}
	if err != nil {
		return core.EpisodeLayout{}, err
	}
	effective, err := c.effectiveEpisodeOrder(ctx, t)
	if err != nil {
		return core.EpisodeLayout{}, err
	}
	if !providerLayout(t, effective.Order) {
		return c.canonicalReleaseEpisodeLayout(ctx, show)
	}
	chosen, _, err := c.readEpisodeLayout(ctx, t, effective.Order)
	if err != nil {
		return core.EpisodeLayout{}, err
	}
	out := core.EpisodeLayout{Numbers: map[core.EpisodeNumber]int{}, Seasons: map[int]bool{}, Complete: chosen.Complete}
	for n := range chosen.Seasons {
		if n > 0 {
			out.Seasons[n] = true
		}
	}
	for _, ep := range chosen.Episodes {
		if ep.Season > 0 && ep.Absolute > 0 {
			out.Numbers[core.EpisodeNumber{Season: ep.Season, Episode: ep.Episode}] = ep.Absolute
		}
	}
	return out, nil
}

func (c *Catalog) canonicalReleaseEpisodeLayout(ctx context.Context, show core.RatingKey) (core.EpisodeLayout, error) {
	out := core.EpisodeLayout{Numbers: map[core.EpisodeNumber]int{}, Seasons: map[int]bool{}, Complete: map[int]bool{}}
	rows, err := c.db.QueryContext(ctx, `SELECT season,child_count FROM catalog_titles WHERE show_key=? AND type='season' AND key<3900000000000000 AND season>0 ORDER BY season LIMIT 1001`, show)
	if err != nil {
		return out, err
	}
	counts := map[int]int{}
	for rows.Next() {
		var season, count int
		if err = rows.Scan(&season, &count); err != nil {
			break
		}
		counts[season] = count
		out.Seasons[season] = true
	}
	scanErr := rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if scanErr != nil {
		return out, scanErr
	}
	if len(counts) == 0 || len(counts) > 1000 {
		out.Seasons = nil
		return out, nil
	}
	rows, err = c.db.QueryContext(ctx, `SELECT season,episode FROM catalog_titles ep
		WHERE show_key=? AND type='episode' AND key<5000000000000000 AND season>0 AND `+c.canonicalEpisodeMembership("ep", "?")+
		` ORDER BY season,episode LIMIT 20001`, show, show)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	seen := map[int]int{}
	totalRows := 0
	for rows.Next() {
		var season, episode int
		if err = rows.Scan(&season, &episode); err != nil {
			return out, err
		}
		totalRows++
		if totalRows > 20000 {
			out.Seasons = nil
			out.Numbers = nil
			return out, nil
		}
		absolute := episode
		if season > 1 {
			total := 0
			known := true
			for n := 1; n < season; n++ {
				if counts[n] <= 0 {
					known = false
					break
				}
				total += counts[n]
			}
			if !known {
				continue
			}
			if !(counts[season] > 0 && episode > counts[season] && episode > total) {
				absolute = total + episode
			}
		}
		out.Numbers[core.EpisodeNumber{Season: season, Episode: episode}] = absolute
		seen[season]++
	}
	for season, count := range counts {
		out.Complete[season] = count > 0 && seen[season] == count
	}
	return out, rows.Err()
}

// LocalReleaseSeasonSplit compares the displayed TVDB season with mirrored
// alternate orders. A broadcast break is weaker evidence and needs a release
// title that confirms the episode.
func (c *Catalog) LocalReleaseSeasonSplit(ctx context.Context, req core.SearchRequest) (core.SeasonSplit, error) {
	show, err := c.storedTitle(ctx, req.ArrTitleKey)
	if errors.Is(err, core.ErrNotFound) {
		return core.SeasonSplit{}, nil
	}
	if err != nil {
		return core.SeasonSplit{}, err
	}
	effective, err := c.effectiveEpisodeOrder(ctx, show)
	effectiveOrder := effective.Order.Normalized()
	if err != nil || effectiveOrder != req.EffectiveEpisodeOrder() {
		return core.SeasonSplit{}, err
	}
	current, _, err := c.readEpisodeLayout(ctx, show, effectiveOrder)
	if err != nil {
		return core.SeasonSplit{}, err
	}
	episodes, ok := consecutiveSplitEpisodes(current, false)
	if !ok || req.Episode > len(episodes) {
		return core.SeasonSplit{}, nil
	}
	var known core.SeasonSplit
	for _, order := range []core.EpisodeOrder{tmdbAired, {Source: core.MetadataTVDB, Kind: core.OrderDVD}, {Source: core.MetadataTVDB, Kind: core.OrderAired}} {
		if order == effectiveOrder {
			continue
		}
		layout, _, err := c.readEpisodeLayout(ctx, show, order)
		if err != nil {
			return core.SeasonSplit{}, err
		}
		alternate, ok := consecutiveSplitEpisodes(layout, true)
		if !ok || !slices.EqualFunc(episodes, alternate, func(a, b EpisodeCoordinate) bool { return a.Key == b.Key }) {
			continue
		}
		target := alternate[req.Episode-1]
		part := core.SeasonSplit{Season: target.Season, Offset: req.Episode - target.Episode}
		for _, ep := range alternate {
			if ep.Season == target.Season {
				part.Length++
			}
		}
		if known.Season != 0 && (known.Season != part.Season || known.Offset != part.Offset || known.Length != part.Length) {
			return core.SeasonSplit{}, nil
		}
		known = part
	}
	if known.Season != 0 || !req.Anime || req.EpisodeTitle == "" {
		return known, nil
	}
	return splitAtBroadcastBreak(episodes, req.Episode), nil
}

// consecutiveSplitEpisodes requires a complete, consecutive order. Specials
// are outside the comparison because providers may place them differently.
func consecutiveSplitEpisodes(layout EpisodeLayout, split bool) ([]EpisodeCoordinate, bool) {
	var episodes []EpisodeCoordinate
	season, number := 1, 0
	for _, ep := range layout.Episodes {
		if ep.Season == 0 {
			continue
		}
		if ep.Season == season+1 && number > 0 && split {
			season, number = ep.Season, 0
		}
		number++
		if ep.Season != season || ep.Episode != number || !layout.Complete[season] || len(episodes) == 500 {
			return nil, false
		}
		episodes = append(episodes, ep)
	}
	seasons := len(layout.Seasons)
	if _, hasSpecials := layout.Seasons[0]; hasSpecials {
		seasons--
	}
	return episodes, len(episodes) > 0 && seasons == season && (!split || season > 1)
}

func splitAtBroadcastBreak(episodes []EpisodeCoordinate, episode int) core.SeasonSplit {
	const minCourEpisodes = 6
	var split core.SeasonSplit
	start, season := 0, 1
	for i, ep := range episodes {
		if ep.AirDate.IsZero() || (i > 0 && ep.AirDate.Before(episodes[i-1].AirDate)) {
			return core.SeasonSplit{}
		}
		if i == 0 || ep.AirDate.Sub(episodes[i-1].AirDate) < 8*7*24*time.Hour {
			continue
		}
		if i-start < minCourEpisodes {
			return core.SeasonSplit{}
		}
		if season > 1 && episode > start && episode <= i {
			split = core.SeasonSplit{Season: season, Offset: start, Length: i - start, RequireTitle: true}
		}
		start, season = i, season+1
	}
	if season > 1 && len(episodes)-start >= minCourEpisodes && episode > start {
		split = core.SeasonSplit{Season: season, Offset: start, Length: len(episodes) - start, RequireTitle: true}
	}
	return split
}
