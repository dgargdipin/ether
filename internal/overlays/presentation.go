package overlays

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	ratingkit "github.com/braedonsaunders/ether/internal/frontend/kit/ratings"
	"github.com/braedonsaunders/ether/internal/ratings"
)

// LayerReport describes exactly why a layer is or isn't present in the rendered
// poster. The designer and production compositor share this evaluation.
type LayerReport struct {
	Key      string   `json:"key"`
	State    string   `json:"state"` // ready, unavailable, off, overflow
	Labels   []string `json:"labels"`
	Reason   string   `json:"reason"`
	Overflow []string `json:"overflow,omitempty"`
}
type Presentation struct {
	Labels           []string      `json:"labels"`
	Layers           []LayerReport `json:"layers"`
	EpisodeBadgesOff bool          `json:"episodeBadgesOff,omitempty"`
}

func (s *Service) Inspect(ctx context.Context, u *core.User, t *core.Title) (Presentation, error) {
	cfg, err := s.Settings(ctx)
	if err != nil {
		return Presentation{}, err
	}
	return s.presentation(ctx, u, t, cfg), nil
}

const maxPosterLabels = 6

func episodeBadgesOff(t *core.Title, cfg Settings) bool {
	return t.Type == core.TypeEpisode && !cfg.BadgesOnEpisodes()
}

func (s *Service) presentation(ctx context.Context, u *core.User, t *core.Title, cfg Settings) Presentation {
	if episodeBadgesOff(t, cfg) {
		return posterPlan(t, cfg, time.Time{}, Facts{}, nil, nil, nil)
	}
	var f Facts
	if cfg.Enabled && (cfg.Status || cfg.Quality) {
		if s.o.FactsFor != nil {
			f = s.o.FactsFor(ctx, u, t, cfg.Status, cfg.Quality)
		} else if s.o.Facts != nil {
			f = s.o.Facts(ctx, u, t)
		}
	}
	var scores []ratings.Badge
	if cfg.Enabled && cfg.Ratings {
		scores = s.posterRatings(ctx, t)
	}
	sets := s.PluginBadgeSets(ctx)
	var pluginLabels map[string][]string
	if cfg.Enabled && len(sets) > 0 {
		pluginLabels = s.pluginBadgeLabelsForTitle(ctx, t, cfg, sets)
	}
	return posterPlan(t, cfg, s.o.Now(), f, scores, sets, pluginLabels)
}

func posterPlan(t *core.Title, cfg Settings, now time.Time, f Facts, scores []ratings.Badge, pluginSets []PluginBadgeSet, pluginLabels map[string][]string) Presentation {
	out := Presentation{Labels: []string{}, Layers: []LayerReport{}, EpisodeBadgesOff: episodeBadgesOff(t, cfg)}
	enabled := cfg.Enabled && !out.EpisodeBadgesOff
	add := func(key string, on bool, labels []string, ready, missing string) {
		l := LayerReport{Key: key, State: "off", Labels: []string{}, Reason: "Layer switched off"}
		switch {
		case out.EpisodeBadgesOff:
			l.Reason = "Episode badges are off"
		case !cfg.Enabled:
			l.Reason = "Ether posters switched off"
		case on:
			l.State = "unavailable"
			l.Reason = missing
			for _, label := range labels {
				label = strings.Map(func(r rune) rune {
					if r < 32 {
						return -1
					}
					return r
				}, label)
				if len(out.Labels) == maxPosterLabels {
					l.Overflow = append(l.Overflow, label)
					continue
				}
				l.Labels = append(l.Labels, label)
				out.Labels = append(out.Labels, label)
			}
			if len(l.Labels) > 0 {
				l.State = "ready"
				l.Reason = ready
			} else if len(l.Overflow) > 0 {
				l.State = "overflow"
				l.Reason = "No room on the poster"
			}
		}
		out.Layers = append(out.Layers, l)
	}
	var status []string
	if enabled && cfg.Status {
		switch {
		case f.NewSeason:
			status = append(status, "NEW SEASON")
		case f.NewEpisode:
			status = append(status, "NEW EPISODE")
		case (t.Type == core.TypeMovie || t.Type == core.TypeShow) && !t.Released.IsZero() && !t.Released.After(now) && now.Sub(t.Released) < 30*24*time.Hour:
			status = append(status, "NEW RELEASE")
		}
		// Returning Series is a broad lifecycle status, not evidence of a recent
		// release. Never turn it into a time-sensitive badge.
		if !f.LastChance.IsZero() && f.LastChance.After(now) {
			status = append(status, "LEAVING ROW "+f.LastChance.Format("02 Jan"))
		}
	}
	add("status", cfg.Status, status, "Recent releases, unwatched episodes or a scheduled row expiry", "No recent release or unwatched new episode")
	var quality []string
	if enabled && cfg.Quality {
		var q []string
		if f.Width > 0 || f.Height > 0 {
			label := "SD"
			if core.ResolutionTier(f.Width, f.Height) >= 720 {
				label = core.ResolutionLabel(f.Width, f.Height)
			}
			q = append(q, label)
		}
		if f.DolbyVision {
			q = append(q, "DV")
		} else if f.HDR {
			q = append(q, "HDR")
		}
		if f.Atmos {
			q = append(q, "ATMOS")
		}
		if len(q) > 0 {
			quality = append(quality, "PLAYED "+strings.Join(q, " · "))
		}
	}
	add("quality", cfg.Quality, quality, "Verified from this viewer's playback within 30 days; the next release may differ", "No verified playback yet; release-name guesses are excluded")
	var ratingLabels []string
	ratingsReason := "Source-labelled catalogue or cached provider scores"
	if enabled && cfg.Ratings {
		ratingLabels, ratingsReason = formatRatings(scores, cfg)
	}
	add("ratings", cfg.Ratings, ratingLabels, ratingsReason, "No rated votes yet; optional rating providers can add more sources")
	var details []string
	if enabled && cfg.Details {
		var parts []string
		if t.Year > 0 {
			parts = append(parts, fmt.Sprint(t.Year))
		}
		if t.Runtime > 0 {
			parts = append(parts, fmt.Sprintf("%dm", int(t.Runtime/time.Minute)))
		}
		if t.ContentRating != "" {
			parts = append(parts, t.ContentRating)
		}
		if len(parts) > 0 {
			details = append(details, strings.Join(parts, " · "))
		}
	}
	add("details", cfg.Details, details, "Year, runtime and content rating from the catalogue", "No catalogue details available")
	for _, ps := range pluginSets {
		layerKey := ps.LayerKey
		if layerKey == "" {
			layerKey = "plugin:" + ps.PluginID + ":" + ps.Key
		}
		on := !cfg.IsBadgeSetDisabled(ps.PluginID, ps.Key)
		setLabel := ps.Label
		if setLabel == "" {
			setLabel = ps.Key
		}
		pluginName := ps.PluginName
		if pluginName == "" {
			pluginName = ps.PluginID
		}
		readyReason := fmt.Sprintf("%s badges from %s", setLabel, pluginName)
		if ps.Description != "" {
			readyReason = fmt.Sprintf("%s (%s): %s", setLabel, pluginName, ps.Description)
		}
		missingReason := fmt.Sprintf("No %s badges pushed for this title by %s", setLabel, pluginName)
		add(layerKey, on, pluginLabels[layerKey], readyReason, missingReason)
	}
	return out
}

func formatRatings(selected []ratings.Badge, cfg Settings) ([]string, string) {
	if cfg.RatingStyle == "combined" {
		if len(selected) == 0 {
			return nil, "Combined score from selected rating sources"
		}
		var sum float64
		parts := make([]string, 0, len(selected))
		for _, b := range selected {
			sum += (b.Value / b.Scale) * 10
			parts = append(parts, fmt.Sprintf("%s %.1f/%.0f", strings.ToUpper(b.Source), b.Value, b.Scale))
		}
		combined := fmt.Sprintf("%.1f", sum/float64(len(selected)))
		return []string{combined}, fmt.Sprintf("Combined %s from %s", combined, strings.Join(parts, ", "))
	}
	scores := make([]string, 0, len(selected))
	for _, b := range selected {
		label := fmt.Sprintf("%s %.1f", strings.ToUpper(b.Source), b.Value)
		if !cfg.HideDenominator {
			label += fmt.Sprintf("/%.0f", b.Scale)
		}
		scores = append(scores, label)
	}
	return scores, "Source-labelled catalogue or cached provider scores"
}

// posterRatings honors the selected sources in slot order, rather than provider
// response order. None disables a slot; a missing selected source only falls
// back to the honestly labelled catalogue score when the owner permits it.
func (s *Service) posterRatings(ctx context.Context, t *core.Title) []ratings.Badge {
	catalogue := ratingkit.CatalogueBadge(t)
	var cfg ratings.Settings
	var badges []ratings.Badge
	if s.o.Ratings != nil {
		ctx = s.o.Ratings.WithSettingsSnapshot(ctx)
		var err error
		cfg, err = s.o.Ratings.Settings(ctx)
		if err != nil {
			return nil
		}
		if cfg.Enabled {
			badges, err = s.o.Ratings.Cached(ctx, t)
			if err != nil {
				return nil
			}
		}
	}
	if !cfg.Enabled {
		if catalogue != nil {
			return []ratings.Badge{*catalogue}
		}
		return nil
	}
	badges = ratings.CanonicalBadges(badges)
	var out []ratings.Badge
	for _, source := range []string{cfg.Critic, cfg.Audience} {
		badge, _ := ratingkit.ResolveSlot(source, cfg.Missing, badges, catalogue)
		if badge != nil && (len(out) == 0 || out[0].Source != badge.Source) {
			out = append(out, *badge)
		}
	}
	return out
}
