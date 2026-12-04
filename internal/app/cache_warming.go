package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func (a *App) warmSiloResumeLink(viewer *core.User, rows []core.NeutralImpression) {
	if viewer == nil || !viewer.IsOwner || a.prefetch == nil || !a.cfg.Read().Debrid.DirectToClient {
		return
	}
	for _, row := range rows {
		if row.Purpose == frontend.RowContinue && row.Placement == string(frontend.PlacementHome) && len(row.Items) > 0 {
			a.prefetch.QueueResumeLink(viewer.ID, row.Items[0])
			break
		}
	}
	// The periodic landing cycle prepares the auto source of what this page
	// just showed, so a later Play does not repeat discovery and linking.
	keys := make([]core.RatingKey, 0, len(rows))
	for _, row := range rows {
		if row.Placement != string(frontend.PlacementHome) {
			continue
		}
		keys = append(keys, row.Items...)
	}
	a.prefetch.NoteLandingPage(viewer, keys)
}

func (a *App) runContinuationSearchPrefetch(ctx context.Context) {
	timer := time.NewTimer(45 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			a.prefetchContinuationSearches(ctx)
			timer.Reset(20 * time.Minute)
		}
	}
}

func (a *App) prefetchContinuationSearches(ctx context.Context) {
	if a.resolver == nil || a.state == nil {
		return
	}
	cfg := a.cfg.Read()
	cache := cfg.EffectiveCache()
	if cache.DisableSpeculation {
		return
	}
	viewers, err := a.cacheHousehold(ctx, cache.PreloadHouseholdScope)
	if err != nil {
		return
	}
	libraries := serverLibraries(cfg)
	visibility := experienceVisibility(a.safety, a.catalog.CachedGet, nil, nil, libraries)
	visibility.SectionFor = brokerSectionFor(visibility.SectionFor)
	ctx = core.WithLocalResponse(ctx)
	seen := map[core.RatingKey]bool{}
	for _, viewer := range viewers {
		titles, err := a.experienceContinue(ctx, &viewer, libraries, visibility, 5)
		if err != nil {
			continue
		}
		for _, title := range titles {
			if ctx.Err() != nil || len(seen) >= 8 {
				return
			}
			if seen[title.Key] || (title.Type != core.TypeMovie && title.Type != core.TypeEpisode) ||
				title.IsFutureRelease(time.Now()) || !visibility.Playable(ctx, &viewer, &title) {
				continue
			}
			seen[title.Key] = true
			if done := a.resolver.PrefetchContinuationSearch(&title); done != nil {
				select {
				case <-ctx.Done():
					return
				case <-done:
				}
			}
		}
	}
}

// These controls are mounted only on the authenticated owner cache extension.
// Reads touch only the bounded pin list and cached metadata, never the library.
func (a *App) registerWarmingControls(mux interface {
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
}) {
	mux.HandleFunc("GET /warming", func(w http.ResponseWriter, r *http.Request) {
		cfg := a.runningCacheConfig()
		type title struct {
			Key   core.RatingKey `json:"key"`
			Title string         `json:"title"`
		}
		titles := make([]title, 0, len(cfg.KeepWarmTitles))
		for _, k := range cfg.KeepWarmTitles {
			name := k.String()
			if t, err := a.catalog.CachedTitle(r.Context(), k); err == nil && t != nil {
				name = t.Title
			}
			titles = append(titles, title{k, name})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"titles": titles, "speculative": cfg.SpeculativeWarming != "off"})
	})
	mux.HandleFunc("POST /warming", func(w http.ResponseWriter, r *http.Request) {
		if !a.cfg.OperatorPolicy().AdmitHTTP(w, operatorpolicy.PersistentCache) {
			return
		}
		var body struct {
			Key         core.RatingKey `json:"key"`
			Pinned      *bool          `json:"pinned"`
			Speculative *bool          `json:"speculative"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&body) != nil || (body.Pinned == nil && body.Speculative == nil) {
			http.Error(w, "Invalid request", 400)
			return
		}
		if body.Pinned != nil {
			if body.Key.Kind() != core.KindMovie && body.Key.Kind() != core.KindShow {
				http.Error(w, "Choose a movie or show", 400)
				return
			}
			if *body.Pinned {
				if t, err := a.catalog.CachedTitle(r.Context(), body.Key); err != nil || t == nil {
					http.Error(w, "Title not found", 404)
					return
				}
			}
		}
		err := a.cfg.Update(func(c *config.Config) error {
			cfg := c.EffectiveCache()
			cfg.KeepWarmTitles = slices.Clone(cfg.KeepWarmTitles)
			if body.Pinned != nil {
				index := slices.Index(cfg.KeepWarmTitles, body.Key)
				if *body.Pinned && index < 0 {
					if len(cfg.KeepWarmTitles) >= 200 {
						return errors.New("keep warm list is full")
					}
					cfg.KeepWarmTitles = append(cfg.KeepWarmTitles, body.Key)
				} else if !*body.Pinned && index >= 0 {
					cfg.KeepWarmTitles = slices.Delete(cfg.KeepWarmTitles, index, index+1)
				}
			}
			if body.Speculative != nil {
				cfg.SpeculativeWarming = "off"
				if *body.Speculative {
					cfg.SpeculativeWarming = "on"
				}
			}
			c.SetCachePolicy(cfg)
			return nil
		})
		if err != nil {
			http.Error(w, "Could not save warming preferences", 500)
			return
		}
		a.cachefill.Wake()
		w.WriteHeader(http.StatusNoContent)
	})
}
