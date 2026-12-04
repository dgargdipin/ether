package app

import (
	"context"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s surfaceLiveTV) ExportGuide(ctx context.Context, v *frontend.Viewer, device frontend.Device, from, until time.Time) ([]frontend.LiveChannel, []frontend.LiveProgramme, error) {
	if !s.appsOffered() {
		return nil, nil, nil
	}
	ctx = s.withApp(frontend.WithRequestMemo(ctx))
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return nil, nil, err
	}
	s.app.livetv.NoteClientActivity()
	var logos map[string]bool
	if s.surface == "m3u" && s.channelArtwork != nil {
		logos = make(map[string]bool)
	}
	channels, programmes, err := s.app.livetv.ExportGuide(ctx, viewer, from, until, logos)
	if err != nil {
		return nil, nil, err
	}
	channelRows := make([]frontend.LiveChannel, 0, len(channels))
	for _, c := range channels {
		row := frontend.LiveChannel{ID: c.ID, Name: c.Name}
		if logos[c.ID] {
			if image := s.channelArtwork(viewer, c); image.Path != "" {
				row.Images = []frontend.Image{image}
			}
		}
		channelRows = append(channelRows, row)
	}

	airings := make([]frontend.LiveProgramme, 0, len(programmes))
	titleKeys := make([]core.RatingKey, 0)
	imageKeys := make([]core.RatingKey, 0)
	seenTitles := make(map[core.RatingKey]bool)
	seenImages := make(map[core.RatingKey]bool)
	useItemImage := make([]bool, len(programmes))
	for index, p := range programmes {
		row := frontend.LiveProgramme{ID: p.ID, ChannelID: p.ChannelID, Start: p.Start, End: p.End, Item: p.Item.Key, Title: p.Item.Title, Summary: p.Item.Summary, EpisodeTitle: p.Item.EpisodeTitle, Rating: p.Item.Rating, Season: p.Item.Season, Episode: p.Item.Episode}
		if s.programmeArtwork != nil && (s.surface != "m3u" || row.Item != 0) {
			row.Images = s.programmeArtwork(viewer, p)
		}
		if len(row.Images) > 0 && (s.surface == "m3u" || p.Start.UnixMilli() <= 0 || p.ID != p.ChannelID+"-"+strconv.FormatInt(p.Start.UnixMilli(), 10)) {
			// M3U's existing programme icon format requires title scope.
			// Airing-scoped grants need a channel/start identity.
			row.Images = nil
		} else if s.guideArtwork != nil && len(row.Images) == 0 && row.Item != 0 {
			useItemImage[index] = true
		}
		if useItemImage[index] && !seenImages[row.Item] {
			switch row.Item.Kind() {
			case core.KindMovie, core.KindShow, core.KindSeason, core.KindEpisode, core.KindLocal:
				seenImages[row.Item] = true
				imageKeys = append(imageKeys, row.Item)
			}
		}
		if row.Item != 0 && !row.Item.IsPluginKey() && !seenTitles[row.Item] &&
			(seenImages[row.Item] || s.surface == "m3u" && (row.EpisodeTitle == "" || row.Season == 0 || row.Episode == 0)) {
			seenTitles[row.Item] = true
			titleKeys = append(titleKeys, row.Item)
		}
		airings = append(airings, row)
	}

	var titles map[core.RatingKey]core.Title
	if s.app.catalog != nil && len(titleKeys) > 0 {
		titles, err = s.app.catalog.CachedGetMany(ctx, titleKeys)
		if err != nil {
			return nil, nil, err
		}
	}

	var images map[core.RatingKey][]frontend.Image
	if len(imageKeys) > 0 {
		artCtx := frontend.WithArtworkRows(frontend.WithExportTitlesOnly(frontend.WithoutArtworkMetadata(ctx)))
		memo := frontend.ArtworkRowsFrom(artCtx)
		available := imageKeys[:0]
		for _, key := range imageKeys {
			if title, ok := titles[key]; ok {
				memo.Put(title)
				available = append(available, key)
			} else if key.IsPluginKey() {
				available = append(available, key)
			}
		}
		if len(available) > 0 {
			images, err = s.guideArtwork.ItemArtworkPage(artCtx, viewer, device, available)
			if err != nil {
				return nil, nil, err
			}
		}
	}

	for i := range airings {
		p := &airings[i]
		if t, ok := titles[p.Item]; ok && s.surface == "m3u" {
			if p.EpisodeTitle == "" && t.Type == core.TypeEpisode {
				p.EpisodeTitle = t.Title
			}
			if p.Season == 0 {
				p.Season = t.Season
			}
			if p.Episode == 0 {
				p.Episode = t.Episode
			}
		}
		if useItemImage[i] {
			p.Images = images[p.Item]
		}
	}
	return channelRows, airings, nil
}
