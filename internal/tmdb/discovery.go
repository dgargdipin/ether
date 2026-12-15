package tmdb

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork/selection"
	"github.com/braedonsaunders/ether/internal/core"
)

// Localized changes presentation only: certification, adult flag and identity
// remain the canonical catalogue's responsibility, never translated API fields.
func (c *Client) Localized(ctx context.Context, t *core.Title, language string) (*core.Title, error) {
	out := *t
	pref := selection.New(language, t.Language)
	if pref.Locale == "" {
		return &out, nil
	}
	path, e := discoveryPath(t)
	if e != nil {
		return &out, e
	}
	var data struct {
		Title        string        `json:"title"`
		Name         string        `json:"name"`
		Overview     string        `json:"overview"`
		Tagline      string        `json:"tagline"`
		Poster       string        `json:"poster_path"`
		Backdrop     string        `json:"backdrop_path"`
		Images       *Images       `json:"images"`
		Translations *Translations `json:"translations"`
	}
	q := url.Values{"language": {selection.TMDBLanguage(pref.Locale)}, "append_to_response": {"images"}, "include_image_language": {imageLanguages(pref)}}
	if t.Type == core.TypeMovie || t.Type == core.TypeShow {
		q.Set("append_to_response", "images,translations")
	}
	if e = c.getJSON(ctx, path, q, &data); e != nil {
		return &out, e
	}
	if data.Title != "" {
		out.Title = data.Title
	} else if data.Name != "" {
		out.Title = data.Name
	}
	summaryLanguage, taglineLanguage := data.Translations.DescriptionLanguages(data.Overview, data.Tagline)
	if data.Overview != "" {
		out.Summary = data.Overview
		if summaryLanguage != "" || data.Overview != t.Summary {
			out.SummaryLanguage = summaryLanguage
		}
	}
	if data.Tagline != "" {
		out.Tagline = data.Tagline
		if taglineLanguage != "" || data.Tagline != t.Tagline {
			out.TaglineLanguage = taglineLanguage
		}
	}
	if data.Poster != "" {
		out.PosterPath = data.Poster
	}
	if data.Backdrop != "" {
		out.BackdropPath = data.Backdrop
	}
	if data.Images != nil {
		candidate := func(img ImageFile) (string, string, int) { return img.FilePath, img.ISO639, 0 }
		out.PosterPath, _ = selection.Pick(pref, data.Images.Posters, "", out.PosterPath, candidate)
		out.BackdropPath, _ = selection.Pick(pref, data.Images.Backdrops, "", out.BackdropPath, candidate)
		out.LogoPath, _ = selection.Pick(pref, data.Images.Logos, "", out.LogoPath, candidate)
	}
	return &out, nil
}
func discoveryPath(t *core.Title) (string, error) {
	switch t.Type {
	case core.TypeMovie:
		if t.IDs.TMDB <= 0 {
			return "", core.ErrUnsupported
		}
		return fmt.Sprintf("/movie/%d", t.IDs.TMDB), nil
	case core.TypeShow:
		if t.IDs.TMDB <= 0 {
			return "", core.ErrUnsupported
		}
		return fmt.Sprintf("/tv/%d", t.IDs.TMDB), nil
	case core.TypeSeason, core.TypeEpisode:
		if t.Key.Allocated() {
			return "", core.ErrUnsupported
		}
		show := t.ShowIDs.TMDB
		if show == 0 && !t.ShowKey.Allocated() {
			show = t.ShowKey.TMDB()
		}
		if show <= 0 {
			return "", core.ErrNotFound
		}
		season, episode := t.Season, t.Episode
		if t.Key.Kind() == core.KindSeason || t.Key.Kind() == core.KindEpisode {
			season, episode = t.Key.Season(), t.Key.Episode()
		}
		if t.Type == core.TypeSeason {
			return fmt.Sprintf("/tv/%d/season/%d", show, season), nil
		}
		return fmt.Sprintf("/tv/%d/season/%d/episode/%d", show, season, episode), nil
	}
	return "", fmt.Errorf("unsupported localization type")
}
func (c *Client) ArtworkVariants(ctx context.Context, t *core.Title, language string) (*Images, error) {
	p, q, e := artworkVariantsRequest(t, language)
	if e != nil {
		return nil, e
	}
	var out Images
	e = c.getJSON(ctx, p, q, &out)
	return &out, e
}

func artworkVariantsRequest(t *core.Title, language string) (string, url.Values, error) {
	if t == nil {
		return "", nil, fmt.Errorf("tmdb: missing title")
	}
	p, e := discoveryPath(t)
	if e != nil {
		return "", nil, e
	}
	pref := selection.New(language, t.Language)
	return p + "/images", url.Values{"include_image_language": {imageLanguages(pref)}}, nil
}

func imageLanguages(pref selection.Preference) string {
	lang := selection.Base(pref.Locale)
	if lang == "" {
		lang = "en"
	}
	if original := selection.Base(pref.Original); original != "" && original != lang {
		return lang + ",null," + original
	}
	return lang + ",null"
}

// CachedArtworkVariants returns only fresh cached data. It never contacts
// TMDB, waits for an in-flight fetch, or exposes stale data as authoritative.
// A miss can be filled separately using ArtworkVariants.
func (c *Client) CachedArtworkVariants(t *core.Title, language string) (*Images, bool) {
	p, q, err := artworkVariantsRequest(t, language)
	if err != nil {
		return nil, false
	}
	cfg := c.settings()
	if cfg.key == "" {
		return nil, false
	}
	_, sanitized := c.buildURLs(p, q, cfg)
	key := strconv.FormatUint(cfg.generation, 10) + ":" + sanitized
	c.mu.Lock()
	entry, ok := c.cache.get(key)
	if ok && c.generation == cfg.generation && time.Now().Before(entry.expires) {
		entry.body = append([]byte(nil), entry.body...)
	} else {
		ok = false
	}
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	var out Images
	if json.Unmarshal(entry.body, &out) != nil {
		return nil, false
	}
	return &out, true
}
