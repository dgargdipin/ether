package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("collections", 22, "SELECT 1;")
	store.RegisterApply("collections", 22, migrateContentScope)
}

func migrateContentScope(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,spec_json FROM collections_specs`)
	if err != nil {
		return err
	}
	defer rows.Close()
	docs := make(map[int64]string)
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return err
		}
		if _, exists := doc["contentScope"]; exists {
			continue
		}
		var mediaType string
		if rawType := doc["mediaType"]; rawType != nil {
			if err := json.Unmarshal(rawType, &mediaType); err != nil {
				return err
			}
		}
		doc["contentScope"], err = json.Marshal(scopeForType(mediaType))
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		docs[id] = string(encoded)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, doc := range docs {
		if _, err := tx.ExecContext(ctx, `UPDATE collections_specs SET spec_json=? WHERE id=?`, doc, id); err != nil {
			return err
		}
	}
	return nil
}

func scopeForType(mediaType string) []string {
	if canonical, ok := canonicalPluginMediaType(mediaType); ok {
		return []string{canonical}
	}
	switch mediaType {
	case MediaMixed:
		return []string{MediaMovie, MediaShow}
	case MediaShow:
		return []string{MediaShow}
	default:
		return []string{MediaMovie}
	}
}

// normalizeScope projects exact library selections onto the catalogue types
// used by sources and by Plex/Vela section delivery.
func (s *Service) normalizeScope(ctx context.Context, sp *core.CollectionSpec) {
	Normalize(sp)
	if !sp.HasLibraryScope() || s.librarySections == nil {
		return
	}
	libraries := s.librarySections(ctx)
	var kinds []core.MediaType
	for _, scope := range sp.ContentScope {
		if scope == "all" {
			sp.MediaType = MediaMixed
			return
		}
		typ := core.MediaType(scope)
		if id, exact := core.ParseCollectionLibraryScope(scope); exact {
			typ = libraries[int(id)]
		}
		if typ != "" && !slices.Contains(kinds, typ) {
			kinds = append(kinds, typ)
		}
	}
	if len(kinds) == 1 {
		sp.MediaType = string(kinds[0])
		return
	}
	sp.MediaType = MediaMixed
}

// WithScopeMembers supplies membership for an exact catalogue library.
func WithScopeMembers(fn func(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, error)) Option {
	return func(s *Service) { s.scopeMembers = fn }
}

func (s *Service) scopedMembers(ctx context.Context, sp core.CollectionSpec, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	if !sp.HasLibraryScope() {
		return nil, nil
	}
	members := make(map[core.RatingKey]bool)
	var pluginIDs map[core.RatingKey]PluginItemIdentity
	ensurePluginIDs := func() (map[core.RatingKey]PluginItemIdentity, error) {
		if pluginIDs != nil {
			return pluginIDs, nil
		}
		pluginIDs = make(map[core.RatingKey]PluginItemIdentity)
		pc := s.pluginCatalog()
		if pc == nil {
			return pluginIDs, nil
		}
		var plugKeys []core.RatingKey
		for _, k := range keys {
			if k.IsPluginKey() {
				plugKeys = append(plugKeys, k)
			}
		}
		if len(plugKeys) == 0 {
			return pluginIDs, nil
		}
		ids, err := pc.Identities(ctx, plugKeys)
		if err != nil {
			return nil, err
		}
		pluginIDs = ids
		return pluginIDs, nil
	}
	for _, scope := range sp.ContentScope {
		switch {
		case scope == "all":
			for _, key := range keys {
				members[key] = true
			}
		case scope == MediaMovie, scope == MediaShow:
			for _, key := range keys {
				if key.IsPluginKey() {
					continue
				}
				if scope == MediaMovie && key.Kind() == core.KindMovie ||
					scope == MediaShow && (key.Kind() == core.KindShow || key.Kind() == core.KindSeason || key.Kind() == core.KindEpisode) {
					members[key] = true
				}
			}
		case isPluginMediaType(scope):
			canonical, _ := canonicalPluginMediaType(scope)
			ids, err := ensurePluginIDs()
			if err != nil {
				return nil, err
			}
			for _, key := range keys {
				if id, ok := ids[key]; ok && string(core.PluginMediaType(id.PluginID, id.KindKey)) == canonical {
					members[key] = true
				}
			}
		default:
			id, ok := core.ParseCollectionLibraryScope(scope)
			if !ok {
				continue
			}
			if s.scopeMembers == nil {
				return nil, core.ErrNotAvailable
			}
			found, err := s.scopeMembers(ctx, id, keys)
			if err != nil {
				return nil, err
			}
			for key := range found {
				members[key] = true
			}
		}
	}
	return members, nil
}

type describeScopeKey struct{}

// WithDescribeScope carries the owner's picker selection through the draft tool.
func WithDescribeScope(ctx context.Context, mediaType string, scope []string) context.Context {
	return context.WithValue(ctx, describeScopeKey{}, core.CollectionSpec{MediaType: mediaType, ContentScope: scope})
}
