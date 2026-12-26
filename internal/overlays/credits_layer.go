package overlays

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

func (v Settings) hasCreditsLayer() bool {
	if v.Canvas == nil {
		return false
	}
	_, ok := v.Canvas.Objects["credits"]
	return ok
}

func (v Settings) showsCreditsLayer() bool {
	p := v.Canvas.objectPlacement("credits")
	return v.hasCreditsLayer() && !p.Hidden && (p.Opacity == nil || *p.Opacity > 0)
}

// Checks both the base design and the active scoped designs.
func (v Settings) usesCredits(local bool) bool {
	uses := func(cfg Settings) bool {
		return cfg.Enabled && cfg.showsCreditsLayer() && (!local || cfg.CreditsLocal)
	}
	if uses(v) {
		return true
	}
	for _, rule := range v.Rules {
		if uses(ResolveSettings(v, rule.Library, rule.Client)) {
			return true
		}
	}
	return false
}

func (s *Service) DetectsPlayedCredits(ctx context.Context) bool {
	cfg, err := s.Settings(ctx)
	return err == nil && cfg.usesCredits(true)
}

type creditsPageKey struct{}

// WithArtworkCredits prepares evidence for an authorized single-image request.
// Grid callers prepare their movies together through WithTitlePage.
func (s *Service) WithArtworkCredits(ctx context.Context, t *core.Title) context.Context {
	if s.o.CreditsPage == nil || t == nil || t.Type != core.TypeMovie {
		return ctx
	}
	ctx = s.WithSettingsSnapshot(ctx)
	cfg, err := s.resolvedSettings(ctx)
	if err != nil {
		return ctx
	}
	return s.withCreditsPage(ctx, cfg, []core.Title{*t})
}

func (s *Service) withCreditsPage(ctx context.Context, cfg Settings, titles []core.Title) context.Context {
	if s.o.CreditsPage == nil || !cfg.Enabled || !cfg.showsCreditsLayer() {
		return ctx
	}
	prev, _ := ctx.Value(creditsPageKey{}).(map[core.RatingKey]core.CreditsEvidence)
	var keys []core.RatingKey
	for _, title := range titles {
		if _, ok := prev[title.Key]; !ok && title.Type == core.TypeMovie {
			keys = append(keys, title.Key)
		}
	}
	if len(keys) == 0 {
		return ctx
	}
	page, err := s.o.CreditsPage(ctx, keys)
	if err != nil {
		return ctx
	}
	for key, evidence := range prev {
		page[key] = evidence
	}
	return context.WithValue(ctx, creditsPageKey{}, page)
}

func creditsFromTitle(t *core.Title) core.CreditsEvidence {
	evidence := core.CreditsEvidence{Played: t.PlayedCreditsScene}
	for _, word := range t.Keywords {
		switch strings.ToLower(strings.TrimSpace(word)) {
		case "duringcreditsstinger":
			evidence.Mid = true
		case "aftercreditsstinger":
			evidence.Post = true
		}
	}
	return evidence
}

func creditsScene(evidence core.CreditsEvidence, usePlayed bool) string {
	switch {
	case evidence.Mid && evidence.Post:
		return "both"
	case evidence.Mid:
		return "mid"
	case evidence.Post:
		return "post"
	case usePlayed:
		return evidence.Played
	default:
		return ""
	}
}

func creditsLabel(scene, lang string) string {
	var text extend.Text
	switch scene {
	case "mid":
		text = extend.T("Mid-credits")
	case "post":
		text = extend.T("Post-credits")
	case "both":
		text = extend.T("Mid- and post-credits")
	case "unknown":
		text = extend.T("Credits scene")
	default:
		return ""
	}
	return localizeCredits(text, lang)
}

func localizeCredits(text extend.Text, lang string) string {
	return rowtext.Template(text.Source).Render(rowtext.Locale(lang), text.Source)
}

func creditsLayerReport(t *core.Title, cfg Settings, label, lang string) LayerReport {
	report := LayerReport{Key: "credits", State: "off", Labels: []string{}}
	switch {
	case !cfg.Enabled || !cfg.showsCreditsLayer():
		report.Reason = localizeCredits(extend.T("Layer switched off"), lang)
	case t.Type != core.TypeMovie:
		report.State = "unavailable"
		report.Reason = localizeCredits(extend.T("Credits badges are only for movies"), lang)
	case label == "":
		report.State = "unavailable"
		report.Reason = localizeCredits(extend.T("No credits scene found"), lang)
	default:
		report.State = "ready"
		report.Labels = []string{label}
		report.Reason = localizeCredits(extend.T("Credits scene found"), lang)
	}
	return report
}

// The on-disk style generation also has to exclude switches that only affect evidence.
func creditsVisualStyle(cfg Settings, raw string) string {
	if !strings.Contains(raw, `"creditsLocal"`) {
		return raw
	}
	cfg.CreditsLocal = false
	cfg.Rules = append([]StyleRule(nil), cfg.Rules...)
	for i := range cfg.Rules {
		cfg.Rules[i].Override.CreditsLocal = nil
	}
	cfg.CustomPresets = append([]Preset(nil), cfg.CustomPresets...)
	for i := range cfg.CustomPresets {
		cfg.CustomPresets[i].Override.CreditsLocal = nil
	}
	pixels, _ := json.Marshal(cfg)
	return string(pixels)
}
