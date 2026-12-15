package app

import (
	"context"
	"io"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type localNFOID struct {
	provider string
	id       string
}

// Try the providers in order, with a valid default ID first within each provider.
func localNFOIDs(n nfoMetadata) []localNFOID {
	var ids []localNFOID
	for _, provider := range []string{"tmdb", "imdb", "tvdb"} {
		var chosen localNFOID
		for _, unique := range n.IDs {
			if !strings.EqualFold(strings.TrimSpace(unique.Type), provider) {
				continue
			}
			value := strings.TrimSpace(unique.Text)
			if provider == "imdb" {
				value = canonicalIMDB(value)
				value = strings.TrimPrefix(value, "tt")
			}
			num, err := strconv.ParseInt(value, 10, 64)
			if err != nil || num <= 0 || num >= 1_000_000_000_000_000 || strings.HasPrefix(value, "+") {
				continue
			}
			if provider == "imdb" {
				value = "tt" + value
			} else {
				value = strconv.FormatInt(num, 10)
			}
			if flag := strings.TrimSpace(unique.Default); strings.EqualFold(flag, "true") || flag == "1" {
				chosen = localNFOID{provider, value}
				break
			}
			if chosen.id == "" {
				chosen = localNFOID{provider, value}
			}
		}
		if chosen.id != "" {
			ids = append(ids, chosen)
		}
	}
	return ids
}

func (a *App) localNFOMatch(ctx context.Context, r io.Reader, kind string, showID int64) (*plugins.LocalNFOMatch, error) {
	nfo, err := parseManualNFO(r)
	if err != nil {
		return nil, nil
	}
	var typ core.MediaType
	switch nfo.XMLName.Local {
	case "movie":
		typ = core.TypeMovie
	case "tvshow":
		typ = core.TypeShow
	case "episodedetails":
		typ = core.TypeEpisode
	}
	if kind != string(typ) && !(kind == "file" && (typ == core.TypeMovie || typ == core.TypeEpisode)) {
		return nil, nil
	}
	ctx = tmdb.Background(ctx)
	for _, id := range localNFOIDs(nfo) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		title := a.localNFOTitle(ctx, id, typ, nfo, showID)
		if title == nil || title.Type != typ || title.Adult || title.ManualType != "" {
			continue
		}
		switch typ {
		case core.TypeMovie, core.TypeShow:
			if title.IDs.TMDB > 0 {
				return &plugins.LocalNFOMatch{TMDBID: title.IDs.TMDB, Type: string(typ)}, nil
			}
		case core.TypeEpisode:
			parent := title.ShowIDs.TMDB
			if parent == 0 && !title.EpisodeShowKey().Allocated() {
				parent = title.EpisodeShowKey().TMDB()
			}
			if parent > 0 && (showID == 0 || parent == showID) && title.Episode > 0 {
				return &plugins.LocalNFOMatch{TMDBID: parent, Type: "show", Season: &title.Season, Episode: title.Episode}, nil
			}
		}
	}
	return nil, nil
}

func (a *App) localNFOTitle(ctx context.Context, id localNFOID, typ core.MediaType, nfo nfoMetadata, showID int64) *core.Title {
	if id.provider != "tmdb" {
		title, err := a.catalog.ByExternalIDForType(ctx, id.provider, id.id, typ)
		if err == nil {
			return title
		}
		return nil
	}
	num, _ := strconv.ParseInt(id.id, 10, 64)
	if typ == core.TypeEpisode {
		keys, _ := a.catalog.KeysByProviderID(ctx, id.provider, id.id, []core.MediaType{typ})
		for _, key := range keys {
			if title, err := a.catalog.StoredTitle(ctx, key); err == nil && (showID == 0 || title.ShowIDs.TMDB == showID || title.EpisodeShowKey() == core.ShowKey(showID)) {
				return title
			}
		}
		// TMDB has no episode-by-ID endpoint. Use the resolved series and
		// the NFO coordinates, then verify that the episode really has this ID.
		if showID > 0 && showID < 100_000_000 && nfo.Season >= 0 && nfo.Season < 1000 && nfo.Episode > 0 && nfo.Episode < 10_000 {
			title, err := a.catalog.Get(ctx, core.EpisodeKey(showID, nfo.Season, nfo.Episode))
			if err == nil && title != nil && title.IDs.TMDB == num {
				return title
			}
		}
		return nil
	}
	key := core.MovieKey(num)
	if typ == core.TypeShow {
		key = core.ShowKey(num)
	}
	title, err := a.catalog.Get(ctx, key)
	if err == nil && title != nil && title.IDs.TMDB == num {
		return title
	}
	return nil
}
