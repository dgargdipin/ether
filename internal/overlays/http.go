package overlays

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/go-chi/chi/v5"
)

// Router must be owner authenticated. Previews pass through the same generator
// as Plex; the caller supplies real catalog titles, never arbitrary image URLs.
func (s *Service) Router(cat core.Catalog, users func(*http.Request, int64) (*core.User, error)) http.Handler {
	r := chi.NewRouter()
	r.Post("/import/{format:ether|kometa|postersplus}", importStudioDesign)
	get := func(pattern string, handler http.HandlerFunc) {
		r.Get(pattern, handler)
		r.Head(pattern, handler)
	}
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	get("/presets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, max-age=300")
		reply(w, map[string]any{"presets": Presets()})
	})
	r.Put("/presets", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CustomPresets []Preset `json:"customPresets"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 131072)).Decode(&body) != nil {
			http.Error(w, "Invalid presets", 400)
			return
		}
		v, e := s.Settings(r.Context())
		if e != nil {
			http.Error(w, "Overlay settings unavailable", 500)
			return
		}
		v.CustomPresets = body.CustomPresets
		v = normalizeSettings(v)
		if e := validateSettings(v); e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		if s.SaveSettings(r.Context(), v) != nil {
			http.Error(w, "Presets could not be saved", 500)
			return
		}
		reply(w, map[string]any{"customPresets": v.CustomPresets})
	})
	get("/fonts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, max-age=300")
		reply(w, map[string]any{"fonts": LabelFonts()})
	})
	get("/poster-sources", func(w http.ResponseWriter, r *http.Request) {
		if s.o.PosterSources == nil {
			http.Error(w, "Poster sources unavailable", 503)
			return
		}
		reply(w, s.o.PosterSources(r.Context()))
	})
	get("/rating-sources", func(w http.ResponseWriter, r *http.Request) {
		sources, err := s.ratingSources(r.Context())
		if err != nil {
			http.Error(w, "Rating sources unavailable", 500)
			return
		}
		reply(w, sources)
	})
	get("/settings", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.Settings(r.Context())
		if e != nil {
			http.Error(w, "Overlay settings unavailable", 500)
			return
		}
		reply(w, v)
	})
	r.Put("/settings", func(w http.ResponseWriter, r *http.Request) {
		var v Settings
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 131072)).Decode(&v) != nil {
			http.Error(w, "Invalid settings", 400)
			return
		}
		v = normalizeSettings(v)
		if e := validateSettings(v); e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		if s.SaveSettings(r.Context(), v) != nil {
			http.Error(w, "Settings could not be saved", 500)
			return
		}
		reply(w, v)
	})
	get("/sample", func(w http.ResponseWriter, r *http.Request) {
		cfg := Settings{Enabled: true, Status: true, Quality: true, Ratings: true}
		if raw := r.URL.Query().Get("settings"); raw != "" {
			cfg = Settings{}
			if len(raw) > 32768 || json.Unmarshal([]byte(raw), &cfg) != nil {
				http.Error(w, "Invalid preview settings", 400)
				return
			}
		}
		cfg = normalizeSettings(cfg)
		if e := validateSettings(cfg); e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		if preset := r.URL.Query().Get("preset"); preset != "" {
			applied, ok := ApplyPreset(cfg, preset)
			if !ok {
				http.Error(w, "Unknown preset", 400)
				return
			}
			cfg = applied
		}
		data, ct, e := s.SampleContext(r.Context(), cfg)
		if e != nil {
			http.Error(w, "Sample unavailable", 500)
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "private, no-store")
		_, _ = w.Write(data)
	})
	get("/artwork/{key}", func(w http.ResponseWriter, r *http.Request) {
		k, e := core.ParseRatingKey(chi.URLParam(r, "key"))
		if e != nil {
			http.Error(w, "Invalid title", 400)
			return
		}
		v, e := s.Artwork(r.Context(), k)
		if e != nil {
			http.Error(w, "Artwork unavailable", 500)
			return
		}
		reply(w, v)
	})
	r.Put("/artwork/{key}", func(w http.ResponseWriter, r *http.Request) {
		k, e := core.ParseRatingKey(chi.URLParam(r, "key"))
		if e != nil {
			http.Error(w, "Invalid title", 400)
			return
		}
		var body struct {
			Posters        *[]Variant `json:"posters"`
			Backdrops      *[]Variant `json:"backdrops"`
			Stills         *[]Variant `json:"stills"`
			PinnedPoster   *string    `json:"pinnedPoster"`
			PinnedBackdrop *string    `json:"pinnedBackdrop"`
			PinnedStill    *string    `json:"pinnedStill"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536)).Decode(&body) != nil {
			http.Error(w, "Invalid artwork", 400)
			return
		}
		var v Artwork
		if body.Posters == nil && body.Backdrops == nil && body.Stills == nil &&
			(body.PinnedPoster != nil || body.PinnedBackdrop != nil || body.PinnedStill != nil) {
			v, e = s.patchArtwork(r.Context(), k, body.PinnedPoster, body.PinnedBackdrop, body.PinnedStill)
		} else {
			if body.Posters != nil {
				v.Posters = *body.Posters
			}
			if body.Backdrops != nil {
				v.Backdrops = *body.Backdrops
			}
			if body.Stills != nil {
				v.Stills = *body.Stills
			}
			if body.PinnedPoster != nil {
				v.PinnedPoster = *body.PinnedPoster
			}
			if body.PinnedBackdrop != nil {
				v.PinnedBackdrop = *body.PinnedBackdrop
			}
			if body.PinnedStill != nil {
				v.PinnedStill = *body.PinnedStill
			}
			e = s.SaveArtwork(r.Context(), k, v)
		}
		if e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		reply(w, v)
	})
	get("/variants/{key}", func(w http.ResponseWriter, r *http.Request) {
		variants := s.o.PickerVariants
		if variants == nil {
			variants = s.o.Variants
		}
		if cat == nil || variants == nil {
			http.Error(w, "Artwork variants unavailable", 503)
			return
		}
		k, e := core.ParseRatingKey(chi.URLParam(r, "key"))
		if e != nil {
			http.Error(w, "Invalid title", 400)
			return
		}
		t, e := studioStoredTitle(r.Context(), cat, k)
		if e != nil || t == nil || t.Adult {
			http.Error(w, "Title unavailable", 404)
			return
		}
		v, e := variants(r.Context(), t, r.URL.Query().Get("lang"))
		if e != nil {
			http.Error(w, "Artwork variants unavailable", 502)
			return
		}
		reply(w, v)
	})
	preview := func(w http.ResponseWriter, r *http.Request) {
		if cat == nil {
			http.Error(w, "Catalog unavailable", 503)
			return
		}
		k, e := core.ParseRatingKey(chi.URLParam(r, "key"))
		if e != nil {
			http.Error(w, "Invalid title", 400)
			return
		}
		var u *core.User
		if users != nil {
			id, _ := strconv.ParseInt(r.URL.Query().Get("userId"), 10, 64)
			u, e = users(r, id)
			if e != nil {
				http.Error(w, "Viewer unavailable", 404)
				return
			}
		}
		var t *core.Title
		isCollection := k.Kind() == core.KindCollection || k.Kind() == core.KindSmart
		if isCollection && s.o.CollectionSubject != nil {
			t, e = s.o.CollectionSubject(r.Context(), u, k)
		} else {
			t, e = studioStoredTitle(r.Context(), cat, k)
		}
		if e != nil || t == nil || t.Adult {
			http.Error(w, "Title unavailable", 404)
			return
		}
		if !isCollection && !s.visible(r.Context(), u, t) {
			http.Error(w, "Title unavailable for viewer", 404)
			return
		}
		ctx := WithScope(r.Context(), r.URL.Query().Get("library"), r.URL.Query().Get("client"))
		if raw := r.URL.Query().Get("settings"); raw != "" {
			var cfg Settings
			if len(raw) > 32768 || json.Unmarshal([]byte(raw), &cfg) != nil {
				http.Error(w, "Invalid preview settings", 400)
				return
			}
			cfg = normalizeSettings(cfg)
			if e := validateSettings(cfg); e != nil {
				http.Error(w, e.Error(), 400)
				return
			}
			ctx = context.WithValue(ctx, previewSettingsKey{}, cfg)
		}
		lang := r.URL.Query().Get("lang")
		if strings.HasPrefix(r.URL.Path, "/explain/") || strings.Contains(r.URL.Path, "/overlays/explain/") {
			cfg, err := s.resolvedSettings(ctx)
			if err != nil {
				http.Error(w, "Preview data unavailable", 500)
				return
			}
			landscape := r.URL.Query().Get("aspect") == "landscape"
			report := s.inspectWithAspect(context.WithValue(ctx, studioExplainKey{}, true), u, t, cfg, lang, landscape)
			w.Header().Set("Cache-Control", "private, no-store")
			reply(w, report)
			return
		}
		isCanvas := strings.HasPrefix(r.URL.Path, "/canvas/") || strings.Contains(r.URL.Path, "/overlays/canvas/")
		landscape := r.URL.Query().Get("aspect") == "landscape"
		var cp *canvasPreview
		if isCanvas {
			cp = &canvasPreview{landscape: landscape}
			ctx = context.WithValue(ctx, canvasPreviewKey{}, cp)
		}
		var data []byte
		var ct string
		if landscape {
			data, ct, e = s.LandscapeCard(ctx, u, t, lang, 960)
		} else {
			data, ct, e = s.Poster(ctx, u, t, lang)
		}
		if e != nil {
			http.Error(w, "Preview unavailable", 502)
			return
		}
		if isCanvas {
			w.Header().Set("Cache-Control", "private, no-store")
			reply(w, cp)
			return
		}
		etag := fmt.Sprintf("\"%x\"", sha256.Sum256(data))
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "private, max-age=0, must-revalidate")
		w.Header().Set("Vary", "X-Plex-Token")
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", ct)
		_, _ = w.Write(data)
	}
	get("/preview/{key}", preview)
	get("/explain/{key}", preview)
	get("/canvas/{key}", preview)
	get("/badge-sets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		sets := slices.DeleteFunc(s.PluginBadgeSets(r.Context()), func(set PluginBadgeSet) bool {
			return set.RatingMark != ""
		})
		reply(w, map[string]any{"sets": sets})
	})
	get("/cache", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		reply(w, s.CacheStats())
	})
	r.Delete("/cache", func(w http.ResponseWriter, r *http.Request) {
		s.ClearCache()
		w.Header().Set("Cache-Control", "private, no-store")
		reply(w, s.CacheStats())
	})
	return r
}

func studioStoredTitle(ctx context.Context, cat core.Catalog, key core.RatingKey) (*core.Title, error) {
	if stored, ok := cat.(core.StoredTitleLookup); ok {
		return stored.StoredTitle(ctx, key)
	}
	return cat.Get(ctx, key)
}
