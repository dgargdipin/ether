package vela

import (
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func typeAheadImageKinds(title frontend.Title) []string {
	if title.KindPresentation != nil && title.KindPresentation.CardShape != "" {
		return []string{frontend.ImagePoster, frontend.ImageThumb, frontend.ImageStill}
	}
	if !nonVideoMedia(title) && (title.Type == frontend.TypeEpisode || title.Key.Kind() == frontend.KindEpisode) {
		return []string{frontend.ImageStill, frontend.ImageThumb}
	}
	if title.MediaClass == frontend.MediaClassMusic {
		return []string{frontend.ImagePoster, frontend.ImageThumb}
	}
	return []string{frontend.ImagePoster}
}

func (i *instance) typeAheadArtwork(r *http.Request, v *frontend.Viewer, token string, titles []frontend.Title, showKeys map[frontend.RatingKey]frontend.RatingKey) (map[frontend.RatingKey][]object, error) {
	signer, ok := i.host.ImageGrants.(frontend.ImagePageSigner)
	if !ok {
		return i.titleArtworkForShows(r, v, token, titles, showKeys)
	}
	kinds := []string{frontend.ImagePoster, frontend.ImageStill, frontend.ImageThumb}
	// The experience just authorized these rows for this viewer. The page
	// signer can reuse their policy facts and still checks artwork policy.
	ctx := frontend.WithArtworkRows(frontend.WithoutArtworkMetadata(r.Context()))
	for _, title := range titles {
		if !title.Key.IsPluginKey() && !title.Key.IsLocalPersonalKey() {
			frontend.ArtworkRowsFrom(ctx).Put(title)
		}
	}
	signed, err := signer.SignPage(ctx, frontend.ImagePageRequest{
		Credential: token, Device: requestDevice(r), Titles: titles, Kinds: kinds,
	})
	if err != nil {
		return nil, err
	}
	art := make(map[frontend.RatingKey][]object, len(signed))
	for _, row := range signed {
		for _, image := range row.Images {
			if image.Image.Path == "" || image.Secret == "" {
				continue
			}
			im := image.Image
			art[row.Item] = append(art[row.Item], object{
				"id": hash(im.Path), "kind": im.Kind, "tag": im.Tag,
				"sizes": []object{imageSize(im, image.Secret)}, "blurHash": im.BlurHash, "thumbHash": im.ThumbHash,
			})
		}
	}
	return art, nil
}

func typeAheadPrimaryArtwork(title frontend.Title, images []object) []object {
	for _, kind := range typeAheadImageKinds(title) {
		for _, image := range images {
			if image["kind"] == kind {
				return []object{image}
			}
		}
	}
	return []object{}
}

func (i *instance) typeAheadCards(r *http.Request, v *frontend.Viewer, token string, titles []frontend.Title) ([]object, error) {
	out := make([]object, 0, len(titles))
	if len(titles) == 0 {
		return out, nil
	}
	ctx := i.host.Experience.NoProviderWait(r.Context())
	r = r.WithContext(ctx)
	keys := make([]frontend.RatingKey, len(titles))
	for idx, title := range titles {
		keys[idx] = title.Key
	}
	doneWatch := frontend.MeasureSearch(ctx, "watch")
	watch, err := i.host.Experience.UserData(ctx, v, keys)
	doneWatch()
	if err != nil {
		return nil, err
	}
	showKeys := pageShowKeys(titles)
	doneArtwork := frontend.MeasureSearch(ctx, "artwork")
	art, err := i.typeAheadArtwork(r, v, token, titles, showKeys)
	doneArtwork()
	if err != nil {
		return nil, err
	}
	names := i.resolveShowNames(r, v, titles, showKeys)
	regions := i.preferredRatingRegions(r)
	r = r.WithContext(i.host.WithReleaseSummaryPage(r.Context(), titles, i.serverNow()))
	for _, title := range titles {
		showKey := showKeys[title.Key]
		if name := names[showKey]; name != "" && videoShowName(title) == "" {
			title.ShowTitle = name
		}
		card := i.titleWithRelease(r, title, regions, showKey)
		if summary := card["summary"].(string); summary != title.Summary {
			card["summary"], _, _ = strings.Cut(summary, "\n\n")
		} else {
			delete(card, "summary")
		}
		delete(card, "genres")
		if media, ok := card["media"].(object); ok {
			small := object{"class": media["class"], "role": media["role"]}
			if parents, ok := media["parents"]; ok {
				small["parents"] = parents
			}
			card["media"] = small
		}
		card["watch"] = watchWire(watch[title.Key])
		card["artwork"] = typeAheadPrimaryArtwork(title, art[title.Key])
		out = append(out, card)
	}
	return out, nil
}

func (i *instance) typeAheadLive(r *http.Request, v *frontend.Viewer, query string) object {
	const channelMax, programmeMax = 4, 6
	src, ok := i.host.LiveTV.(frontend.LiveTVSearch)
	if !ok {
		return nil
	}
	live, err := src.SearchLiveTV(r.Context(), v, query, programmeMax)
	if err != nil || (len(live.Channels) == 0 && len(live.Programmes) == 0) {
		return nil
	}
	channelWire := func(c frontend.LiveTVChannel) object {
		return object{"id": c.ID, "number": c.Number, "name": c.Name, "kind": c.Kind, "rating": c.Rating, "artwork": []object{}}
	}
	channels, programmes, companions := []object{}, []object{}, []object{}
	for _, c := range live.Channels[:min(len(live.Channels), channelMax)] {
		channels = append(channels, channelWire(c))
	}
	needed := make(map[string]bool, programmeMax)
	for _, p := range live.Programmes[:min(len(live.Programmes), programmeMax)] {
		needed[p.ChannelID] = true
		programmes = append(programmes, object{
			"id": p.ID, "channelId": p.ChannelID, "name": p.Item.Title, "summary": p.Item.Summary,
			"start": p.Start.UTC().Format(time.RFC3339), "end": p.End.UTC().Format(time.RFC3339),
			"episodeTitle": p.Item.EpisodeTitle, "seasonNumber": p.Item.Season, "episodeNumber": p.Item.Episode,
			"artwork": []object{}, "rating": p.Item.Rating,
		})
	}
	for _, c := range live.ProgrammeChannels {
		if needed[c.ID] {
			companions = append(companions, channelWire(c))
			delete(needed, c.ID)
		}
	}
	return object{"channels": channels, "programmes": programmes, "programmeChannels": companions}
}
