package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/livetv"
)

const maxLiveProgrammes = 10000

var errLiveQuery = frontend.ErrLiveGuideQuery

type surfaceLiveTV struct {
	app              *App
	surface          string // the app this lineup is for; the owner's per-app visibility applies
	channelArtwork   func(*core.Viewer, livetv.Channel) frontend.Image
	programmeArtwork func(*core.Viewer, livetv.Programme) []frontend.Image
	artwork          frontend.Artwork
	guideArtwork     frontend.ItemArtworkPage
}

func (s surfaceLiveTV) withApp(ctx context.Context) context.Context {
	if s.surface == "" {
		return ctx
	}
	return core.WithLiveApp(ctx, s.surface)
}

func (s surfaceLiveTV) appsOffered() bool {
	return s.app != nil && s.app.livetv != nil && s.app.cfg.Read().LiveTV.AppsOffered()
}

func (s surfaceLiveTV) Enabled() bool {
	return s.appsOffered() && s.app.livetv.Enabled()
}

func (s surfaceLiveTV) LiveGuideWindowAvailable() bool {
	return s.appsOffered()
}

func (s surfaceLiveTV) host() frontend.LiveTV {
	if !s.appsOffered() {
		return nil
	}
	return s.app.livetv.Frontend()
}

func (s surfaceLiveTV) viewer(ctx context.Context, v *core.Viewer) (*core.User, error) {
	if !s.appsOffered() {
		return nil, core.ErrNotAvailable
	}
	if v == nil || v.ID <= 0 {
		return nil, core.ErrUnauthorized
	}
	viewer, err := s.app.users.ActiveUser(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	return s.app.safety.UserPolicy(viewer), nil
}

func (s surfaceLiveTV) liveChannel(ctx context.Context, viewer *core.Viewer, c livetv.Channel) (frontend.LiveChannel, error) {
	if c.PINLocked {
		return frontend.LiveChannel{PINRequired: true, ID: c.ID, Number: c.Number, Name: c.Name, Kind: c.Kind}, nil
	}
	groups, err := s.app.livetv.ChannelGroups(ctx, c.SourceID, c.Group, c.ID)
	if err != nil {
		return frontend.LiveChannel{}, err
	}
	result := frontend.LiveChannel{ArchiveDays: c.ArchiveDays(), ID: c.ID, Number: c.Number, Name: c.Name, Kind: c.Kind, Rating: c.Rating, Favorite: c.Favorite, Group: c.Group, Groups: groups}
	if s.channelArtwork != nil {
		if image := s.channelArtwork(viewer, c); image.Path != "" {
			result.Images = []frontend.Image{image}
		}
	}
	return result, nil
}

func (s surfaceLiveTV) Channels(ctx context.Context, v *core.Viewer) ([]frontend.LiveChannel, error) {
	if !s.appsOffered() {
		return nil, nil
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return nil, err
	}
	return s.channels(ctx, viewer, nil)
}

func (s surfaceLiveTV) ReadChannelSelection(ctx context.Context, v *core.Viewer, ids []string) ([]frontend.LiveChannel, error) {
	if !s.appsOffered() {
		return nil, nil
	}
	if v == nil || v.ID <= 0 {
		return nil, core.ErrUnauthorized
	}
	viewer, err := s.app.users.PolicyUser(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	return s.channels(ctx, s.app.safety.UserPolicy(viewer), ids)
}

func (s surfaceLiveTV) ChannelSelectionRevision(ctx context.Context) (frontend.LiveChannelRevision, error) {
	var rev frontend.LiveChannelRevision
	err := s.app.db.QueryRowContext(ctx, `SELECT v.generation, c.generation
		FROM viewer_policy_epoch v CROSS JOIN livetv_channel_epoch c WHERE v.id=1 AND c.id=1`).Scan(&rev.Policy, &rev.Lineup)
	rev.Hidden = !s.appsOffered()
	return rev, err
}

func (s surfaceLiveTV) channels(ctx context.Context, viewer *core.Viewer, ids []string) ([]frontend.LiveChannel, error) {
	ctx = s.withApp(ctx)
	if s.app.livetv == nil {
		return nil, core.ErrNotAvailable
	}
	ctx = s.app.livetv.WithOwnerGroupIndex(ctx)
	var channels []livetv.Channel
	var err error
	if s.surface == "vela" {
		channels, err = s.app.livetv.VelaChannels(ctx, viewer, ids)
	} else if ids == nil {
		channels, err = s.app.livetv.AllowedChannels(ctx, viewer)
	} else {
		channels, err = s.app.livetv.AllowedChannelsForIDs(ctx, viewer, ids)
	}
	if err == nil {
		s.app.livetv.NoteClientActivity()
	}
	if err != nil {
		return nil, err
	}
	var lastPlayed map[string]time.Time
	if s.surface == "jellyfin" || s.surface == "emby" {
		lastPlayed = s.app.livetv.ChannelLastPlayed(viewer)
	}
	out := make([]frontend.LiveChannel, 0, len(channels))
	for _, c := range channels {
		row, err := s.liveChannel(ctx, viewer, c)
		if err != nil {
			return nil, err
		}
		row.LastPlayed = lastPlayed[row.ID]
		out = append(out, row)
	}
	if ids == nil && (s.surface == "m3u" || s.surface == "xtream") {
		if err := s.app.livetv.OrderIPTVChannels(ctx, out, channels); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s surfaceLiveTV) Groups(ctx context.Context, u *frontend.User) ([]frontend.LiveGroup, error) {
	h, ok := s.host().(frontend.LiveTVGroups)
	if !ok {
		return []frontend.LiveGroup{}, nil
	}
	ctx = s.withApp(ctx)
	viewer, err := s.viewer(ctx, u)
	if err != nil {
		return nil, err
	}
	return h.Groups(ctx, viewer)
}

func (s surfaceLiveTV) GroupChannels(ctx context.Context, u *frontend.User, id string) ([]frontend.LiveTVChannel, error) {
	ctx = s.withApp(ctx)
	viewer, err := s.viewer(ctx, u)
	if err != nil {
		return nil, err
	}
	if h, ok := s.host().(frontend.LiveTVGroups); ok {
		return h.GroupChannels(ctx, viewer, id)
	}
	return nil, core.ErrNotFound
}

func (s surfaceLiveTV) SearchLiveTV(ctx context.Context, v *core.Viewer, query string, limit int) (frontend.LiveSearchResults, error) {
	ctx = s.withApp(ctx)
	viewer, err := s.viewer(ctx, v)
	if err != nil && !errors.Is(err, core.ErrNotAvailable) {
		return frontend.LiveSearchResults{}, err
	}
	if err == nil {
		if h, ok := s.host().(frontend.LiveTVSearch); ok {
			return h.SearchLiveTV(ctx, viewer, query, limit)
		}
	}
	return frontend.LiveSearchResults{Channels: []frontend.LiveTVChannel{}, Programmes: []frontend.LiveTVProgramme{}}, nil
}

func (s surfaceLiveTV) Guide(ctx context.Context, v *core.Viewer, q frontend.LiveGuideQuery) ([]frontend.LiveProgramme, error) {
	page, err := s.guidePage(ctx, v, frontend.LiveGuidePageQuery{LiveGuideQuery: q}, false)
	return page.Items, err
}

func (s surfaceLiveTV) GuidePage(ctx context.Context, v *core.Viewer, pageQuery frontend.LiveGuidePageQuery) (frontend.LiveGuidePage, error) {
	return s.guidePage(ctx, v, pageQuery, true)
}

func (s surfaceLiveTV) guidePage(ctx context.Context, v *core.Viewer, pageQuery frontend.LiveGuidePageQuery, paged bool) (frontend.LiveGuidePage, error) {
	q := pageQuery.LiveGuideQuery
	ctx = s.withApp(ctx)
	if !q.Until.After(q.From) || q.Until.Sub(q.From) > frontend.MaxLiveGuideSpan || q.Limit < 0 || q.Limit > maxLiveProgrammes || pageQuery.Offset < 0 || (q.PerChannelLimit && (paged || len(q.Channels) == 0 || len(q.Channels) > frontend.MaxLiveGuideExportChannels || q.Limit == 0)) {
		return frontend.LiveGuidePage{}, errLiveQuery
	}
	if len(q.Channels) > 1 {
		seen := make(map[string]bool, len(q.Channels))
		q.Channels = slices.DeleteFunc(slices.Clone(q.Channels), func(id string) bool {
			duplicate := seen[id]
			seen[id] = true
			return duplicate
		})
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.LiveGuidePage{}, err
	}
	if s.app.livetv == nil {
		return frontend.LiveGuidePage{}, core.ErrNotAvailable
	}
	s.app.livetv.NoteClientActivity()
	finishEPG := frontend.MeasureSearch(ctx, "epg")
	var permitted []livetv.Channel
	if paged {
		if len(q.Channels) == 0 {
			q.Channels = nil
		}
		permitted, err = s.app.livetv.AllowedGuideChannels(ctx, viewer, q.Channels)
	} else if len(q.Channels) > 0 {
		permitted, err = s.app.livetv.AllowedChannelsForIDs(ctx, viewer, q.Channels)
	} else {
		permitted, err = s.app.livetv.AllowedChannels(ctx, viewer)
	}
	if err != nil {
		finishEPG()
		return frontend.LiveGuidePage{}, err
	}
	allowed := make(map[string]livetv.Channel, len(permitted))
	for _, c := range permitted {
		allowed[c.ID] = c
	}
	limit := q.Limit
	if limit == 0 {
		limit = maxLiveProgrammes
	}
	if !paged {
		var programmes []livetv.Programme
		if len(q.Channels) > 0 {
			programmes, err = s.app.livetv.GuideForChannels(ctx, viewer, q.From, q.Until, q.Channels)
		} else {
			programmes, err = s.app.livetv.Guide(ctx, viewer, q.From, q.Until)
		}
		finishEPG()
		if err != nil {
			return frontend.LiveGuidePage{}, err
		}
		items := make([]frontend.LiveProgramme, 0, min(len(programmes), limit))
		imageCache := make(map[core.RatingKey][]frontend.Image)
		channelCounts := make(map[string]int)
		for _, p := range programmes {
			c, ok := allowed[p.ChannelID]
			if !ok || (q.PerChannelLimit && channelCounts[p.ChannelID] >= limit) {
				continue
			}
			items = append(items, s.liveProgramme(ctx, viewer, q.Device, p, c.ArchiveDays(), imageCache, q.SkipImages, nil))
			if q.PerChannelLimit {
				channelCounts[p.ChannelID]++
			} else if len(items) == limit {
				break
			}
		}
		return frontend.LiveGuidePage{Items: items}, nil
	}
	defer finishEPG()

	fingerprint := sha256.New()
	encoder := json.NewEncoder(fingerprint)
	filter := pageQuery.Filter
	stopAtLimit := pageQuery.StopAtLimit && !pageQuery.CountOnly && pageQuery.Snapshot == ""
	if !stopAtLimit {
		if err := encoder.Encode([]any{q.From.UTC(), q.Until.UTC(), q.Channels, filter}); err != nil {
			return frontend.LiveGuidePage{}, err
		}
	}
	pageFull := errors.New("live guide page is full")
	type guideSelection struct {
		programme livetv.Programme
		facts     frontend.LiveProgramme
	}
	var selected []guideSelection
	total := 0
	genreFilters := filter.HasGenreFilters()
	const filterBatch = 256
	var candidates []livetv.Programme
	match := func(p livetv.Programme, title core.Title) error {
		c := allowed[p.ChannelID]
		item := rawLiveProgramme(p, c.ArchiveDays())
		enrichLiveProgramme(&item, title)
		if !filter.MatchesGenres(item.Genres) || !filter.MatchesCategories(item) {
			return nil
		}
		if !stopAtLimit {
			if err := fingerprintLiveProgramme(encoder, item, p); err != nil {
				return err
			}
		}
		index := total
		total++
		if !pageQuery.CountOnly && index >= pageQuery.Offset && len(selected) < limit {
			selected = append(selected, guideSelection{p, item})
			if stopAtLimit && len(selected) == limit {
				return pageFull
			}
		}
		return nil
	}
	flush := func() error {
		var keys []core.RatingKey
		for _, p := range candidates {
			if p.Item.Key != 0 {
				keys = append(keys, p.Item.Key)
			}
		}
		var titles map[core.RatingKey]core.Title
		if len(keys) > 0 {
			var err error
			titles, err = s.app.catalog.CachedGetMany(ctx, keys)
			if err != nil {
				return err
			}
		}
		for _, p := range candidates {
			if err := match(p, titles[p.Item.Key]); err != nil {
				return err
			}
		}
		candidates = candidates[:0]
		return nil
	}
	partialVirtual := s.surface == "jellyfin" || s.surface == "emby"
	err = s.app.livetv.ScanGuide(ctx, viewer, permitted, q.From, q.Until, filter.MinStart, partialVirtual, func(p livetv.Programme) error {
		if !filter.MatchesDates(p.Start, p.End) {
			return nil
		}
		if !genreFilters || s.app.catalog == nil {
			return match(p, core.Title{})
		}
		candidates = append(candidates, p)
		if len(candidates) == filterBatch {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	if err != nil && err != pageFull {
		return frontend.LiveGuidePage{}, err
	}
	var snapshot string
	if !stopAtLimit {
		snapshot = hex.EncodeToString(fingerprint.Sum(nil))
	}
	if pageQuery.Snapshot != "" && pageQuery.Snapshot != snapshot {
		return frontend.LiveGuidePage{}, frontend.ErrLiveGuideStale
	}
	out := make([]frontend.LiveProgramme, 0, len(selected))
	names := make(map[string]frontend.LiveChannel)
	imageCache := make(map[core.RatingKey][]frontend.Image)
	for _, row := range selected {
		p := row.programme
		c := allowed[p.ChannelID]
		var facts *frontend.LiveProgramme
		if genreFilters {
			facts = &row.facts
		}
		out = append(out, s.liveProgramme(ctx, viewer, q.Device, p, c.ArchiveDays(), imageCache, q.SkipImages, facts))
		names[c.ID] = frontend.LiveChannel{ID: c.ID, Name: c.Name, Number: c.Number, Favorite: c.Favorite}
	}
	if stopAtLimit {
		return frontend.LiveGuidePage{Items: out, Channels: names, Total: total}, nil
	}
	return frontend.LiveGuidePage{Items: out, Snapshot: snapshot, Total: total, More: !pageQuery.CountOnly && len(out) < total-pageQuery.Offset, Channels: names}, nil
}

func rawLiveProgramme(p livetv.Programme, archiveDays int) frontend.LiveProgramme {
	return frontend.LiveProgramme{ArchiveDays: archiveDays, ID: p.ID, ChannelID: p.ChannelID, Start: p.Start, End: p.End, Item: p.Item.Key, MediaType: p.Item.MediaType, Title: p.Item.Title, Summary: p.Item.Summary, Rating: p.Item.Rating, ShowTitle: p.Item.ShowTitle, EpisodeTitle: p.Item.EpisodeTitle, Season: p.Item.Season, Episode: p.Item.Episode, Live: p.Item.Live, Premiere: p.Item.Premiere, Genres: p.Item.Genres}
}

func fingerprintLiveProgramme(encoder *json.Encoder, item frontend.LiveProgramme, p livetv.Programme) error {
	item.Start, item.End = item.Start.UTC(), item.End.UTC()
	item.Images = nil
	return encoder.Encode([]any{item, p.Item.Thumb, p.Item.Art})
}

func enrichLiveProgramme(item *frontend.LiveProgramme, title core.Title) {
	if item.MediaType == "" {
		switch title.Type {
		case core.TypeMovie:
			item.MediaType = "movie"
		case core.TypeEpisode:
			item.MediaType = "episode"
		}
	}
	if item.ShowTitle == "" {
		item.ShowTitle = title.ShowTitle
	}
	if item.EpisodeTitle == "" && title.Type == core.TypeEpisode {
		item.EpisodeTitle = title.Title
	}
	if item.Season == 0 {
		item.Season = title.Season
	}
	if item.Episode == 0 {
		item.Episode = title.Episode
	}
	if len(item.Genres) == 0 {
		item.Genres = title.Genres
	}
}

func (s surfaceLiveTV) liveProgramme(ctx context.Context, viewer *core.Viewer, device frontend.Device, p livetv.Programme, archiveDays int, imageCache map[core.RatingKey][]frontend.Image, skipImages bool, facts *frontend.LiveProgramme) frontend.LiveProgramme {
	imagesEnabled := !skipImages
	item := rawLiveProgramme(p, archiveDays)
	if facts != nil {
		item = *facts
	}
	if imagesEnabled && s.programmeArtwork != nil {
		item.Images = s.programmeArtwork(viewer, p)
	}
	if p.Item.Key != 0 && s.app.catalog != nil {
		if facts == nil {
			if title, e := s.app.catalog.Get(ctx, p.Item.Key); e == nil {
				enrichLiveProgramme(&item, *title)
			}
		}
		if imagesEnabled && s.artwork != nil && len(item.Images) == 0 {
			images, found := imageCache[p.Item.Key]
			if !found {
				var complete bool
				images, complete, _ = s.artwork.List(ctx, frontend.ArtworkRequest{Viewer: viewer, Device: device, Item: p.Item.Key})
				if !complete {
					images = nil
				}
				imageCache[p.Item.Key] = images
			}
			item.Images = images
		}
	}
	return item
}

func (s surfaceLiveTV) GuideWindowBatch(ctx context.Context, v *core.Viewer, q frontend.LiveGuideWindowQuery) (frontend.LiveGuideWindow, error) {
	ctx = s.withApp(ctx)
	maxWindow := time.Duration(frontend.MaxLiveGuideWindowMinutes) * time.Minute
	if !q.Until.After(q.From) || q.Until.Sub(q.From) > maxWindow || len(q.Channels) == 0 || len(q.Channels) > frontend.MaxLiveGuideWindowChannels {
		return frontend.LiveGuideWindow{}, errLiveQuery
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.LiveGuideWindow{}, err
	}
	if s.app == nil || s.app.livetv == nil {
		return frontend.LiveGuideWindow{}, core.ErrNotAvailable
	}
	s.app.livetv.NoteClientActivity()
	finishEPG := frontend.MeasureSearch(ctx, "epg")
	window, err := s.app.livetv.GuideWindowForChannels(ctx, viewer, q.From, q.Until, q.Channels)
	finishEPG()
	if err != nil {
		return frontend.LiveGuideWindow{}, err
	}

	var cachedTitles map[core.RatingKey]core.Title
	if s.app.catalog != nil {
		seenKeys := make(map[core.RatingKey]bool)
		var keys []core.RatingKey
		for _, ch := range window.Channels {
			for _, p := range ch.Programmes {
				if p.Item.Key != 0 && !seenKeys[p.Item.Key] {
					seenKeys[p.Item.Key] = true
					keys = append(keys, p.Item.Key)
				}
			}
		}
		if len(keys) > 0 {
			cachedTitles = make(map[core.RatingKey]core.Title, len(keys))
			for start := 0; start < len(keys); start += 400 {
				batch := keys[start:min(start+400, len(keys))]
				found, e := s.app.catalog.CachedGetMany(ctx, batch)
				if e != nil {
					return frontend.LiveGuideWindow{}, e
				}
				for k, t := range found {
					cachedTitles[k] = t
				}
			}
		}
	}

	fingerprint := sha256.New()
	encoder := json.NewEncoder(fingerprint)
	if err := encoder.Encode([]any{q.From.UTC(), q.Until.UTC()}); err != nil {
		return frontend.LiveGuideWindow{}, err
	}

	imageCache := make(map[core.RatingKey][]frontend.Image)
	var imageKeys []core.RatingKey
	rows := make([]frontend.LiveGuideWindowChannel, len(window.Channels))
	for i, ch := range window.Channels {
		if err := encoder.Encode([]any{ch.ChannelID, ch.State}); err != nil {
			return frontend.LiveGuideWindow{}, err
		}
		items := make([]frontend.LiveProgramme, len(ch.Programmes))
		for j, p := range ch.Programmes {
			item := rawLiveProgramme(p, ch.ArchiveDays)
			if s.programmeArtwork != nil {
				item.Images = s.programmeArtwork(viewer, p)
			}
			if p.Item.Key != 0 && s.app.catalog != nil {
				title, hasTitle := cachedTitles[p.Item.Key]
				if hasTitle {
					enrichLiveProgramme(&item, title)
				}
				if s.guideArtwork != nil && len(item.Images) == 0 {
					if _, seen := imageCache[item.Item]; !seen {
						imageCache[item.Item] = nil
						imageKeys = append(imageKeys, item.Item)
					}
				} else if s.artwork != nil && len(item.Images) == 0 {
					images, found := imageCache[p.Item.Key]
					if !found {
						artCtx := ctx
						if hasTitle {
							artCtx = frontend.WithArtworkTitle(ctx, &title)
						}
						var complete bool
						images, complete, _ = s.artwork.List(artCtx, frontend.ArtworkRequest{Viewer: viewer, Device: q.Device, Item: p.Item.Key})
						if !complete {
							images = nil
						}
						imageCache[p.Item.Key] = images
					}
					item.Images = images
				}
			}
			if err := fingerprintLiveProgramme(encoder, item, p); err != nil {
				return frontend.LiveGuideWindow{}, err
			}
			items[j] = item
		}
		rows[i] = frontend.LiveGuideWindowChannel{ArchiveDays: ch.ArchiveDays,
			ChannelID:  ch.ChannelID,
			State:      ch.State,
			Programmes: items,
		}
	}

	if len(imageKeys) > 0 {
		artCtx := frontend.WithArtworkRows(ctx)
		memo := frontend.ArtworkRowsFrom(artCtx)
		for _, key := range imageKeys {
			if title, ok := cachedTitles[key]; ok {
				memo.Put(title)
			}
		}
		// Artwork is optional. An unavailable artwork page must not delay or
		// fail the guide, and does not trigger individual title lookups.
		finishArtwork := frontend.MeasureSearch(ctx, "artwork")
		images, _ := s.guideArtwork.ItemArtworkPage(artCtx, viewer, q.Device, imageKeys)
		finishArtwork()
		for _, ch := range rows {
			for j := range ch.Programmes {
				item := &ch.Programmes[j]
				if len(item.Images) == 0 {
					item.Images = images[item.Item]
				}
			}
		}
	}
	return frontend.LiveGuideWindow{
		From:       window.From,
		Until:      window.Until,
		Revision:   hex.EncodeToString(fingerprint.Sum(nil)),
		ValidUntil: window.ValidUntil,
		Channels:   rows,
	}, nil
}

func normalizeLiveGUID(raw string, kind ids.Kind) (string, error) {
	n, err := ids.ParseGUID(kind, raw)
	if err != nil {
		return "", core.ErrNotFound
	}
	return ids.GUID(kind, n)
}

func (s surfaceLiveTV) ResolveGuideChannelGUIDs(ctx context.Context, v *core.Viewer, guids []string) ([]string, error) {
	ctx = s.withApp(ctx)
	if _, err := s.viewer(ctx, v); err != nil {
		return nil, err
	}
	// Resolve identities in one lineup pass. GuidePage checks viewer access
	// for the guide window. Tune authorization checks the current airing,
	// which can lack cached title facts even when the guide has allowed rows.
	channels, err := s.app.livetv.Channels(ctx)
	if err != nil {
		return nil, err
	}
	byGUID := make(map[string]string, len(channels))
	for _, ch := range channels {
		if !ch.Enabled {
			continue
		}
		guid, err := ids.StringGUID(ids.Channel, ch.ID)
		if err != nil {
			continue
		}
		if _, exists := byGUID[guid]; exists {
			byGUID[guid] = "" // An ambiguous GUID cannot select a channel.
		} else {
			byGUID[guid] = ch.ID
		}
	}
	var resolved []string
	for _, guid := range guids {
		normalized, err := normalizeLiveGUID(guid, ids.Channel)
		if err != nil {
			continue
		}
		if id := byGUID[normalized]; id != "" {
			resolved = append(resolved, id)
			delete(byGUID, normalized)
		}
	}
	return resolved, nil
}

func (s surfaceLiveTV) ResolveChannelGUID(ctx context.Context, v *core.Viewer, guid string) (frontend.LiveChannel, error) {
	ctx = s.withApp(ctx)
	normalized, err := normalizeLiveGUID(guid, ids.Channel)
	if err != nil {
		return frontend.LiveChannel{}, err
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.LiveChannel{}, err
	}
	if s.app.livetv == nil {
		return frontend.LiveChannel{}, core.ErrNotAvailable
	}
	ctx = s.app.livetv.WithOwnerGroupIndex(ctx)
	channels, err := s.app.livetv.Channels(ctx)
	if err != nil {
		return frontend.LiveChannel{}, err
	}
	var matched []livetv.Channel
	for _, c := range channels {
		if !c.Enabled {
			continue
		}
		id, _ := ids.StringGUID(ids.Channel, c.ID)
		if strings.EqualFold(id, normalized) {
			matched = append(matched, c)
		}
	}
	var cached func(context.Context, core.RatingKey) (*core.Title, error)
	if s.app.catalog != nil {
		cached = s.app.catalog.CachedGet
	}
	var found *frontend.LiveChannel
	for _, c := range matched {
		if err := s.app.livetv.AllowedChannelCached(ctx, viewer, c.ID, cached); err != nil {
			if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnauthorized) {
				continue
			}
			return frontend.LiveChannel{}, err
		}
		if found != nil {
			return frontend.LiveChannel{}, core.ErrUnauthorized
		}
		row, err := s.liveChannel(ctx, viewer, c)
		if err != nil {
			return frontend.LiveChannel{}, err
		}
		found = &row
	}
	if found == nil {
		return frontend.LiveChannel{}, core.ErrNotFound
	}
	return *found, nil
}

func (s surfaceLiveTV) ResolveProgrammeGUID(ctx context.Context, v *core.Viewer, guid string, q frontend.LiveGuideQuery) (frontend.LiveProgramme, error) {
	normalized, err := normalizeLiveGUID(guid, ids.Programme)
	if err != nil {
		return frontend.LiveProgramme{}, err
	}
	ctx = s.withApp(ctx)
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.LiveProgramme{}, err
	}
	if !q.Until.After(q.From) {
		return frontend.LiveProgramme{}, errLiveQuery
	}
	s.app.livetv.NoteClientActivity()
	p, err := s.app.livetv.ProgrammeByGUID(ctx, viewer, normalized, q.From, q.Until, q.Channels)
	if err != nil {
		return frontend.LiveProgramme{}, err
	}
	channel, err := s.app.livetv.Channel(ctx, p.ChannelID)
	if err != nil {
		return frontend.LiveProgramme{}, err
	}
	return s.liveProgramme(ctx, viewer, q.Device, p, channel.ArchiveDays(), make(map[core.RatingKey][]frontend.Image), q.SkipImages, nil), nil
}

func (s surfaceLiveTV) VisibleTo(ctx context.Context, u *frontend.User) bool {
	if !s.appsOffered() {
		return false
	}
	visible, _ := s.app.livetv.AppAvailability(s.withApp(ctx), u)
	return visible
}
func (s surfaceLiveTV) ServeXMLTV(w http.ResponseWriter, r *http.Request, u *frontend.User) {
	if h := s.host(); h != nil {
		if s.surface != "" {
			r = r.WithContext(s.withApp(r.Context()))
		}
		h.ServeXMLTV(w, r, u)
	}
}
func (s surfaceLiveTV) Stop(ctx context.Context, id string, u *frontend.User) error {
	h := s.host()
	if h == nil {
		return core.ErrNotAvailable
	}
	return h.Stop(ctx, id, u)
}
func (s surfaceLiveTV) ServeDASHPart(w http.ResponseWriter, r *http.Request, id string, u *frontend.User, rep, n int, init bool) {
	if h := s.host(); h != nil {
		h.ServeDASHPart(w, r, id, u, rep, n, init)
	}
}
func (s surfaceLiveTV) ServePlaylist(w http.ResponseWriter, r *http.Request, id string, u *frontend.User) {
	if h := s.host(); h != nil {
		h.ServePlaylist(w, r.WithContext(s.withApp(r.Context())), id, u)
	}
}
func (s surfaceLiveTV) ServeRelaySegment(w http.ResponseWriter, r *http.Request, id string, n int, u *frontend.User) {
	if h := s.host(); h != nil {
		h.ServeRelaySegment(w, r.WithContext(s.withApp(r.Context())), id, n, u)
	}
}
func (s surfaceLiveTV) ServeResource(w http.ResponseWriter, r *http.Request, id, resource string, u *frontend.User) {
	if h := s.host(); h != nil {
		h.ServeResource(w, r, id, resource, u)
	}
}
func (s surfaceLiveTV) AllowedChannels(ctx context.Context, u *frontend.User) ([]frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return nil, core.ErrNotAvailable
	}
	return h.AllowedChannels(s.withApp(ctx), u)
}
func (s surfaceLiveTV) AllowedChannel(ctx context.Context, u *frontend.User, id string) (frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return frontend.LiveTVChannel{}, core.ErrNotAvailable
	}
	return h.AllowedChannel(s.withApp(ctx), u, id)
}
func (s surfaceLiveTV) Channel(ctx context.Context, id string) (frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return frontend.LiveTVChannel{}, core.ErrNotAvailable
	}
	return h.Channel(ctx, id)
}
func (s surfaceLiveTV) ChannelForViewer(ctx context.Context, u *frontend.User, id string) (frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return frontend.LiveTVChannel{}, core.ErrNotAvailable
	}
	return h.ChannelForViewer(ctx, u, id)
}
func (s surfaceLiveTV) AllChannels(ctx context.Context) ([]frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return nil, core.ErrNotAvailable
	}
	return h.AllChannels(ctx)
}
func (s surfaceLiveTV) PermittedChannels(ctx context.Context, u *frontend.User, ids []string) (map[string]frontend.LiveTVChannel, error) {
	h := s.host()
	if h == nil {
		return nil, core.ErrNotAvailable
	}
	return h.PermittedChannels(s.withApp(ctx), u, ids)
}

func (s surfaceLiveTV) ChannelPermitted(ctx context.Context, u *frontend.User, id string) (bool, error) {
	h := s.host()
	if h == nil {
		return false, core.ErrNotAvailable
	}
	return h.ChannelPermitted(s.withApp(ctx), u, id)
}
func (s surfaceLiveTV) LineupChangedFor(u *frontend.User) time.Time {
	if h := s.host(); h != nil {
		return h.LineupChangedFor(u)
	}
	return time.Time{}
}
func (s surfaceLiveTV) GuideForChannels(ctx context.Context, u *frontend.User, from, until time.Time, channelIDs []string) ([]frontend.LiveTVProgramme, error) {
	h := s.host()
	if h == nil {
		return nil, core.ErrNotAvailable
	}
	return h.GuideForChannels(s.withApp(ctx), u, from, until, channelIDs)
}
func (s surfaceLiveTV) GuideWindow(ctx context.Context, u *frontend.User, from, until time.Time) ([]frontend.LiveTVProgramme, error) {
	h := s.host()
	if h == nil {
		return nil, core.ErrNotAvailable
	}
	return h.GuideWindow(s.withApp(ctx), u, from, until)
}
func (s surfaceLiveTV) GuideChannelLogos(ctx context.Context, channels []frontend.LiveTVChannel) map[string]string {
	if h := s.host(); h != nil {
		return h.GuideChannelLogos(ctx, channels)
	}
	return nil
}

func (s surfaceLiveTV) GuideChannelLogo(ctx context.Context, c frontend.LiveTVChannel) string {
	if h := s.host(); h != nil {
		return h.GuideChannelLogo(ctx, c)
	}
	return ""
}

func (s surfaceLiveTV) ChannelLogoContext(ctx context.Context, c frontend.LiveTVChannel, rawURL string, guide bool) context.Context {
	if h, ok := s.host().(frontend.LiveTVLogoContext); ok {
		return h.ChannelLogoContext(ctx, c, rawURL, guide)
	}
	return ctx
}
func (s surfaceLiveTV) TuneWithSession(ctx context.Context, u *frontend.User, id string, caps frontend.ClientCaps, sessionID string) (frontend.LiveTVSessionInfo, error) {
	h := s.host()
	if h == nil {
		return frontend.LiveTVSessionInfo{}, core.ErrNotAvailable
	}
	return h.TuneWithSession(s.withApp(ctx), u, id, liveTVClientCaps(caps), sessionID)
}
func (s surfaceLiveTV) Sessions(ctx context.Context, u *frontend.User) []frontend.LiveTVSessionInfo {
	if h := s.host(); h != nil {
		return h.Sessions(ctx, u)
	}
	return nil
}
func (s surfaceLiveTV) Session(ctx context.Context, id string, u *frontend.User) (frontend.LiveTVSessionInfo, error) {
	h := s.host()
	if h == nil {
		return frontend.LiveTVSessionInfo{}, core.ErrNotAvailable
	}
	return h.Session(ctx, id, u)
}
func (s surfaceLiveTV) ServeDASH(w http.ResponseWriter, r *http.Request, id string, u *frontend.User) error {
	h := s.host()
	if h == nil {
		return core.ErrNotAvailable
	}
	return h.ServeDASH(w, r, id, u)
}
func (s surfaceLiveTV) ServeHTTP(w http.ResponseWriter, r *http.Request, id string, u *frontend.User) error {
	h := s.host()
	if h == nil {
		return core.ErrNotAvailable
	}
	return h.ServeHTTP(w, r, id, u)
}
func (s surfaceLiveTV) ViewingSessions() []*frontend.PlaySession {
	if h := s.host(); h != nil {
		return h.ViewingSessions()
	}
	return nil
}
func (s surfaceLiveTV) NoteClientActivity() {
	if h := s.host(); h != nil {
		h.NoteClientActivity()
	}
}
func (s surfaceLiveTV) AuthenticateMediaGrant(r *http.Request, active func(context.Context, int64) *frontend.User) (*frontend.User, bool) {
	if h := s.host(); h != nil {
		return h.AuthenticateMediaGrant(r, active)
	}
	return nil, false
}
func (s surfaceLiveTV) LogoKey() []byte {
	if s.app != nil && s.app.cfg != nil {
		return s.app.cfg.DerivedKey("ether-live-logo-v1")
	}
	return nil
}

var (
	_ frontend.LiveTV                   = surfaceLiveTV{}
	_ frontend.LiveTVGroups             = surfaceLiveTV{}
	_ frontend.LiveTVSearch             = surfaceLiveTV{}
	_ frontend.LiveGuidePager           = surfaceLiveTV{}
	_ frontend.LiveGuideChannelResolver = surfaceLiveTV{}
	_ frontend.LiveGuideWindowReader    = surfaceLiveTV{}
)

func (s surfaceLiveTV) FilterDiscovery(ctx context.Context, u *frontend.User, ps []frontend.LiveTVProgramme) ([]frontend.LiveTVProgramme, []frontend.LiveTVChannel, error) {
	viewer, err := s.viewer(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	if h, ok := s.host().(frontend.LiveTVDiscoveryPolicy); ok {
		return h.FilterDiscovery(s.withApp(ctx), viewer, ps)
	}
	return nil, nil, frontend.ErrNotAvailable
}

func (s surfaceLiveTV) RecordCatchUpPlaybackFailure(ctx context.Context, viewer *frontend.Viewer, caps frontend.ClientCaps, title string, err error) {
	if s.app != nil && s.app.livetv != nil {
		s.app.livetv.RecordCatchUpPlaybackFailure(ctx, viewer, caps, title, err)
	}
}

func (s surfaceLiveTV) StartCatchUp(ctx context.Context, v *frontend.User, req frontend.CatchUpRequest, caps frontend.ClientCaps, sessionID string) (frontend.CatchUpInfo, error) {
	if !s.Enabled() {
		s.RecordCatchUpPlaybackFailure(ctx, v, caps, "", core.ErrNotAvailable)
		return frontend.CatchUpInfo{}, core.ErrNotAvailable
	}
	if sessionID == "" {
		sessionID = caps.ClientID
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		s.RecordCatchUpPlaybackFailure(ctx, v, caps, "", err)
		return frontend.CatchUpInfo{}, err
	}
	return s.app.livetv.StartCatchUp(s.withApp(ctx), viewer, req, liveTVClientCaps(caps), sessionID)
}

func (s surfaceLiveTV) SeekCatchUp(ctx context.Context, v *frontend.User, id string, at time.Duration) (frontend.CatchUpInfo, error) {
	if !s.Enabled() {
		return frontend.CatchUpInfo{}, core.ErrNotAvailable
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.CatchUpInfo{}, err
	}
	return s.app.livetv.SeekCatchUp(s.withApp(ctx), viewer, id, at)
}

func (s surfaceLiveTV) TouchLiveSession(ctx context.Context, v *frontend.User, id string) error {
	if !s.Enabled() {
		return core.ErrNotAvailable
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return err
	}
	return s.app.livetv.TouchLiveSession(s.withApp(ctx), viewer, id)
}

func (s surfaceLiveTV) CatchUpLiveWindow(ctx context.Context, id string) (frontend.LiveWindow, error) {
	if !s.Enabled() {
		return frontend.LiveWindow{}, core.ErrNotAvailable
	}
	return (sessionLive{service: s.app.livetv}).LiveWindow(ctx, id)
}

func (s surfaceLiveTV) ServeCatchUpTS(w http.ResponseWriter, r *http.Request, id string, v *frontend.User) {
	if !s.Enabled() {
		http.NotFound(w, r)
		return
	}
	viewer, err := s.viewer(r.Context(), v)
	if err != nil {
		http.Error(w, "Playback unavailable", http.StatusForbidden)
		return
	}
	s.app.livetv.ServeCatchUpTS(w, r.WithContext(s.withApp(r.Context())), id, viewer)
}

var _ frontend.LiveCatchUp = surfaceLiveTV{}

func (s surfaceLiveTV) LiveCatchUpMaxDays(ctx context.Context, v *frontend.Viewer) (int, error) {
	if !s.appsOffered() {
		return 0, nil
	}
	_, days := s.app.livetv.AppAvailability(s.withApp(ctx), v)
	return days, nil
}

func (s surfaceLiveTV) LiveTimeshiftMinutes(ctx context.Context, id string) int {
	if !s.Enabled() {
		return 0
	}
	return s.app.livetv.LiveTimeshiftMinutes(ctx, id)
}

// ServeLiveSessionMedia keeps a start-over handoff on the scoped Vela media route.
func (s surfaceLiveTV) ServeLiveSessionMedia(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, id, tail string) {
	if !s.Enabled() {
		http.NotFound(w, r)
		return
	}
	viewer, err := s.viewer(r.Context(), v)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	(sessionLive{service: s.app.livetv}).Serve(w, r.WithContext(s.withApp(r.Context())), viewer, id, tail, "")
}

func (s surfaceLiveTV) catchUpLibrary(ctx context.Context, v *frontend.Viewer) (frontend.CatchUpLibrary, *core.User, error) {
	h, ok := s.host().(frontend.CatchUpLibrary)
	if !ok {
		return nil, nil, nil
	}
	viewer, err := s.viewer(ctx, v)
	return h, viewer, err
}

func (s surfaceLiveTV) CatchUpLibraryVisible(ctx context.Context, v *frontend.Viewer) (bool, error) {
	h, viewer, err := s.catchUpLibrary(ctx, v)
	if err != nil || h == nil {
		return false, err
	}
	return h.CatchUpLibraryVisible(s.withApp(ctx), viewer)
}

func (s surfaceLiveTV) CatchUpItems(ctx context.Context, v *frontend.Viewer, q frontend.CatchUpQuery) (frontend.CatchUpPage, error) {
	h, viewer, err := s.catchUpLibrary(ctx, v)
	if err != nil || h == nil {
		return frontend.CatchUpPage{}, err
	}
	page, err := h.CatchUpItems(s.withApp(ctx), viewer, q)
	for j := range page.Items {
		s.catchUpArtwork(viewer, &page.Items[j])
	}
	return page, err
}

func (s surfaceLiveTV) CatchUpItem(ctx context.Context, v *frontend.Viewer, id string) (frontend.CatchUpItem, error) {
	h, viewer, err := s.catchUpLibrary(ctx, v)
	if err != nil {
		return frontend.CatchUpItem{}, err
	}
	if h == nil {
		return frontend.CatchUpItem{}, core.ErrNotFound
	}
	item, err := h.CatchUpItem(s.withApp(ctx), viewer, id)
	if err == nil {
		s.catchUpArtwork(viewer, &item)
	}
	return item, err
}

// catchUpWatchHost is the Live TV host's catch-up watch state. Progress takes
// the server's resume threshold so catch-up follows the same rule as titles.
type catchUpWatchHost interface {
	CatchUpProgress(ctx context.Context, viewer *frontend.Viewer, id string, offset, duration time.Duration, state string, resumeAfter time.Duration) error
	CatchUpSetWatched(ctx context.Context, viewer *frontend.Viewer, id string, watched bool) error
	CatchUpGroupWatch(ctx context.Context, viewer *frontend.Viewer, id string) (frontend.CatchUpWatch, error)
}

func (s surfaceLiveTV) catchUpWatch(ctx context.Context, v *frontend.Viewer) (catchUpWatchHost, *core.User, error) {
	h, ok := s.host().(catchUpWatchHost)
	if !ok {
		return nil, nil, core.ErrNotFound
	}
	viewer, err := s.viewer(ctx, v)
	return h, viewer, err
}

func (s surfaceLiveTV) CatchUpProgress(ctx context.Context, v *frontend.Viewer, id string, offset, duration time.Duration, state string) error {
	h, viewer, err := s.catchUpWatch(ctx, v)
	if err != nil {
		return err
	}
	var resumeAfter time.Duration
	if s.app.state != nil {
		resumeAfter = s.app.state.ResumeAfter()
	}
	return h.CatchUpProgress(s.withApp(ctx), viewer, id, offset, duration, state, resumeAfter)
}

func (s surfaceLiveTV) CatchUpGroupWatch(ctx context.Context, v *frontend.Viewer, id string) (frontend.CatchUpWatch, error) {
	h, viewer, err := s.catchUpWatch(ctx, v)
	if err != nil {
		return frontend.CatchUpWatch{}, err
	}
	return h.CatchUpGroupWatch(s.withApp(ctx), viewer, id)
}

func (s surfaceLiveTV) CatchUpSetWatched(ctx context.Context, v *frontend.Viewer, id string, watched bool) error {
	h, viewer, err := s.catchUpWatch(ctx, v)
	if err != nil {
		return err
	}
	return h.CatchUpSetWatched(s.withApp(ctx), viewer, id, watched)
}

func (s surfaceLiveTV) CatchUpPatchUserData(ctx context.Context, v *frontend.Viewer, id string, patch frontend.CatchUpUserDataPatch) error {
	h, ok := s.host().(frontend.CatchUpUserDataWriter)
	if !ok {
		return core.ErrNotFound
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return err
	}
	return h.CatchUpPatchUserData(s.withApp(ctx), viewer, id, patch)
}

func (s surfaceLiveTV) catchUpArtwork(viewer *core.Viewer, item *frontend.CatchUpItem) {
	p := &item.Programme
	if s.programmeArtwork != nil {
		item.Artwork = s.programmeArtwork(viewer, livetv.Programme{
			ID: p.ID, ChannelID: p.ChannelID, Start: p.Start, End: p.End,
			Item: livetv.Item{Thumb: p.Item.Thumb, Art: p.Item.Art},
		})
	}
	p.Item.Thumb, p.Item.Art = "", ""
}

func (s surfaceLiveTV) CatchUpArtwork(ctx context.Context, v *frontend.Viewer, id, kind string) ([]byte, string, error) {
	if s.artwork == nil {
		return nil, "", core.ErrNotFound
	}
	item, err := s.CatchUpItem(ctx, v, id)
	if err != nil {
		return nil, "", err
	}
	for _, image := range item.Artwork {
		if image.Kind == kind {
			return s.artwork.Read(s.withApp(ctx), frontend.ArtworkRequest{
				Viewer: v, Channel: item.Programme.ChannelID, Programme: item.Programme.ID,
			}, image, frontend.ArtworkTransform{})
		}
	}
	return nil, "", core.ErrNotFound
}

func (s surfaceLiveTV) FindCatchUp(ctx context.Context, v *frontend.Viewer, req frontend.CatchUpRequest, caps frontend.ClientCaps, clientSession string) (frontend.CatchUpInfo, bool) {
	h, ok := s.host().(frontend.CatchUpSessionFinder)
	if !ok {
		return frontend.CatchUpInfo{}, false
	}
	viewer, err := s.viewer(ctx, v)
	if err != nil {
		return frontend.CatchUpInfo{}, false
	}
	return h.FindCatchUp(s.withApp(ctx), viewer, req, liveTVClientCaps(caps), clientSession)
}

func (s surfaceLiveTV) LibraryCatchUpSession(access frontend.SessionAccess, id string) (frontend.CatchUpInfo, bool) {
	h, ok := s.host().(frontend.CatchUpSessionReader)
	if !ok {
		return frontend.CatchUpInfo{}, false
	}
	return h.LibraryCatchUpSession(access, id)
}
