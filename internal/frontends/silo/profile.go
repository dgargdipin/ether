package silo

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const profileKey = "silo.profile"

var profileSettings = map[string]string{
	"auto_skip_intro":             "playback.auto_skip_intro",
	"auto_skip_credits":           "playback.auto_skip_credits",
	"auto_skip_recap":             "playback.auto_skip_recap",
	"auto_play_next_preview":      "playback.auto_play_next_preview",
	"show_forced_subtitles":       "playback.show_forced_subtitles",
	"preferred_metadata_language": "catalog.metadata_language",
}

func defaults() map[string]any {
	return map[string]any{"avatar": "", "avatar_source": "none", "quality_preference": "auto", "language": "", "preferred_metadata_language": "", "auto_skip_intro": false, "auto_skip_credits": false, "auto_skip_recap": false, "auto_play_next_preview": false, "show_forced_subtitles": true, "max_playback_quality": ""}
}
func (i *instance) profileData(r *http.Request, v *frontend.Viewer) (map[string]any, error) {
	if i.host.Preferences == nil || i.host.TrackPreferences == nil || v.CreatedAt.IsZero() || v.UpdatedAt.IsZero() {
		return nil, errors.New("profile data unavailable")
	}
	p := defaults()
	raw, err := i.host.Preferences.Get(r.Context(), v, "profile", profileKey)
	if err == nil {
		if err = json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, frontend.ErrPreferencesNotFound) {
		return nil, err
	}
	if _, ok := i.host.Preferences.(frontend.VersionedPreferences); ok {
		for profileField, settingKey := range profileSettings {
			value, found, err := i.getSetting(r, v, settingKey, "profile", "")
			if err != nil {
				return nil, err
			}
			if found {
				var decoded any
				if err := json.Unmarshal(value.Value, &decoded); err != nil {
					return nil, err
				}
				if decoded == nil && profileField == "preferred_metadata_language" {
					decoded = ""
				}
				p[profileField] = decoded
			}
		}
	}
	tracks, err := i.host.TrackPreferences.Get(r.Context(), v)
	if err != nil {
		return nil, err
	}
	p["language"] = ""
	if len(tracks.AudioLanguages) > 0 {
		p["language"] = tracks.AudioLanguages[0]
	}
	if scoped, ok := i.host.TrackPreferences.(frontend.ScopedTrackPreferenceService); ok {
		_, _, height, _, _, err := scoped.GetScoped(r.Context(), v, frontend.TrackScope{})
		if err != nil {
			return nil, err
		}
		p["max_playback_quality"] = ""
		if height > 0 {
			p["max_playback_quality"] = strconv.Itoa(height) + "p"
		}
	}
	subtitle := ""
	if len(tracks.SubtitleLanguages) > 0 {
		subtitle = tracks.SubtitleLanguages[0]
	}
	mode := map[string]string{"off": "off", "forced-only": "forced_only", "always": "always", "foreign-only": "auto"}[tracks.SubtitleMode]
	if mode == "" {
		return nil, errors.New("unknown subtitle mode")
	}
	views := []string{}
	if i.host.Experience == nil {
		return nil, errors.New("libraries unavailable")
	}
	available, err := i.host.Experience.Views(r.Context(), v)
	if err != nil {
		return nil, err
	}
	for _, view := range available {
		wire, err := i.wireID(r.Context(), "library", view.ID)
		if err != nil {
			return nil, err
		}
		views = append(views, wire)
	}
	updated := v.UpdatedAt
	if stamp, ok := p["_updated_at"].(string); ok {
		if parsed, e := time.Parse(time.RFC3339Nano, stamp); e == nil && parsed.After(updated) {
			updated = parsed
		}
	}
	delete(p, "_updated_at")
	p["id"] = i.viewerWireID(r.Context(), v.ID)
	p["name"] = frontend.ViewerDisplayName(v)
	p["has_pin"] = false
	p["is_child"] = false
	p["is_primary"] = true
	rating := v.MaxContentRating
	if i.host.ViewerCapabilities != nil && i.host.ClientIP != nil {
		if ip, ok := i.host.ClientIP(r); ok {
			if info, e := i.host.ViewerCapabilities(r.Context(), v, device(r), ip); e == nil && info.MaxRating != nil {
				rating = *info.MaxRating
			}
		}
	}
	p["max_content_rating"] = rating
	p["max_advisory_age"] = nil
	p["require_advisory_age"] = false
	p["subtitle_language"] = subtitle
	p["subtitle_mode"] = mode
	p["library_restrictions_enabled"] = len(v.AllowedLibraries) > 0
	p["allowed_library_ids"] = views
	p["created_at"] = v.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z")
	p["updated_at"] = updated.UTC().Format("2006-01-02T15:04:05.000Z")
	return p, nil
}
func (i *instance) profiles(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	p, err := i.profileData(r, v)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	reply(w, 200, map[string]any{"items": []any{p}, "max_profiles": 1, "requests_allowed_supported": false, "avatar_upload_enabled": false, "max_advisory_age_supported": false, "require_advisory_age_supported": false})
}
func (i *instance) patchProfile(w http.ResponseWriter, r *http.Request) {
	v, credential, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if r.PathValue("id") != i.viewerWireID(r.Context(), v.ID) {
		notFound(w)
		return
	}
	var patch map[string]json.RawMessage
	if decode(r, &patch) != nil {
		http.Error(w, "Bad Request", 400)
		return
	}
	if _, changesPIN := patch["pin"]; changesPIN {
		unsupported(w, "Ether profile PINs are unavailable. Sign in with the profile’s Ether account.")
		return
	}
	_, err = i.profileData(r, v)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	preferences := defaults()
	raw, err := i.host.Preferences.Get(r.Context(), v, "profile", profileKey)
	if err == nil {
		err = json.Unmarshal(raw, &preferences)
	}
	if err != nil && !errors.Is(err, frontend.ErrPreferencesNotFound) {
		http.Error(w, "Unavailable", 503)
		return
	}
	tracks, err := i.host.TrackPreferences.Get(r.Context(), v)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	var maturity *string
	var maxHeight *int
	var audioLanguage *string
	profileUpdates := map[string]json.RawMessage{}
	tracksChanged := false
	for k, raw := range patch {
		switch k {
		case "max_content_rating":
			var value string
			if json.Unmarshal(raw, &value) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			maturity = &value
		case "subtitle_language":
			var value string
			if json.Unmarshal(raw, &value) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			if value == "" {
				tracks.SubtitleLanguages = nil
			} else if len(tracks.SubtitleLanguages) == 0 || tracks.SubtitleLanguages[0] != value {
				tracks.SubtitleLanguages = []string{value}
			}
			tracksChanged = true
		case "language":
			var value string
			if json.Unmarshal(raw, &value) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			audioLanguage = &value
		case "subtitle_mode":
			var value string
			if json.Unmarshal(raw, &value) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			mode, ok := map[string]string{"off": "off", "forced_only": "forced-only", "always": "always", "auto": "foreign-only"}[value]
			if !ok {
				http.Error(w, "Unsupported", 422)
				return
			}
			tracks.SubtitleMode = mode
			tracksChanged = true
		case "max_playback_quality":
			var quality *string
			if json.Unmarshal(raw, &quality) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			height := 0
			if quality != nil && *quality != "" {
				height = map[string]int{"1080p": 1080, "2160p": 2160}[*quality]
				if height == 0 {
					http.Error(w, "Unsupported", 422)
					return
				}
			}
			maxHeight = &height
		case "avatar", "quality_preference", "preferred_metadata_language", "auto_skip_intro", "auto_skip_credits", "auto_skip_recap", "auto_play_next_preview", "show_forced_subtitles":
			var value any
			if json.Unmarshal(raw, &value) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			switch defaults()[k].(type) {
			case string:
				if value == nil && (k == "avatar" || k == "preferred_metadata_language") {
					value = ""
				}
				if _, ok := value.(string); !ok {
					http.Error(w, "Bad Request", 400)
					return
				}
			case bool:
				if _, ok := value.(bool); !ok {
					http.Error(w, "Bad Request", 400)
					return
				}
			}
			preferences[k] = value
			if settingKey := profileSettings[k]; settingKey != "" {
				if k == "preferred_metadata_language" && value == "" {
					profileUpdates[settingKey] = json.RawMessage("null")
				} else {
					profileUpdates[settingKey], _ = json.Marshal(value)
				}
				if !settingDefinitions[settingKey].valid(profileUpdates[settingKey]) {
					http.Error(w, "Bad Request", 400)
					return
				}
			}
		default:
			http.Error(w, "Unsupported", 422)
			return
		}
	}
	if maturity != nil {
		if i.host.ViewerPolicy == nil || i.host.ViewerPolicy.SetMaxRating(r.Context(), v, *maturity) != nil {
			http.Error(w, "Forbidden", 403)
			return
		}
		v, err = i.host.Identity.Resolve(r.Context(), credential)
		if err != nil || v == nil {
			http.Error(w, "Unauthorized", 401)
			return
		}
	}
	if tracksChanged {
		if err = i.host.TrackPreferences.SetSubtitle(r.Context(), v, tracks.SubtitleLanguages, tracks.SubtitleMode); err != nil {
			http.Error(w, "Bad Request", 400)
			return
		}
	}
	if audioLanguage != nil {
		scoped, ok := i.host.TrackPreferences.(frontend.ScopedTrackPreferenceService)
		if !ok {
			http.Error(w, "Unavailable", 503)
			return
		}
		languages := []string{}
		if *audioLanguage != "" {
			languages = append(languages, *audioLanguage)
		}
		if scoped.SetAudio(r.Context(), v, languages) != nil {
			http.Error(w, "Bad Request", 400)
			return
		}
	}
	if maxHeight != nil {
		scoped, ok := i.host.TrackPreferences.(frontend.ScopedTrackPreferenceService)
		if !ok {
			http.Error(w, "Unavailable", 503)
			return
		}
		quality := "auto"
		if *maxHeight > 0 {
			quality = strconv.Itoa(*maxHeight) + "p"
		}
		if scoped.SetHeight(r.Context(), v, *maxHeight, quality) != nil {
			http.Error(w, "Unavailable", 503)
			return
		}
	}
	if service, ok := i.host.Preferences.(frontend.VersionedPreferences); ok {
		for key, value := range profileUpdates {
			if _, _, err := service.PutVersioned(r.Context(), v, settingsClient("profile", ""), key, value); err != nil {
				http.Error(w, "Unavailable", 503)
				return
			}
		}
	}
	preferences["_updated_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	encoded, err := json.Marshal(preferences)
	if err != nil || i.host.Preferences.Put(r.Context(), v, "profile", profileKey, encoded) != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	p, err := i.profileData(r, v)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	reply(w, 200, p)
}

func (i *instance) createProfile(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	problem(w, http.StatusConflict, siloProblemPrefix+"conflict", "Conflict", "Each Ether account has one profile. Additional accounts are managed by the server owner.")
}

func (i *instance) verifyProfilePIN(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if r.PathValue("id") != i.viewerWireID(r.Context(), v.ID) {
		notFound(w)
		return
	}
	unsupported(w, "Ether profile PINs are unavailable. Sign in with the profile’s Ether account.")
}
