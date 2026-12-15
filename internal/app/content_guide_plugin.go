package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/safety"
)

const parentsGuidePluginID = "community.parentsguide"

func (a *App) parentsGuideDetailRoute(ctx context.Context) (string, bool) {
	if a == nil || a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return "", false
	}
	record, err := a.pluginsRT.mgr.Get(ctx, parentsGuidePluginID)
	if err != nil || !record.Enabled || record.Manifest.Ether == nil || !record.Manifest.HasCapability(plugins.CapUI) {
		return "", false
	}
	for _, slot := range record.Manifest.Ether.Contributes.Slots {
		if slot.Slot == "title.detail" && slot.Route != "" {
			return slot.Route, true
		}
	}
	return "", false
}

// contentGuideCategories asks only the installed plugin's persisted cache.
// The cacheOnly flag is a contract: the plugin must never contact a provider
// on this playback path.
func (a *App) contentGuideCategories(ctx context.Context, title *core.Title) ([]safety.GuideSeverity, bool, bool) {
	route, available := a.parentsGuideDetailRoute(ctx)
	if !available || title == nil || a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return nil, false, available
	}
	query := map[string]string{"type": string(title.Type), "cacheOnly": "true"}
	if title.IDs.IMDB != "" {
		query["imdbId"] = title.IDs.IMDB
	}
	if title.IDs.TMDB > 0 {
		query["tmdbId"] = strconv.FormatInt(title.IDs.TMDB, 10)
	}
	if query["imdbId"] == "" && query["tmdbId"] == "" {
		return nil, false, true
	}
	callCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	resp, err := a.pluginsRT.mgr.Call(callCtx, parentsGuidePluginID, plugins.Request{Method: http.MethodGet, Path: route, Query: query})
	if err != nil || resp.Status < 200 || resp.Status >= 300 || len(resp.Body) == 0 {
		return nil, false, true
	}
	var payload struct {
		Detail *struct {
			Categories []struct {
				Key      string `json:"key"`
				Severity string `json:"severity"`
			} `json:"categories"`
		} `json:"detail"`
	}
	if json.Unmarshal(resp.Body, &payload) != nil || payload.Detail == nil || len(payload.Detail.Categories) == 0 {
		return nil, false, true
	}
	knownLevels := map[string]bool{"none": true, "mild": true, "moderate": true, "severe": true, "unknown": true}
	categories := make([]safety.GuideSeverity, 0, len(payload.Detail.Categories))
	for _, category := range payload.Detail.Categories {
		key := strings.ToLower(strings.TrimSpace(category.Key))
		if !containsString(safety.GuideCategories, key) {
			continue
		}
		level := strings.ToLower(strings.TrimSpace(category.Severity))
		if !knownLevels[level] {
			level = "unknown"
		}
		categories = append(categories, safety.GuideSeverity{Category: key, Severity: level})
	}
	return categories, len(categories) > 0, true
}

func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
