package mediabrowser

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// A nil field was omitted. An empty list, empty language, or false flag
// explicitly replaces the previously saved value.
type userConfigurationPatch struct {
	orderedViews, latestItemsExcludes, myMediaExcludes *[]string
	hidePlayedInLatest                                 *bool
	subtitleMode                                       *string
	subtitleLanguages                                  []string
}

func parseUserConfiguration(object map[string]any) (userConfigurationPatch, error) {
	var patch userConfigurationPatch
	for key, dest := range map[string]**[]string{
		"OrderedViews": &patch.orderedViews, "LatestItemsExcludes": &patch.latestItemsExcludes, "MyMediaExcludes": &patch.myMediaExcludes,
	} {
		raw, present := object[key]
		if !present {
			continue
		}
		items, ok := raw.([]any)
		if !ok {
			return patch, frontend.ErrInvalidPreferences
		}
		list := make([]string, 0, len(items))
		for _, item := range items {
			text, ok := item.(string)
			if !ok || len(text) > 128 {
				return patch, frontend.ErrInvalidPreferences
			}
			list = append(list, text)
		}
		*dest = &list
	}
	if raw, present := object["HidePlayedInLatest"]; present {
		value, ok := raw.(bool)
		if !ok {
			return patch, frontend.ErrInvalidPreferences
		}
		patch.hidePlayedInLatest = &value
	}

	if raw, present := object["SubtitleMode"]; present {
		text, ok := raw.(string)
		value, known := etherSubtitleMode(text)
		if !ok || !known {
			return patch, errBadSubtitle
		}
		patch.subtitleMode = &value
	}
	if raw, present := object["SubtitleLanguagePreference"]; present {
		text, ok := raw.(string)
		if !ok {
			return patch, errBadSubtitle
		}
		languages, err := parseSubtitleLanguages(text)
		if err != nil {
			return patch, err
		}
		patch.subtitleLanguages = languages
	}
	return patch, nil
}

func (p userConfigurationPatch) hasHome() bool {
	return p.orderedViews != nil || p.latestItemsExcludes != nil || p.myMediaExcludes != nil || p.hidePlayedInLatest != nil
}

func (p userConfigurationPatch) hasSubtitle() bool {
	return p.subtitleMode != nil || p.subtitleLanguages != nil
}

func (p userConfigurationPatch) updateSubtitle(prefs *frontend.TrackPreferences) {
	if p.subtitleMode != nil {
		prefs.SubtitleMode = *p.subtitleMode
	}
	if p.subtitleLanguages == nil {
		return
	}
	// A single-slot client echoing the first language keeps the full list.
	current := prefs.SubtitleLanguages
	if len(p.subtitleLanguages) == 1 && len(current) > 1 && strings.EqualFold(p.subtitleLanguages[0], current[0]) {
		return
	}
	prefs.SubtitleLanguages = p.subtitleLanguages
}

func (p userConfigurationPatch) updateHome(current json.RawMessage) (json.RawMessage, error) {
	saved := make(map[string]any)
	if current != nil {
		dec := json.NewDecoder(bytes.NewReader(current))
		dec.UseNumber()
		if !json.Valid(current) || dec.Decode(&saved) != nil || saved == nil {
			return nil, frontend.ErrInvalidPreferences
		}
	}
	if p.orderedViews != nil {
		saved["OrderedViews"] = *p.orderedViews
	}
	if p.latestItemsExcludes != nil {
		saved["LatestItemsExcludes"] = *p.latestItemsExcludes
	}
	if p.myMediaExcludes != nil {
		saved["MyMediaExcludes"] = *p.myMediaExcludes
	}
	if p.hidePlayedInLatest != nil {
		saved["HidePlayedInLatest"] = *p.hidePlayedInLatest
	}
	return json.Marshal(saved)
}

func (i *instance) saveUserConfiguration(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		if errors.Is(err, errViewerScope) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var object map[string]any
	if decode(r, &object) != nil || object == nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	patch, err := parseUserConfiguration(object)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if err = i.updateUserConfiguration(r, v, patch); err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) updateUserConfiguration(r *http.Request, v *frontend.Viewer, patch userConfigurationPatch) error {
	ctx := r.Context()
	switch {
	case patch.hasHome() && patch.hasSubtitle():
		prefs, ok := i.host.Preferences.(frontend.PreferencesWithSubtitles)
		if !ok {
			return frontend.ErrNotAvailable
		}
		return prefs.UpdateWithSubtitles(ctx, v, userConfigClient, userConfigKey, patch.updateHome, patch.updateSubtitle)
	case patch.hasHome():
		prefs, ok := i.host.Preferences.(frontend.UpdatingPreferences)
		if !ok {
			return frontend.ErrNotAvailable
		}
		return prefs.Update(ctx, v, userConfigClient, userConfigKey, patch.updateHome)
	case patch.hasSubtitle():
		if i.host.TrackPreferences == nil {
			return frontend.ErrNotAvailable
		}
		prefs, err := i.host.TrackPreferences.Get(ctx, v)
		if err != nil {
			return err
		}
		patch.updateSubtitle(&prefs)
		return i.host.TrackPreferences.SetSubtitle(ctx, v, prefs.SubtitleLanguages, prefs.SubtitleMode)
	default:
		return nil
	}
}
