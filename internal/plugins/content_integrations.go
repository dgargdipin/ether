package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ContentIntegration contributes a catalogue, an enrichment provider, or a playback source.
type ContentIntegration struct {
	Key             string   `json:"key"`
	Role            string   `json:"role"`
	Label           string   `json:"label"`
	Description     string   `json:"description"`
	Logo            string   `json:"logo,omitempty"`
	MediaKinds      []string `json:"mediaKinds"`
	RequiredFields  []string `json:"requiredFields,omitempty"`
	Settings        []string `json:"settings,omitempty"`
	TestRoute       string   `json:"testRoute,omitempty"`
	Job             string   `json:"job,omitempty"`
	JobRefreshHours int      `json:"jobRefreshHours,omitempty"`
	DefaultEnabled  bool     `json:"defaultEnabled,omitempty"`
	Local           bool     `json:"local,omitempty"`
}

func (d ContentIntegration) enabledKey() string { return "integration." + d.Key + ".enabled" }

func validateContentIntegrations(c Contributes, add func(string, string), label func(string, string, int)) {
	if len(c.Integrations) > 32 {
		add("ether.contributes.integrations", "may declare at most 32 services")
	}
	kinds := make(map[string]bool, len(c.MediaKinds))
	for i, kind := range c.MediaKinds {
		kinds[kind.Key] = true
		if len(kind.SearchCategories) > 16 || slices.ContainsFunc(kind.SearchCategories, func(n int) bool { return n < 1000 || n > 8999 }) {
			add(fmt.Sprintf("ether.contributes.mediaKinds[%d].searchCategories", i), "must contain at most 16 Newznab category IDs from 1000 through 8999")
		}
	}
	used := make(map[string]bool)
	for i, d := range c.Integrations {
		at := fmt.Sprintf("ether.contributes.integrations[%d]", i)
		if !validViewJobName(d.Key) || len(d.Key) > 32 || used[d.Key] {
			add(at+".key", "must be a unique lowercase key of at most 32 characters")
		}
		used[d.Key] = true
		label(at+".label", d.Label, 40)
		label(at+".description", d.Description, 160)
		if d.Role != "catalog" && d.Role != "enrichment" && d.Role != "source" {
			add(at+".role", "must be catalog, enrichment, or source")
		}
		if len(d.MediaKinds) == 0 || slices.ContainsFunc(d.MediaKinds, func(kind string) bool { return !kinds[kind] }) {
			add(at+".mediaKinds", "must name this plugin's declared media kinds")
		}
		if d.DefaultEnabled && len(d.RequiredFields) != 0 {
			add(at+".defaultEnabled", "requires a service without required fields")
		}
		if d.Local && (d.Role != "catalog" || !d.DefaultEnabled || len(d.Fields()) != 0 || d.TestRoute != "") {
			add(at+".local", "is only for a keyless catalogue that is enabled by default")
		}
		if d.TestRoute != "" {
			name, ok := strings.CutPrefix(d.TestRoute, "/ether/v1/setup/")
			if !ok || !validViewJobName(name) {
				add(at+".testRoute", "must be a plugin setup route")
			}
		}
		if d.Job != "" {
			name, ok := strings.CutPrefix(d.Job, "/ether/job/")
			if d.Role != "catalog" || !ok || !validViewJobName(name) {
				add(at+".job", "must be a catalogue job route in this plugin")
			}
		}
		if d.JobRefreshHours < 0 || d.JobRefreshHours > 168 || d.JobRefreshHours > 0 && d.Job == "" {
			add(at+".jobRefreshHours", "requires a catalogue job and must be between 1 and 168 hours")
		}
		if d.Logo != "" && unsafePath(d.Logo) {
			add(at+".logo", "must be a package-relative file")
		}
		if len(d.Fields()) > 24 || slices.ContainsFunc(d.Fields(), func(k string) bool { return !keyRe.MatchString(k) }) {
			add(at+".settings", "must name at most 24 plugin settings fields")
		}
	}
	for i, kind := range c.MediaKinds {
		if kind.Library.CatalogueField == "" {
			continue
		}
		field := kind.Library.CatalogueField
		if !slices.ContainsFunc(kind.Fields, func(f KindField) bool {
			return f.Key == field && f.Indexed && (f.Type == "string" || f.Type == "strings")
		}) || !slices.ContainsFunc(c.Integrations, func(d ContentIntegration) bool {
			return d.Role == "catalog" && slices.Contains(d.MediaKinds, kind.Key)
		}) {
			add(fmt.Sprintf("ether.contributes.mediaKinds[%d].library.catalogueField", i), "must name an indexed string field on a kind with catalogue integrations")
		}
	}

}

func validateIntegrationFiles(man Manifest, schema json.RawMessage, read packageFileReader) error {
	integrations := contentIntegrations(man)
	if len(integrations) == 0 {
		return nil
	}
	var doc map[string]any
	_ = json.Unmarshal(schema, &doc)
	fields := map[string]bool{}
	visitSettingsFields(doc, func(key string, _ map[string]any) { fields[key] = true })
	for i, d := range integrations {
		at := fmt.Sprintf("ether.contributes.integrations[%d]", i)
		if d.Logo != "" {
			if data, _ := read(d.Logo); len(data) == 0 {
				return &ValidationError{Fields: []FieldError{{Field: at + ".logo", Message: "must exist in the package"}}}
			}
		}
		for _, field := range d.Fields() {
			if !fields[field] {
				return &ValidationError{Fields: []FieldError{{Field: at + ".settings", Message: "unknown plugin settings field " + field}}}
			}
		}
	}
	return nil
}

func (d ContentIntegration) Fields() []string {
	return slices.Concat(d.RequiredFields, d.Settings)
}

func contentIntegrations(m Manifest) []ContentIntegration {
	if e := m.EffectiveEther(); e != nil {
		return e.Contributes.Integrations
	}
	return nil
}

func integrationFields(m Manifest) map[string]bool {
	result := map[string]bool{}
	for _, integration := range contentIntegrations(m) {
		result[integration.enabledKey()] = true
		for _, field := range integration.Fields() {
			result[field] = true
		}
	}
	return result
}

// IntegrationSettingPresence supplies read-only visibility inputs from the
// owner settings view. Saved credentials are already masked there.
func (m Manifest) IntegrationSettingPresence(settings map[string]any) map[string]bool {
	presence := make(map[string]bool)
	for key := range integrationFields(m) {
		value := settings[key]
		presence[key] = value != nil && value != "" || os.Getenv(pluginEnvName(m.ID, key)) != ""
	}
	return presence
}

// The environment namespace is derived from the plugin ID. Package authors
// cannot select arbitrary environment variables.
func contentEnvironment(m Manifest, field string) (string, string) {
	if !integrationFields(m)[field] {
		return "", ""
	}
	name := pluginEnvName(m.ID, field)
	return name, os.Getenv(name)
}

func pluginEnvName(id, field string) string {
	replacer := strings.NewReplacer(".", "_DOT_", "-", "_DASH_")
	return "ETHER_PLUGIN_" + strings.ToUpper(replacer.Replace(id)) + "_" + strings.ToUpper(replacer.Replace(field))
}

func contentFieldValue(field map[string]any, raw string) any {
	switch field["kind"] {
	case "bool", "switch":
		if b, err := strconv.ParseBool(raw); err == nil {
			return b
		}
	case "number":
		if n, err := strconv.ParseFloat(raw, 64); err == nil {
			return n
		}
	case "list":
		var list []any
		if json.Unmarshal([]byte(raw), &list) == nil {
			return list
		}
	default:
		return raw
	}
	return nil
}

func runtimeContentSettings(r Record, row settingsRow) map[string]any {
	out := NonSecretSettings(row.Settings, row.Schema, settingsSecrets(r))
	secrets := secretFieldNames(row.Schema, settingsSecrets(r))
	var doc map[string]any
	_ = json.Unmarshal(row.Schema, &doc)
	visitSettingsFields(doc, func(key string, field map[string]any) {
		if _, env := contentEnvironment(r.Manifest, key); env != "" && !secrets[key] {
			if value := contentFieldValue(field, env); value != nil {
				out[key] = value
			}
		}
	})
	for _, d := range contentIntegrations(r.Manifest) {
		on, exists := out[d.enabledKey()].(bool)
		if !exists {
			on = d.DefaultEnabled || len(d.RequiredFields) > 0
		}
		if _, env := contentEnvironment(r.Manifest, d.enabledKey()); env != "" {
			if value, err := strconv.ParseBool(env); err == nil {
				on = value
			}
		}
		for _, field := range d.RequiredFields {
			if _, env := contentEnvironment(r.Manifest, field); env != "" {
				continue
			}
			if row.Secrets[field] == "" && (out[field] == nil || out[field] == "") {
				on = false
			}
		}
		out[d.enabledKey()] = on
	}
	return out
}

type ContentIntegrationStatus struct {
	ContentIntegration
	ItemCount  *int              `json:"itemCount,omitempty"`
	LastSync   *time.Time        `json:"lastSync,omitempty"`
	Health     string            `json:"health"`
	Enabled    bool              `json:"enabled"`
	Configured bool              `json:"configured"`
	Locks      map[string]string `json:"locks,omitempty"`
	Fields     []map[string]any  `json:"fields,omitempty"`
	Values     map[string]any    `json:"values,omitempty"`
}

func (m *Manager) contentIntegrationStatus(ctx context.Context, rec Record, row settingsRow, d ContentIntegration, locale string) ContentIntegrationStatus {
	status := ContentIntegrationStatus{ContentIntegration: d, Configured: true, Health: "unknown", Locks: map[string]string{}, Values: map[string]any{}}
	values := runtimeContentSettings(rec, row)
	status.Enabled, _ = values[d.enabledKey()].(bool)
	status.Enabled = status.Enabled && rec.Enabled
	if name, env := contentEnvironment(rec.Manifest, d.enabledKey()); env != "" {
		status.Locks["enabled"] = name
	}
	walk := m.textResolver(ctx, rec.ID, locale)
	if walk != nil {
		status.Label, _ = walk(d.Label).(string)
		status.Description, _ = walk(d.Description).(string)
	}
	var doc map[string]any
	_ = json.Unmarshal(row.Schema, &doc)
	secrets := secretFieldNames(row.Schema, settingsSecrets(rec))
	fields := d.Fields()
	visitSettingsFields(doc, func(key string, field map[string]any) {
		if !slices.Contains(fields, key) {
			return
		}
		if walk != nil {
			field, _ = walk(field).(map[string]any)
		}
		field["key"] = key
		status.Fields = append(status.Fields, field)
		value := values[key]
		name, env := contentEnvironment(rec.Manifest, key)
		if env != "" {
			status.Locks[key] = name
		}
		if secrets[key] {
			value = ""
			if row.Secrets[key] != "" || env != "" {
				value = savedSecret
			}
		}
		status.Values[key] = value
	})
	// Schema properties are a JSON object, so keep the manifest's field order.
	slices.SortStableFunc(status.Fields, func(a, b map[string]any) int {
		return slices.Index(fields, a["key"].(string)) - slices.Index(fields, b["key"].(string))
	})
	for _, key := range d.RequiredFields {
		value := status.Values[key]
		status.Configured = status.Configured && value != nil && value != ""
	}
	var summary struct {
		Count    *int      `json:"count"`
		LastSync time.Time `json:"lastSync"`
		Health   string    `json:"health"`
	}
	if raw, found, _ := m.store.kvGet(ctx, rec.ID, "integration."+d.Key+".status"); found && len(raw) <= 1024 && json.Unmarshal(raw, &summary) == nil {
		if !summary.LastSync.IsZero() && !summary.LastSync.After(time.Now()) {
			at := summary.LastSync.UTC()
			status.LastSync = &at
		}
		if summary.Count != nil && *summary.Count >= 0 {
			status.ItemCount = summary.Count
		}
		if slices.Contains([]string{"ok", "error", "loading"}, summary.Health) {
			status.Health = summary.Health
		}
	}
	if d.Job != "" && status.Enabled && (status.Health == "unknown" || status.Health == "loading") {
		if running, ok := m.jobs.Load(rec.ID + "|" + d.Job); ok {
			switch running.(*actionJob).snapshot().State {
			case "running":
				status.Health = "loading"
			case "error":
				status.Health = "error"
			}
		}
	}
	if d.Logo != "" && m.store.hasFile(ctx, rec.ID, rec.Version, d.Logo) {
		status.Logo = pluginIconURL(rec, "integration", d.Key)
	} else {
		status.Logo = ""
	}

	return status
}

// PrepareLibraryCatalogues starts declared catalogue work on the library's
// browse path. A recently finished attempt is left visible before retrying.
func (m *Manager) PrepareLibraryCatalogues(ctx context.Context, lib core.Library) (loading, failed bool) {
	rec, err := m.Get(ctx, lib.PluginID)
	if err != nil || !rec.Enabled {
		return false, false
	}
	row, err := m.store.requestSettings(ctx, rec.ID)
	if err != nil {
		return false, false
	}
	settings := runtimeContentSettings(rec, row)
	jobs := make(map[string]time.Duration)
	for _, d := range contentIntegrations(rec.Manifest) {
		if d.Job == "" || !slices.Contains(d.MediaKinds, lib.KindKey) ||
			!slices.Contains(lib.Sources, core.PluginCatalogueSourceID(rec.ID, lib.KindKey, d.Key)) {
			continue
		}
		on, _ := settings[d.enabledKey()].(bool)
		if on {
			jobs[d.Job] = time.Duration(d.JobRefreshHours) * time.Hour
		}
	}
	for path, refresh := range jobs {
		if current, ok := m.jobs.Load(rec.ID + "|" + path); ok {
			state := current.(*actionJob).snapshot()
			age := time.Since(state.Finished)
			if state.State == "done" && (refresh == 0 || age < refresh) || state.State != "running" && age < time.Minute {
				failed = failed || state.State == "error"
				continue
			}
		}
		body, _ := json.Marshal(map[string]string{"job": path})
		m.QueueViewJob(rec.ID, body)
		if current, ok := m.jobs.Load(rec.ID + "|" + path); ok {
			state := current.(*actionJob).snapshot()
			loading = loading || state.State == "running"
			failed = failed || state.State == "error"
		}
	}
	return loading, failed
}

func (m *Manager) ContentIntegrationStatuses(ctx context.Context, rec Record, locale string) ([]ContentIntegrationStatus, error) {
	integrations := contentIntegrations(rec.Manifest)
	if len(integrations) == 0 {
		return nil, nil
	}
	row, err := m.requestOwnerSettings(ctx, rec)
	if err != nil {
		return nil, err
	}
	statuses := make([]ContentIntegrationStatus, 0, len(integrations))
	for _, d := range integrations {
		statuses = append(statuses, m.contentIntegrationStatus(ctx, rec, row, d, locale))
	}
	return statuses, nil
}

func (m *Manager) handleContentIntegration(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rec, err := m.store.record(ctx, r.PathValue("id"))
	if err != nil {
		m.fail(w, err)
		return
	}
	list := contentIntegrations(rec.Manifest)
	i := slices.IndexFunc(list, func(d ContentIntegration) bool { return d.Key == r.PathValue("integration") && !d.Local })
	if i < 0 {
		http.NotFound(w, r)
		return
	}
	d := list[i]
	row, err := m.ownerSettings(ctx, rec)
	if err != nil {
		m.fail(w, err)
		return
	}
	status := m.contentIntegrationStatus(ctx, rec, row, d, r.URL.Query().Get("locale"))
	if r.Method == http.MethodPost {
		if d.TestRoute == "" {
			http.NotFound(w, r)
			return
		}
		resp, err := m.Call(ctx, rec.ID, Request{Method: http.MethodPost, Path: d.TestRoute})
		var test TestResult
		if err != nil || resp.Status != 200 || json.Unmarshal(resp.Body, &test) != nil {
			test = TestResult{Message: "The integration did not pass its connection test."}
		}
		result := map[string]any{"ok": test.OK}
		// Dynamic settings may expose bounded choices from their own setup
		// test. Other test output remains private.
		if test.OK && len(resp.Body) <= 256*1024 {
			type choice struct {
				Value string `json:"value"`
				Label string `json:"label"`
			}
			var dynamic struct {
				Options map[string][]choice `json:"options"`
			}
			if json.Unmarshal(resp.Body, &dynamic) == nil {
				var secrets []setupOptionSecret
				addSecret := func(value string) {
					if value != "" && len(value) <= 256 {
						secrets = append(secrets, setupOptionSecret{value, url.QueryEscape(value)})
					}
				}
				host := m.HostFor(rec.ID)
				for _, name := range settingsSecrets(rec) {
					value, err := host.SecretGet(ctx, name)
					if err != nil || value == "" {
						continue
					}
					addSecret(value)
					var credential querySecretCredential
					if json.Unmarshal([]byte(value), &credential) == nil {
						for _, derived := range credential.Query {
							addSecret(derived)
						}
					}
				}
				options := make(map[string][]choice)
				for _, field := range status.Fields {
					name, _ := field["optionsFrom"].(string)
					choices, ok := dynamic.Options[name]
					if name == "" || !ok || len(choices) > 500 {
						continue
					}
					options[name] = []choice{}
					for _, opt := range choices {
						if len(opt.Value) == 0 || len(opt.Value) > 128 || len(opt.Label) == 0 || len(opt.Label) > 256 {
							continue
						}
						valueForms := setupOptionForms(opt.Value)
						labelForms := setupOptionForms(opt.Label)
						if slices.ContainsFunc(secrets, func(secret setupOptionSecret) bool {
							return secret.matches(valueForms) || secret.matches(labelForms)
						}) {
							continue
						}
						options[name] = append(options[name], opt)
					}
				}
				if len(options) > 0 {
					result["options"] = options
				}
			}
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	var patch struct {
		Enabled *bool          `json:"enabled"`
		Values  map[string]any `json:"settings"`
	}
	if r.Method == http.MethodDelete {
		off := false
		patch.Enabled = &off
		patch.Values = map[string]any{}
		for _, field := range d.Fields() {
			if status.Locks[field] == "" {
				patch.Values[field] = nil
			}
		}
	} else if err := decode(r, &patch); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "The request was not understood.", nil)
		return
	}
	values := map[string]any{}
	for key, value := range patch.Values {
		if !slices.Contains(d.Fields(), key) || status.Locks[key] != "" {
			writeErr(w, http.StatusBadRequest, "invalid", "The setting does not belong to this integration or is set by the environment.", nil)
			return
		}
		values[key] = value
	}
	if patch.Enabled != nil {
		if status.Locks["enabled"] != "" {
			writeErr(w, http.StatusBadRequest, "invalid", "The environment sets whether this integration is enabled.", nil)
			return
		}
		if *patch.Enabled {
			for _, field := range d.RequiredFields {
				v, supplied := values[field]
				if !supplied {
					v = status.Values[field]
				}
				if v == nil || v == "" {
					writeErr(w, http.StatusBadRequest, "invalid", "Fill in the required settings before enabling the integration.", nil)
					return
				}
			}
		}
		values[d.enabledKey()] = *patch.Enabled
	}
	fieldErrors, err := m.configure(ctx, rec.ID, values, true, "")
	if err != nil {
		m.fail(w, err)
		return
	}
	if len(fieldErrors) != 0 {
		writeErr(w, http.StatusBadRequest, "invalid", "The plugin did not accept the integration settings.", nil)
		return
	}
	m.broadcast(ctx, rec.ID)
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

func publicPluginSettings(man Manifest, settings map[string]any, schema json.RawMessage) (map[string]any, json.RawMessage) {
	owned := integrationFields(man)
	if len(owned) == 0 {
		return settings, schema
	}
	for key := range owned {
		delete(settings, key)
	}
	var doc map[string]any
	if json.Unmarshal(schema, &doc) != nil {
		return settings, schema
	}
	var prune func(map[string]any)
	prune = func(node map[string]any) {
		for _, container := range []string{"fields", "groups"} {
			list, ok := node[container].([]any)
			if !ok {
				continue
			}
			node[container] = slices.DeleteFunc(list, func(entry any) bool {
				field, _ := entry.(map[string]any)
				key, _ := firstString(field, "key", "name", "id", "field")
				prune(field)
				return container == "fields" && field["kind"] != "group" && owned[key]
			})
		}
		props, _ := node["properties"].(map[string]any)
		for key := range owned {
			delete(props, key)
		}
	}
	prune(doc)
	out, err := json.Marshal(doc)
	if err != nil {
		return settings, schema
	}
	return settings, out
}

// A setup choice may contain a credential as text, a URL query value, or a
// URL path segment. Decode both URL forms because only query decoding treats
// '+' as a space.
func setupOptionForms(s string) [3]string {
	query, _ := url.QueryUnescape(s)
	path, _ := url.PathUnescape(s)
	return [3]string{s, query, path}
}

type setupOptionSecret struct {
	raw     string
	escaped string
}

func (s setupOptionSecret) matches(forms [3]string) bool {
	for _, form := range forms {
		if s.raw == form || s.escaped == form ||
			len(s.raw) >= 4 && (strings.Contains(form, s.raw) || strings.Contains(form, s.escaped)) {
			return true
		}
	}
	return false
}
