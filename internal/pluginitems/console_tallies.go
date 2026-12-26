package pluginitems

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// ConsoleTallies reads maintained counts for the plugin libraries in the
// owner's list and the total stored item count for each plugin shown there.
func (s *Service) ConsoleTallies(ctx context.Context, libraries []core.Library) (map[core.LibraryID]map[string]int, map[string]int, error) {
	levels := make(map[core.LibraryID]map[string]int)
	plugins := make(map[string]int)
	var keys [][2]string
	for _, lib := range libraries {
		if lib.Source == core.LibraryPlugin {
			keys = append(keys, [2]string{strconv.FormatInt(int64(lib.ID), 10), lib.PluginID})
			levels[lib.ID] = make(map[string]int)
			plugins[lib.PluginID] = 0
		}
	}
	if len(keys) == 0 {
		return levels, plugins, nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, nil, err
	}
	wanted := `SELECT CAST(json_extract(value,'$[0]') AS INTEGER), json_extract(value,'$[1]') FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		wanted = `SELECT CAST(value->>0 AS BIGINT), value->>1 FROM json_array_elements(CAST(? AS JSON))`
	}
	rows, err := s.db.QueryContext(ctx, `WITH wanted(library_id,plugin_id) AS (`+wanted+`)
		SELECT t.library_id,t.level,'',t.n FROM wanted w JOIN plugin_item_tally t ON t.library_id=w.library_id
		UNION ALL
		SELECT 0,'',k.plugin_id,COALESCE(SUM(t.n),0)
		FROM (SELECT DISTINCT plugin_id FROM wanted) w
		JOIN plugin_kinds k ON k.plugin_id=w.plugin_id
		JOIN plugin_item_tally t ON t.library_id=k.library_id GROUP BY k.plugin_id`, string(raw))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id core.LibraryID
		var level, plugin string
		var count int
		if err := rows.Scan(&id, &level, &plugin, &count); err != nil {
			return nil, nil, err
		}
		if plugin != "" {
			plugins[plugin] = count
		} else {
			levels[id][level] = count
		}
	}
	return levels, plugins, rows.Err()
}

// ConsoleSyncStates loads the sync decorations for the displayed libraries.
func (s *Service) ConsoleSyncStates(ctx context.Context, libraries []core.Library) (map[core.LibraryID]SyncState, error) {
	ids := make(map[[2]string][]core.LibraryID)
	var keys [][2]string
	for _, lib := range libraries {
		if lib.Source != core.LibraryPlugin {
			continue
		}
		key := [2]string{lib.PluginID, lib.KindKey}
		if _, found := ids[key]; !found {
			keys = append(keys, key)
		}
		ids[key] = append(ids[key], lib.ID)
	}
	out := make(map[core.LibraryID]SyncState)
	if len(keys) == 0 {
		return out, nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	wanted := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]') FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		wanted = `SELECT value->>0,value->>1 FROM json_array_elements(CAST(? AS JSON))`
	}
	rows, err := s.db.QueryContext(ctx, syncStateSelect+` WHERE (plugin_id,kind_key) IN (`+wanted+`)`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		st, err := s.scanSyncState(rows)
		if err != nil {
			return nil, err
		}
		for _, id := range ids[[2]string{st.PluginID, st.KindKey}] {
			out[id] = st
		}
	}
	return out, rows.Err()
}

type consoleKindsKey struct{}

type consoleKinds struct {
	byLibrary map[core.LibraryID]KindRecord
	byKey     map[[2]string]KindRecord
}

// WithConsoleKinds supplies the declarations needed for a library list.
func (s *Service) WithConsoleKinds(ctx context.Context, libraries []core.Library) (context.Context, error) {
	return s.WithLibraryKinds(ctx, libraries)
}

// WithLibraryKinds shares configured library declarations across read stages.
// A browse transaction still uses its own catalogue snapshot.
func (s *Service) WithLibraryKinds(ctx context.Context, libraries []core.Library) (context.Context, error) {
	if s.snapshot(ctx) != nil {
		return ctx, nil
	}
	var keys [][3]string
	for _, lib := range libraries {
		if lib.IsPluginBacked() {
			keys = append(keys, [3]string{strconv.FormatInt(int64(lib.ID), 10), lib.PluginID, lib.KindKey})
		}
	}
	if len(keys) == 0 {
		return ctx, nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return ctx, err
	}
	kinds, err := reqmemo.Snapshot(ctx, fmt.Sprintf("plugin-library-kinds:%p:%s", s, raw), func() (consoleKinds, error) {
		return s.loadLibraryKinds(ctx, string(raw))
	})
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, consoleKindsKey{}, kinds), nil
}

func (s *Service) loadLibraryKinds(ctx context.Context, raw string) (consoleKinds, error) {
	wanted := `SELECT CAST(json_extract(value,'$[0]') AS INTEGER),json_extract(value,'$[1]'),json_extract(value,'$[2]') FROM json_each(?)`
	if store.DialectOf(s.db) == store.Postgres {
		wanted = `SELECT CAST(value->>0 AS BIGINT),value->>1,value->>2 FROM json_array_elements(CAST(? AS JSON))`
	}
	rows, err := s.db.QueryContext(ctx, `WITH wanted(library_id,plugin_id,kind_key) AS (`+wanted+`) `+
		kindRecordSelect+` WHERE k.library_id IN (SELECT library_id FROM wanted)
        OR (k.plugin_id,k.kind_key) IN (SELECT plugin_id,kind_key FROM wanted)`, raw)
	if err != nil {
		return consoleKinds{}, err
	}
	defer rows.Close()
	kinds := consoleKinds{byLibrary: make(map[core.LibraryID]KindRecord), byKey: make(map[[2]string]KindRecord)}
	for rows.Next() {
		rec, err := s.scanKind(rows)
		if err != nil {
			return consoleKinds{}, err
		}
		kinds.byLibrary[rec.LibraryID] = rec
		kinds.byKey[[2]string{rec.PluginID, rec.KindKey}] = rec
	}
	if err := rows.Err(); err != nil {
		return consoleKinds{}, err
	}
	return kinds, nil
}
