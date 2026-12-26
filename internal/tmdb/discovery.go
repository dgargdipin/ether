package tmdb

import (
	"bytes"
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
	includeLang := imageLanguages(pref)
	q := url.Values{"language": {selection.TMDBLanguage(pref.Locale)}, "append_to_response": {"images"}, "include_image_language": {includeLang}}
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
		c.seedArtworkVariants(ctx, path, includeLang, data.Images)
		candidate := func(img ImageFile) (string, string, int) { return img.FilePath, img.ISO639, 0 }
		out.PosterPath, _ = selection.Pick(pref, data.Images.Posters, "", out.PosterPath, candidate)
		out.BackdropPath, _ = selection.Pick(pref, data.Images.Backdrops, "", out.BackdropPath, candidate)
		out.LogoPath, _ = selection.Pick(pref, data.Images.Logos, "", out.LogoPath, candidate)
		if tp, tl := selection.PickTitledLandscape(pref.Locale, data.Images, core.ValidArtworkPath); tp != "" {
			out.TitledBackdropPath, out.TitledBackdropLanguage = tp, tl
		}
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

func (c *Client) defaultImageLanguages() string {
	pref := selection.New(c.settings().language, "")
	return imageLanguages(pref)
}

// seedArtworkVariants caches the images block returned by MovieDetails,
// TVDetails, or Localized under the corresponding /images cache key so later
// artwork variant lookups (including titled wide-card backdrops) hit cache
// without issuing extra per-item TMDB requests.
func (c *Client) seedArtworkVariants(ctx context.Context, mediaPath, includeLang string, images *Images) {
	if images == nil || mediaPath == "" || includeLang == "" {
		return
	}
	cfg := c.settings()
	if cfg.key == "" {
		return
	}
	raw, err := json.Marshal(images)
	if err != nil || len(raw) == 0 {
		return
	}
	q := url.Values{"include_image_language": {includeLang}}
	_, sanitized := c.buildURLs(mediaPath+"/images", q, cfg)
	cacheKey := strconv.FormatUint(cfg.generation, 10) + ":" + sanitized
	now := time.Now()
	entry := cacheEntry{body: raw, expires: now.Add(c.opts.cacheTTL)}
	c.mu.Lock()
	shouldStore := c.generation == cfg.generation
	if current, ok := c.cache.get(cacheKey); ok && now.Before(current.expires) && bytes.Equal(current.body, raw) {
		// The parent detail call can itself be a cache hit. Keep the
		// existing artwork TTL and validator when the payload matches.
		shouldStore = false
	}
	if shouldStore {
		c.cache.put(cacheKey, entry, now)
	}
	c.mu.Unlock()
	if shouldStore {
		c.saveDiskResponse(ctx, cacheDigest(sanitized), entry, true)
	}
}

func (c *Client) cachedArtworkVariantsFor(path string, q url.Values, cfg clientSettings) (*Images, bool) {
	_, sanitized := c.buildURLs(path, q, cfg)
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
	if out, ok := c.cachedArtworkVariantsFor(p, q, cfg); ok {
		return out, true
	}
	// Detail fetches seed `<lang>,null` (without original language). When a
	// title's original language differs from the viewer language, fall back to
	// that seeded entry for the same viewer language to avoid an extra request.
	if fallback := imageLanguages(selection.New(language, "")); fallback != q.Get("include_image_language") {
		if out, ok := c.cachedArtworkVariantsFor(p, url.Values{"include_image_language": {fallback}}, cfg); ok {
			return out, true
		}
	}
	return nil, false
}
