package artwork

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	_ "image/png"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"golang.org/x/image/draw"
)

var imdbID = regexp.MustCompile(`^tt[0-9]{5,12}$`)

var errProvider = errors.New("artwork: provider unavailable")

func (im *Images) posterSettings() config.Posters {
	if im.o.Posters != nil {
		return im.o.Posters().Selected()
	}
	return config.Posters{}
}
func (im *Images) PosterVersion() string {
	p := im.posterSettings()
	if im.o.Posters != nil {
		if settings := im.o.Posters(); len(settings.Order) > 0 {
			return strconv.FormatUint(settings.Generation, 10)
		}
	}
	if !p.Enabled {
		return ""
	}
	b, _ := json.Marshal(p)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func (im *Images) PosterGeneration() uint64 {
	if im != nil && im.o.Posters != nil {
		return im.o.Posters().Generation
	}
	return 0
}

// PosterImage identifies the actual source so Studio applies image-specific rules
// after source fallback and never mistakes an earlier failed provider for the winner.
type PosterImage struct {
	Data        []byte
	ContentType string
	Source      string
	Textless    bool
}

// GetPoster never sends provider URLs to a client.
func (im *Images) GetPoster(ctx context.Context, t *core.Title, fallback string, w int) ([]byte, string, error) {
	result, err := im.GetPosterForStudio(ctx, t, fallback, "", w, nil)
	return result.Data, result.ContentType, err
}

// GetPosterForStudio reads the effective order once. A textless variant is
// only considered if the catalogue source is reached.
func (im *Images) GetPosterForStudio(ctx context.Context, t *core.Title, fallback, fanartPin string, w int, textless func(context.Context) string) (PosterImage, error) {
	tryTextless := func(ctx context.Context) PosterImage {
		if textless != nil {
			path := textless(ctx)
			textless = nil
			if path != "" {
				if data, ct, err := im.GetCatalogPoster(ctx, t, path, "", w); err == nil && len(data) != 0 {
					return PosterImage{Data: data, ContentType: ct, Source: "tmdb", Textless: true}
				}
			}
		}
		return PosterImage{}
	}
	tryFanartPin := func(ctx context.Context) PosterImage {
		if fanartPin == "" {
			return PosterImage{}
		}
		// A selected image takes the first automatic catalogue slot. An
		// owner upload or another source earlier in the configured order
		// still wins. Check whether the selected image is known textless.
		path := fanartPin
		fanartPin = ""
		isTextless := textless != nil && textless(ctx) == path
		textless = nil
		if data, ct, err := im.GetCatalogPoster(ctx, nil, path, "", w); err == nil && len(data) != 0 {
			return PosterImage{Data: data, ContentType: ct, Source: "fanart", Textless: isTextless}
		}
		return PosterImage{}
	}
	explicitOrder := false
	if im.o.Posters != nil && t != nil && (t.Type == core.TypeMovie || t.Type == core.TypeShow) {
		cfg := im.o.Posters().Normalize()
		explicitOrder = len(cfg.Order) > 0
		bounded, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		accounts := cfg.Accounts.Entries()
		for _, source := range cfg.EffectiveOrder() {
			if ctx.Err() != nil {
				break
			}
			attempt := bounded
			if bounded.Err() != nil {
				if source != "owner" {
					continue
				}
				attempt = ctx
			}
			if source == "tmdb" || source == "fanart" {
				if result := tryFanartPin(attempt); len(result.Data) != 0 {
					return result, nil
				}
			}
			if source == "tmdb" {
				if result := tryTextless(bounded); len(result.Data) != 0 {
					return result, nil
				}
			}
			var data []byte
			var ct string
			var err error
			switch {
			case accounts[source] != nil:
				cfg.Source = source
				data, ct, err = im.readPosterAccount(bounded, cfg.Selected(), t, w)
			case im.o.OtherPoster != nil:
				data, ct, err = im.o.OtherPoster(attempt, source, t, fallback, w)
			}
			if err == nil && len(data) > 0 {
				return PosterImage{Data: data, ContentType: ct, Source: source}, nil
			}
		}
	}
	if result := tryFanartPin(ctx); len(result.Data) != 0 {
		return result, nil
	}
	if result := tryTextless(ctx); len(result.Data) != 0 {
		return result, nil
	}
	data, ct, err := im.GetCatalogPoster(ctx, t, fallback, "", w)
	if err != nil && explicitOrder && im.o.GeneratedPoster != nil {
		if generated, generatedType, genErr := im.o.GeneratedPoster(ctx, t, w); genErr == nil {
			return PosterImage{Data: generated, ContentType: generatedType, Source: "generated"}, nil
		}
	}
	return PosterImage{Data: data, ContentType: ct, Source: "tmdb"}, err
}

func (im *Images) readPosterAccount(ctx context.Context, p config.Posters, t *core.Title, w int) ([]byte, string, error) {
	if p.Enabled && p.Validate() == nil {
		if raw, ok := providerURL(p, t); ok {
			original, err := im.providerOriginal(ctx, raw, p.Generation)
			if err == nil {
				if kitimages.HasPosterRenderSource(ctx) {
					if original.NoStore {
						kitimages.MarkNoStore(ctx)
					}
					return original.Data, http.DetectContentType(original.Data), nil
				}
				// Content identity keeps local variants valid across a 304 and
				// replaces them immediately when the upstream poster changes.
				w = im.Bucket(w)
				key := "provider-resize-v2/" + hex.EncodeToString(original.digest[:]) + "/" + strconv.Itoa(clampWidth(w))
				load := func(context.Context) ([]byte, string, error) {
					data, err := ResizePoster(original.Data, w)
					return data, "image/jpeg", err
				}
				var data []byte
				var ct string
				if original.NoStore {
					kitimages.MarkNoStore(ctx)
					data, ct, err = load(ctx)
				} else {
					data, ct, err = im.get(ctx, key, load)
				}
				if err == nil {
					return data, ct, nil
				}
			}
		}
	}
	return nil, "", errProvider
}

func providerURL(p config.Posters, t *core.Title) (string, bool) {
	if t == nil || (t.Type != core.TypeMovie && t.Type != core.TypeShow) {
		return "", false
	}
	kind := "movie"
	if t.Type == core.TypeShow {
		kind = "tv"
	}
	id := t.IDs.TMDB
	imdb := t.IDs.IMDB
	if !imdbID.MatchString(imdb) {
		imdb = ""
	}
	switch p.Source {
	case "xrdb":
		if id <= 0 {
			return "", false
		}
		if kind == "tv" {
			kind = "series"
		}
		u, err := url.Parse(strings.TrimRight(p.BaseURL, "/") + "/poster/tmdb:" + kind + ":" + strconv.FormatInt(id, 10))
		if err != nil {
			return "", false
		}
		q := u.Query()
		if p.Profile != "" {
			q.Set("config", p.Profile)
		}
		if p.APIKey != "" {
			q.Set("key", p.APIKey)
		}
		u.RawQuery = q.Encode()
		return u.String(), true
	case "postersplus":
		if id <= 0 {
			return "", false
		}
		u, _ := url.Parse(strings.TrimRight(p.BaseURL, "/") + "/poster")
		q := u.Query()
		q.Set("tmdb_id", strconv.FormatInt(id, 10))
		q.Set("type", kind)
		if p.APIKey != "" {
			q.Set("access_key", p.APIKey)
		}
		u.RawQuery = q.Encode()
		return u.String(), true
	case "rpdb":
		if id <= 0 {
			return "", false
		}
		if kind == "tv" {
			kind = "series"
		}
		return "https://api.ratingposterdb.com/" + url.PathEscape(p.APIKey) + "/tmdb/poster-default/" + kind + "-" + strconv.FormatInt(id, 10) + ".jpg", true
	case "betterposters", "custom":
		template := p.URLTemplate
		if template == "" && p.Source == "betterposters" {
			template = "https://btttr.cc/poster/imdb/poster-default/{imdb_id}.jpg"
		}
		if strings.Contains(template, "{imdb_id}") && imdb == "" || strings.Contains(template, "{tmdb_id}") && id <= 0 {
			return "", false
		}
		// Substitute query and path independently so credentials cannot inject fields.
		u, err := url.Parse(template)
		if err != nil {
			return "", false
		}
		replace := func(s string, escape func(string) string) string {
			return strings.NewReplacer("{imdb_id}", escape(imdb), "{tmdb_id}", strconv.FormatInt(id, 10), "{type}", kind, "{api_key}", escape(p.APIKey)).Replace(s)
		}
		path := replace(u.Path, url.PathEscape)
		u.Path, _ = url.PathUnescape(path)
		u.RawPath = path
		u.RawQuery = replace(u.RawQuery, url.QueryEscape)
		return u.String(), true
	}
	return "", false
}

// ResizePoster validates the decode budget before allocating pixels. Raster
// re-encoding also excludes SVG scripts, animation and upstream metadata.
func ResizePoster(data []byte, w int) ([]byte, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 8192 || cfg.Height > 8192 || int64(cfg.Width)*int64(cfg.Height) > 16000000 {
		return nil, errProvider
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errProvider
	}
	w = min(clampWidth(w), cfg.Width)
	h := max(1, cfg.Height*w/cfg.Width)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	var out bytes.Buffer
	err = jpeg.Encode(&out, dst, &jpeg.Options{Quality: 88})
	return out.Bytes(), err
}
