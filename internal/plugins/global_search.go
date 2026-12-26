package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/reqmemo"
)

func validateGlobalSearchSetting(man Manifest, schema json.RawMessage) error {
	e := man.Ether
	if e == nil || e.Search == nil || e.Search.GlobalSetting == "" {
		return nil
	}
	key := e.Search.GlobalSetting
	var doc map[string]any
	_ = json.Unmarshal(schema, &doc)
	boolean := false
	visitSettingsFields(doc, func(k string, field map[string]any) {
		if k == key {
			boolean = field["kind"] == "bool" || field["type"] == "boolean"
		}
	})
	if !boolean || secretFieldNames(schema, e.Permissions.Secrets)[key] {
		return errors.New("must reference a declared boolean setting")
	}
	return nil
}

type globalSearchDecision struct {
	key      string
	settings string
	schema   string
	include  bool
}

// PluginInGlobalSearch resolves the plugin's declaration independently of
// library and viewer policy. Bound settings are never read from secrets.
func (m *Manager) PluginInGlobalSearch(ctx context.Context, id string) bool {
	revision := m.store.settingsRevision.Load()
	include, err := reqmemo.Do(ctx, fmt.Sprintf("plugin:global-search:%p:%s:%d", m, id, revision), func() (bool, error) {
		rec, err := m.Get(ctx, id)
		if err != nil {
			return false, err
		}
		if !rec.Enabled || slices.Contains(rec.RolesOff, roleLibrarySearch) {
			return false, nil
		}
		e := rec.Manifest.Ether
		if e == nil || e.Search == nil {
			return true, nil
		}
		if e.Search.Global != nil {
			return *e.Search.Global, nil
		}
		return m.globalSearchSetting(ctx, rec, e.Search.GlobalSetting)
	})
	return err == nil && include
}

func (m *Manager) globalSearchSetting(ctx context.Context, rec Record, key string) (bool, error) {
	docs, err := m.store.settingsSnapshot(ctx)
	if err != nil {
		return false, err
	}
	doc, ok := docs[rec.ID]
	if !ok {
		return false, nil
	}
	cached, ok := m.globalSearch.Load(rec.ID)
	previous, _ := cached.(globalSearchDecision)
	next := globalSearchDecision{key: key, settings: doc.settings, schema: doc.schema}
	if ok && previous.key == key && previous.settings == next.settings && previous.schema == next.schema {
		next.include = previous.include
	} else {
		var values map[string]any
		if err := json.Unmarshal([]byte(next.settings), &values); err != nil {
			return false, err
		}
		next.include, _ = NonSecretSettings(values, json.RawMessage(next.schema), settingsSecrets(rec))[key].(bool)
	}
	m.globalSearch.Store(rec.ID, next)
	return next.include, nil
}
