package silo

import (
	"database/sql"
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
	updated := v.UpdatedAt
	advance := func(stamp string) {
		if parsed, err := time.Parse(time.RFC3339Nano, stamp); err == nil && parsed.After(updated) {
			updated = parsed
		}
	}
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
				advance(value.UpdatedAt)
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
		for key := range trackFields {
			if !profileTrackSetting(key) {
				continue
			}
			value, found, err := i.getSetting(r, v, key, "profile", "")
			if err != nil {
				return nil, err
			}
			if found {
				advance(value.UpdatedAt)
			}
		}
	}

	tracks, err := i.host.TrackPreferences.Get(r.Context(), v)
	if err != nil {
		return nil, err
	}
	p["language"] = firstLanguage(tracks.AudioLanguages)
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
	subtitle := firstLanguage(tracks.SubtitleLanguages)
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
	if stamp, ok := p["_updated_at"].(string); ok {
		advance(stamp)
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
	if i.host.Preferences == nil || i.host.TrackPreferences == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	var maturity *string
	edit := frontend.TrackPreferenceEdit{PreserveLanguages: true}
	profileUpdates := map[string]json.RawMessage{}
	blobUpdates := map[string]json.RawMessage{}
	for k, raw := range patch {
		switch k {
		case "max_content_rating":
			var value string
			if json.Unmarshal(raw, &value) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			maturity = &value
		case "subtitle_language", "language":
			var value string
			if json.Unmarshal(raw, &value) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			langs := languageList(value)
			if k == "language" {
				edit.Patch.AudioLanguages = &langs
			} else {
				edit.Patch.SubtitleLanguages = &langs
			}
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
			edit.Patch.SubtitleMode = &mode
		case "max_playback_quality":
			var quality *string
			if json.Unmarshal(raw, &quality) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			value := "auto"
			if quality != nil && *quality != "" {
				value = *quality
			}
			height, err := qualityHeight(value)
			if err != nil || (quality != nil && *quality != "" && height == 0) {
				http.Error(w, "Unsupported", 422)
				return
			}
			edit.Patch.MaxHeight, edit.Patch.PreferredQuality = &height, &value
			// The empty legacy projection is also how original quality is displayed.
			edit.PreserveQuality = quality != nil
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
			encoded, _ := json.Marshal(value)
			if settingKey := profileSettings[k]; settingKey != "" {
				if k == "preferred_metadata_language" && value == "" {
					profileUpdates[settingKey] = json.RawMessage("null")
				} else {
					profileUpdates[settingKey] = encoded
				}
				if !settingDefinitions[settingKey].valid(profileUpdates[settingKey]) {
					http.Error(w, "Bad Request", 400)
					return
				}
			} else {
				blobUpdates[k] = encoded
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
	ctx := r.Context()
	var prepare func(*sql.Tx) (func(), error)
	if edit.Patch.AudioLanguages != nil || edit.Patch.SubtitleLanguages != nil || edit.Patch.SubtitleMode != nil || edit.Patch.MaxHeight != nil {
		prepare, err = i.prepareTrackEdit(r, v, "profile", "", edit)
		if err != nil {
			http.Error(w, "Unavailable", 503)
			return
		}
	}
	var afterCommit func()
	if err := i.writePreferences(r, v, func(tx *sql.Tx, records frontend.PreferenceRecords) error {
		for key, value := range profileUpdates {
			if _, _, err := records.PutVersioned(ctx, v, settingsClient("profile", ""), key, value); err != nil {
				return err
			}
		}
		if len(blobUpdates) != 0 || prepare != nil {
			if err := updateProfileBlob(ctx, records, v, func(fields map[string]json.RawMessage) {
				for key, value := range blobUpdates {
					fields[key] = value
				}
			}); err != nil {
				return err
			}
		}
		if prepare != nil {
			var err error
			afterCommit, err = prepare(tx)
			return err
		}
		return nil
	}); err != nil {
		if errors.Is(err, frontend.ErrInvalidPreferences) {
			http.Error(w, "Bad Request", 400)
		} else {
			http.Error(w, "Unavailable", 503)
		}
		return
	}
	if afterCommit != nil {
		afterCommit()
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
