package silo

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/language"
)

// settingsManifestRevision is the pinned Silo settings contract revision.
// Clients filter definitions against this number, so a lower advertisement
// hides every key introduced after it.
const settingsManifestRevision = 24

// settingDefinition records one settings-contract key. since is the contract
// revision that introduced it. numeric marks an enum whose choices are integers.
type settingDefinition struct {
	kind, defaultJSON      string
	scopes, choices        []string
	nullable, numeric      bool
	since                  int
	minimum, maximum       float64
	hasMinimum, hasMaximum bool
}

func (d settingDefinition) contractRevision() int64 {
	if d.since > 0 {
		return int64(d.since)
	}
	return 1
}

func (i *instance) settingsRoutes() error {
	for _, route := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{"GET", "/api/v2/settings/contract/capabilities", i.settingsCapabilities},
		{"GET", "/api/v2/settings/contract", i.settingsContract},
		{"GET", "/api/v2/settings/overlay-config", i.settingsOverlayConfig},
		{"GET", "/api/v2/settings/values/effective", i.settingValues},
		{"PUT", "/api/v2/settings/values/{key}", i.settingWrite},
		{"DELETE", "/api/v2/settings/values/{key}", i.settingWrite},
	} {
		if err := i.router.Handle(route.method, route.path, route.handler); err != nil {
			return err
		}
	}
	return nil
}

// settingsOverlayConfig supplies this surface's presentation defaults when
// the viewer has not saved an overlay or quick-action preference.
func (i *instance) settingsOverlayConfig(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	reply(w, http.StatusOK, map[string]any{
		"enabled": true, "defaults": nil,
		"quick_actions_enabled": false, "quick_actions_default": "both",
	})
}

type storedSetting struct {
	Value     json.RawMessage `json:"value"`
	Revision  int64           `json:"revision"`
	UpdatedAt string          `json:"updated_at"`
}

func settingsClient(scope, id string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + id))
	return "settings-" + hex.EncodeToString(sum[:])
}

func (d settingDefinition) acceptsScope(scope string) bool {
	for _, s := range d.scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// settingInteger accepts all JSON number spellings of a whole number.
func settingInteger(raw json.RawMessage) (int64, error) {
	var number *float64
	if err := json.Unmarshal(raw, &number); err != nil {
		return 0, err
	}
	if number == nil || math.Trunc(*number) != *number || *number < math.MinInt64 || *number >= -float64(math.MinInt64) {
		return 0, errors.New("expected an integer")
	}
	return int64(*number), nil
}

func (d settingDefinition) normalizeInteger(raw json.RawMessage) (json.RawMessage, error) {
	if (d.kind != "integer" && !d.numeric) || string(raw) == "null" {
		return raw, nil
	}
	value, err := settingInteger(raw)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(strconv.FormatInt(value, 10)), nil
}

func (d settingDefinition) valid(raw json.RawMessage) bool {
	if string(raw) == "null" {
		return d.nullable
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	switch d.kind {
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "integer":
		n, err := settingInteger(raw)
		return err == nil && (!d.hasMinimum || float64(n) >= d.minimum) && (!d.hasMaximum || float64(n) <= d.maximum)
	case "number":
		v, ok := value.(float64)
		return ok && !math.IsInf(v, 0) && (!d.hasMinimum || v >= d.minimum) && (!d.hasMaximum || v <= d.maximum)
	case "string":
		_, ok := value.(string)
		return ok
	case "language_tag":
		v, ok := value.(string)
		if !ok {
			return false
		}
		return language.Valid(v)
	case "enum":
		if d.numeric {
			v, err := settingInteger(raw)
			if err != nil {
				return false
			}
			text := strconv.FormatInt(v, 10)
			for _, choice := range d.choices {
				if choice == text {
					return true
				}
			}
			return false
		}
		v, ok := value.(string)
		if !ok {
			return false
		}
		for _, choice := range d.choices {
			if choice == v {
				return true
			}
		}
		return false
	case "object":
		_, ok := value.(map[string]any)
		return ok
	default:
		return false
	}
}

func (i *instance) settingsCapabilities(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if _, ok := i.host.Preferences.(frontend.VersionedPreferences); !ok {
		http.Error(w, "Unavailable", 503)
		return
	}
	if _, ok := i.host.TrackPreferences.(frontend.ScopedTrackPreferenceService); !ok {
		http.Error(w, "Unavailable", 503)
		return
	}
	_, etag := settingsContractDocument()
	reply(w, 200, map[string]any{"revision": "ether-settings-" + strconv.Itoa(settingsManifestRevision) + "-" + strings.Trim(etag, `"`), "state": "available", "allowed": true, "api_version": 1, "manifest_revision": settingsManifestRevision, "contract_etag": etag, "definition_count": len(settingDefinitions), "scopes": []string{"profile", "profile_client", "profile_device", "profile_library", "profile_series"}, "client_families": []string{"tv", "mobile", "tablet", "desktop", "web"}, "supports_batched_effective": true, "supports_idempotent_writes": false, "supports_atomic_shortcuts": false, "supports_device_rename": false})
}

func settingsContractDocument() (map[string]any, string) {
	defs := make([]any, 0, len(settingDefinitions))
	keys := make([]string, 0, len(settingDefinitions))
	for key := range settingDefinitions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		d := settingDefinitions[key]
		var value any
		_ = json.Unmarshal([]byte(d.defaultJSON), &value)
		schema := map[string]any{"type": d.kind, "nullable": d.nullable}
		if d.hasMinimum {
			schema["minimum"] = d.minimum
		}
		if d.hasMaximum {
			schema["maximum"] = d.maximum
		}
		if len(d.choices) > 0 {
			values := make([]any, 0, len(d.choices))
			for _, choice := range d.choices {
				var encoded any = choice
				if d.numeric {
					n, err := strconv.Atoi(choice)
					if err != nil {
						continue
					}
					encoded = n
				}
				values = append(values, map[string]any{"value": encoded})
			}
			schema["values"] = values
		}
		order := []string{}
		for _, scope := range []string{"profile_device", "profile_series", "profile_library", "profile_client", "profile", "account"} {
			if d.acceptsScope(scope) {
				order = append(order, scope)
			}
		}
		order = append(order, "default")
		persistence := "remote"
		if d.acceptsScope("client_local") {
			persistence = "client_local"
			order = []string{"client_local", "default"}
		}
		defs = append(defs, map[string]any{"key": key, "persistence": persistence, "allowed_scopes": d.scopes, "resolution_order": order, "default_value": value, "value_schema": schema})
	}
	doc := map[string]any{"api_version": 1, "revision": settingsManifestRevision, "definitions": defs, "option_sets": map[string]any{}}
	raw, _ := json.Marshal(doc)
	sum := sha256.Sum256(raw)
	return doc, `"` + hex.EncodeToString(sum[:]) + `"`
}

func (i *instance) settingsContract(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	doc, etag := settingsContractDocument()
	w.Header().Set("ETag", etag)
	reply(w, 200, doc)
}

func (i *instance) settingScope(r *http.Request, viewer *frontend.Viewer, scope string) (string, bool) {
	q := r.URL.Query()
	if p := q.Get("profile_id"); p != "" && p != i.viewerWireID(r.Context(), viewer.ID) {
		return "", false
	}
	switch scope {
	case "account", "profile":
		return "", true
	case "profile_device":
		id := device(r).ID
		return id, id != "" && len(id) <= 128
	case "profile_client":
		id := r.Header.Get("X-Silo-Client-Family")
		switch id {
		case "tv", "mobile", "tablet", "desktop", "web":
			return id, true
		}
		return "", false
	case "profile_library":
		id := q.Get("library_id")
		if id == "" {
			id = q.Get("library_ids")
		}
		id, err := i.nativeID(r.Context(), "library", id)
		if err != nil || i.host.Experience == nil {
			return "", false
		}
		views, err := i.host.Experience.Views(r.Context(), viewer)
		if err != nil {
			return "", false
		}
		for _, view := range views {
			if view.ID == id {
				return id, true
			}
		}
		return "", false
	case "profile_series":
		id := q.Get("series_id")
		if id == "" {
			id = q.Get("series_ids")
		}
		key, err := ids.ParseRatingKeyGUID(id)
		if err != nil || !ids.IsSeries(key) || i.host.Experience == nil {
			return "", false
		}
		_, err = i.host.Experience.Item(r.Context(), frontend.ItemRequest{Viewer: viewer, Device: device(r), Key: key})
		return id, err == nil
	default:
		return "", false
	}
}

func settingTrackScope(r *http.Request, i *instance, v *frontend.Viewer) frontend.TrackScope {
	scope := frontend.TrackScope{Device: device(r).ID}
	if id, ok := i.settingScope(r, v, "profile_library"); ok {
		scope.Library = id
	}
	if id, ok := i.settingScope(r, v, "profile_series"); ok {
		if key, err := ids.ParseRatingKeyGUID(id); err == nil {
			scope.Series = strconv.FormatInt(int64(key), 10)
		}
	}
	return scope
}

var trackFields = map[string]string{
	"playback.audio_language":      "audio",
	"playback.subtitle_language":   "subtitle",
	"playback.subtitle_mode":       "subtitle_mode",
	"playback.subtitle_appearance": "appearance",
	"playback.max_bitrate_kbps":    "bitrate",
	"playback.preferred_quality":   "height",
}

func profileTrackSetting(key string) bool {
	switch trackFields[key] {
	case "audio", "subtitle", "subtitle_mode", "height":
		return true
	default:
		return false
	}
}

func trackField(key string) bool { return trackFields[key] != "" }

func firstLanguage(languages []string) string {
	if len(languages) != 0 {
		return languages[0]
	}
	return ""
}

func languageList(value string) []string {
	if value == "" {
		return nil
	}
	return []string{value}
}

func qualityHeight(quality string) (int, error) {
	if quality == "auto" || quality == "original" || quality == "" {
		return 0, nil
	}
	if !settingDefinitions["playback.preferred_quality"].valid(json.RawMessage(strconv.Quote(quality))) {
		return 0, frontend.ErrInvalidPreferences
	}
	return strconv.Atoi(strings.TrimSuffix(quality, "p"))
}

func trackTarget(scope, id string) (string, string, error) {
	switch scope {
	case "profile":
		return "profile", "", nil
	case "profile_device":
		return "device", id, nil
	case "profile_library":
		return "library", id, nil
	case "profile_series":
		key, err := ids.ParseRatingKeyGUID(id)
		return "series", strconv.FormatInt(int64(key), 10), err
	default:
		return "", "", frontend.ErrInvalidPreferences
	}
}

func settingTrackEdit(key string, raw json.RawMessage, reset bool) (frontend.TrackPreferenceEdit, error) {
	edit := frontend.TrackPreferenceEdit{PreserveLanguages: !reset, PreserveMode: !reset}
	patch := &edit.Patch
	switch trackFields[key] {
	case "audio", "subtitle":
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return edit, err
		}
		languages := languageList(value)
		if trackFields[key] == "audio" {
			patch.AudioLanguages = &languages
		} else {
			patch.SubtitleLanguages = &languages
		}
	case "subtitle_mode":
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return edit, err
		}
		mode, ok := siloSubtitleMode(value)
		if !ok {
			return edit, frontend.ErrInvalidPreferences
		}
		patch.SubtitleMode = &mode
	case "appearance":
		if reset {
			raw = nil
		}
		patch.SubtitleAppearance = &raw
	case "bitrate":
		bitrate := 0
		if string(raw) != "null" {
			value, err := settingInteger(raw)
			if err != nil {
				return edit, err
			}
			bitrate = int(value)
		}
		patch.MaxBitrateKbps = &bitrate
	case "height":
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return edit, err
		}
		height, err := qualityHeight(value)
		if err != nil {
			return edit, err
		}
		patch.MaxHeight, patch.PreferredQuality = &height, &value
	default:
		return edit, frontend.ErrInvalidPreferences
	}
	return edit, nil
}

func (i *instance) prepareTrackEdit(r *http.Request, v *frontend.Viewer, scope, id string, edit frontend.TrackPreferenceEdit) (func(*sql.Tx) (func(), error), error) {
	svc, ok := i.host.TrackPreferences.(frontend.TransactionalTrackPreferences)
	if !ok {
		return nil, errors.New("transactional track preferences unavailable")
	}
	return svc.PrepareTrackEdit(r.Context(), v, scope, id, edit)
}

func (i *instance) writePreferences(r *http.Request, v *frontend.Viewer, write func(*sql.Tx, frontend.PreferenceRecords) error) error {
	service, ok := i.host.Preferences.(frontend.PreferenceTransactions)
	if !ok {
		return errors.New("preference transactions unavailable")
	}
	for attempt := 0; attempt < 16; attempt++ {
		err := service.TransactPreferences(r.Context(), v, write)
		if !errors.Is(err, frontend.ErrPreferenceWriteConflict) {
			return err
		}
	}
	return frontend.ErrPreferenceWriteConflict
}

func profileSettingField(key string) string {
	for field, setting := range profileSettings {
		if setting == key {
			return field
		}
	}
	return ""
}

func profileBlob(raw json.RawMessage, err error) (map[string]json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if errors.Is(err, frontend.ErrPreferencesNotFound) {
		return fields, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, frontend.ErrInvalidPreferences
	}
	return fields, nil
}

func updateProfileBlob(ctx context.Context, records frontend.PreferenceRecords, v *frontend.Viewer, update func(map[string]json.RawMessage)) error {
	raw, _, _, err := records.GetVersioned(ctx, v, "profile", profileKey)
	fields, err := profileBlob(raw, err)
	if err != nil {
		return err
	}
	update(fields)
	fields["_updated_at"], _ = json.Marshal(time.Now().UTC().Format(time.RFC3339Nano))
	encoded, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	_, _, err = records.PutVersioned(ctx, v, "profile", profileKey, encoded)
	return err
}

func (i *instance) legacyProfileSetting(r *http.Request, v *frontend.Viewer, key string) (json.RawMessage, error) {
	field := profileSettingField(key)
	if field == "" {
		return nil, nil
	}
	fields, err := profileBlob(i.host.Preferences.Get(r.Context(), v, "profile", profileKey))
	if err != nil {
		return nil, err
	}
	value := fields[field]
	if field == "preferred_metadata_language" && string(value) == `""` {
		value = json.RawMessage("null")
	}
	return value, nil
}

func (i *instance) getSetting(r *http.Request, viewer *frontend.Viewer, key, scope, id string) (storedSetting, bool, error) {
	var value storedSetting
	service, ok := i.host.Preferences.(frontend.VersionedPreferences)
	if !ok {
		return value, false, errors.New("versioned preferences unavailable")
	}
	raw, revision, updated, err := service.GetVersioned(r.Context(), viewer, settingsClient(scope, id), key)
	if errors.Is(err, frontend.ErrPreferencesNotFound) {
		return value, false, nil
	}
	if err != nil {
		return value, false, err
	}
	if !json.Valid(raw) {
		return storedSetting{}, false, errors.New("invalid stored setting")
	}
	value = storedSetting{Value: raw, Revision: revision, UpdatedAt: updated.Format(time.RFC3339Nano)}
	return value, true, nil
}

type resolvedSetting struct {
	value   json.RawMessage
	source  string
	scopeID string
}

func (i *instance) effectiveSetting(r *http.Request, viewer *frontend.Viewer, key string) (resolvedSetting, error) {
	d := settingDefinitions[key]
	fallback := resolvedSetting{value: json.RawMessage(d.defaultJSON), source: "default"}
	if viewer == nil || i.host.Preferences == nil {
		return fallback, nil
	}
	for _, scope := range []string{"profile_device", "profile_series", "profile_library", "profile_client", "profile", "account"} {
		if !d.acceptsScope(scope) {
			continue
		}
		id, ok := i.settingScope(r, viewer, scope)
		if !ok {
			continue
		}
		stored, found, err := i.getSetting(r, viewer, key, scope, id)
		if err != nil {
			return resolvedSetting{}, err
		}
		if found {
			value, err := d.normalizeInteger(stored.Value)
			return resolvedSetting{value: value, source: scope, scopeID: id}, err
		}
	}
	// Older profile writes predate the revisioned settings store.
	if d.acceptsScope("profile") && !trackField(key) {
		value, err := i.legacyProfileSetting(r, viewer, key)
		if err != nil {
			return resolvedSetting{}, err
		}
		if value != nil {
			value, err = d.normalizeInteger(value)
			return resolvedSetting{value: value, source: "profile"}, err
		}
	}
	return fallback, nil
}

func (i *instance) settingValues(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Preferences == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	keys := r.URL.Query()["keys"]
	if len(keys) == 0 {
		for key, d := range settingDefinitions {
			if !d.acceptsScope("client_local") {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
	}
	if len(keys) > 200 {
		http.Error(w, "Bad Request", 400)
		return
	}
	items := make([]any, 0, len(keys))
	var (
		tracks       frontend.TrackPreferences
		bitrate      int
		height       int
		quality      string
		trackSources map[string]string
		tracksLoaded bool
	)
	seen := map[string]bool{}
	for _, key := range keys {
		d, ok := settingDefinitions[key]
		if !ok || seen[key] {
			http.Error(w, "Unknown setting", 422)
			return
		}
		seen[key] = true
		row := map[string]any{"key": key, "value": json.RawMessage(d.defaultJSON), "source": "default", "definition_revision": d.contractRevision()}
		if !trackField(key) {
			setting, err := i.effectiveSetting(r, v, key)
			if err != nil {
				http.Error(w, "Unavailable", 503)
				return
			}
			row["value"], row["source"] = setting.value, setting.source
			if setting.source != "default" {
				row["scope"] = setting.source
				if setting.source != "account" {
					row["profile_id"] = i.viewerWireID(r.Context(), v.ID)
				}
			}
			switch setting.source {
			case "profile_device":
				row["device_id"] = setting.scopeID
			case "profile_client":
				row["client_family"] = setting.scopeID
			case "profile_library":
				row["library_id"], _ = i.wireID(r.Context(), "library", setting.scopeID)
			case "profile_series":
				row["series_id"] = setting.scopeID
			}
			items = append(items, row)
			continue
		}
		// Every playback field must come from the same resolved rules and sources.
		if !tracksLoaded {
			svc, ok := i.host.TrackPreferences.(frontend.ScopedTrackPreferenceService)
			if !ok {
				http.Error(w, "Unavailable", 503)
				return
			}
			tracks, bitrate, height, quality, trackSources, err = svc.GetScoped(r.Context(), v, settingTrackScope(r, i, v))
			if err != nil {
				http.Error(w, "Unavailable", 503)
				return
			}
			tracksLoaded = true
		}
		switch key {
		case "playback.audio_language":
			if len(tracks.AudioLanguages) > 0 {
				row["value"] = tracks.AudioLanguages[0]
			} else {
				row["value"] = nil
			}
		case "playback.subtitle_language":
			if len(tracks.SubtitleLanguages) > 0 {
				row["value"] = tracks.SubtitleLanguages[0]
			} else {
				row["value"] = nil
			}
		case "playback.subtitle_mode":
			row["value"] = map[string]string{"off": "off", "always": "always", "foreign-only": "auto", "forced-only": "auto"}[tracks.SubtitleMode]
		case "playback.subtitle_appearance":
			if len(tracks.SubtitleAppearance) > 0 && validSubtitleAppearance(tracks.SubtitleAppearance) {
				row["value"] = json.RawMessage(tracks.SubtitleAppearance)
			}
		case "playback.max_bitrate_kbps":
			if bitrate > 0 {
				row["value"] = bitrate
			} else {
				row["value"] = nil
			}
		case "playback.preferred_quality":
			if quality != "" {
				row["value"] = quality
			} else if height > 0 {
				row["value"] = strconv.Itoa(height) + "p"
			} else {
				row["value"] = "auto"
			}
		}
		field := trackFields[key]
		scope := map[string]string{"device": "profile_device", "series": "profile_series", "library": "profile_library", "profile": "profile"}[trackSources[field]]
		if scope != "" {
			row["source"], row["scope"], row["profile_id"] = scope, scope, i.viewerWireID(r.Context(), v.ID)
		}
		if id, ok := i.settingScope(r, v, scope); ok {
			switch scope {
			case "profile_device":
				row["device_id"] = id
			case "profile_library":
				row["library_id"], _ = i.wireID(r.Context(), "library", id)
			case "profile_series":
				row["series_id"] = id
			}
		}
		items = append(items, row)
	}
	reply(w, 200, map[string]any{"items": items, "revision": settingsManifestRevision})
}

func (i *instance) settingWrite(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Preferences == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	key := r.PathValue("key")
	d, ok := settingDefinitions[key]
	scope := r.URL.Query().Get("scope")
	id, valid := i.settingScope(r, v, scope)
	if !ok || !valid || !d.acceptsScope(scope) {
		http.Error(w, "Unsupported", 422)
		return
	}
	reset := r.Method == "DELETE"
	value := json.RawMessage(d.defaultJSON)
	if !reset {
		var body struct {
			Value json.RawMessage `json:"value"`
		}
		if decode(r, &body) != nil || !d.valid(body.Value) || (key == "playback.subtitle_appearance" && !validSubtitleAppearance(body.Value)) {
			http.Error(w, "Bad Request", 400)
			return
		}
		value, err = d.normalizeInteger(body.Value)
		if err != nil {
			http.Error(w, "Bad Request", 400)
			return
		}
	}
	client := settingsClient(scope, id)
	stored := storedSetting{Value: value}
	var prepare func(*sql.Tx) (func(), error)
	if trackField(key) {
		target, targetID, err := trackTarget(scope, id)
		if err != nil {
			http.Error(w, "Bad Request", 400)
			return
		}
		edit, err := settingTrackEdit(key, value, reset)
		if err != nil {
			http.Error(w, "Bad Request", 400)
			return
		}
		if reset && scope != "profile" {
			edit.ClearField = trackFields[key]
		}
		prepare, err = i.prepareTrackEdit(r, v, target, targetID, edit)
		if err != nil {
			http.Error(w, "Unavailable", 503)
			return
		}
	}
	ctx := r.Context()
	var afterCommit func()
	write := func(tx *sql.Tx, records frontend.PreferenceRecords) error {
		if reset {
			if err := records.Delete(ctx, v, client, key); err != nil {
				return err
			}
			if scope == "profile" {
				field := profileSettingField(key)
				if field != "" || profileTrackSetting(key) {
					if err := updateProfileBlob(ctx, records, v, func(fields map[string]json.RawMessage) {
						if field != "" {
							delete(fields, field)
						}
					}); err != nil {
						return err
					}
				}
			}
		} else {
			rev, updated, err := records.PutVersioned(ctx, v, client, key, value)
			if err != nil {
				return err
			}
			stored.Revision, stored.UpdatedAt = rev, updated.Format(time.RFC3339Nano)
		}
		if prepare != nil {
			var err error
			afterCommit, err = prepare(tx)
			return err
		}
		return nil
	}
	if err := i.writePreferences(r, v, write); err != nil {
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
	if reset {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	row := map[string]any{"key": key, "scope": scope, "value": stored.Value, "revision": stored.Revision, "updated_at": stored.UpdatedAt}
	if scope != "account" {
		row["profile_id"] = i.viewerWireID(r.Context(), v.ID)
	}
	switch scope {
	case "profile_device":
		row["device_id"] = id
	case "profile_client":
		row["client_family"] = id
	case "profile_library":
		row["library_id"], _ = i.wireID(r.Context(), "library", id)
	case "profile_series":
		row["series_id"] = id
	}
	reply(w, 200, row)
}

func siloSubtitleMode(value string) (string, bool) {
	switch value {
	case "auto":
		return "foreign-only", true
	case "always", "off":
		return value, true
	default:
		return "", false
	}
}
