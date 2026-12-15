package collections

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/stremio"

	"github.com/braedonsaunders/ether/internal/core"
)

// EtherRowPlugin is the installed plugin metadata used by Collection Studio.
type EtherRowPlugin struct {
	Name    string
	Enabled bool
}

// SetEtherRowPlugins binds the plugin inventory during server startup.
func (s *Service) SetEtherRowPlugins(list func(context.Context) (map[string]EtherRowPlugin, error)) {
	s.rowPlugins = list
}

func (s *Service) etherRowPlugins(ctx context.Context) (map[string]EtherRowPlugin, error) {
	if s.rowPlugins == nil {
		return nil, nil
	}
	return s.rowPlugins(ctx)
}

func etherRowPlugin(src core.CollectionSource) (id string, fromPlugin bool) {
	if src.Kind == EtherRowSource("shelf") {
		return src.List, true
	}
	if rest, ok := strings.CutPrefix(src.Kind, EtherRowSource("plugin:")); ok {
		id, _, _ = strings.Cut(rest, "/")
		return id, true
	}
	return "", false
}

func (s *Service) etherStudioView(row *specRow, plugins map[string]EtherRowPlugin) (core.CollectionSpec, bool) {
	if row.seasonal() {
		return core.CollectionSpec{}, false
	}
	v := row.view()
	src, dynamic := etherSource(v)
	if !dynamic {
		return v, true
	}
	v.Updates = "live"
	if k, ok := s.kindRegistry().Lookup(src.Kind); ok {
		if kind, ok := k.(etherRowKind); ok {
			v.Sources = slices.Clone(v.Sources)
			v.Sources[0].Params = kind.info.WithRequiredParamDefaults(src.Params)
			if kind.info.Personal {
				v.Updates = "viewer"
			}
			if v.Description == "" {
				v.Description = kind.info.Description
			}
		}
	}
	if id, fromPlugin := etherRowPlugin(src); fromPlugin && row.builtin {
		plugin, installed := plugins[id]
		if !installed || !plugin.Enabled {
			return v, false
		}
		v.RowPluginID, v.RowPluginName = id, plugin.Name
	}
	return v, true
}

// pluginShelfCopy names the default, so an existing shelf follows the new
// wording only if the owner has not renamed it.
func pluginShelfCopy(title, description string, src core.CollectionSource) (string, string) {
	if description == "" {
		description = extend.T("Titles chosen by this plugin.").Source
	}
	shelf := src.Params["shelf"]
	words := strings.FieldsFunc(strings.ToLower(shelf), func(r rune) bool {
		return r == '-' || r == '_' || r == '/' || r == ':' || r == '.'
	})
	media := src.MediaType
	for _, word := range words {
		switch word {
		case "movie", "movies", "film", "films":
			media = MediaMovie
		case "show", "shows", "tv", "series":
			media = MediaShow
		}
	}
	// Add-on catalogue IDs may be encoded as stable hashes.
	for _, kind := range []string{"featured", "new", "popular", "top"} {
		if shelf == (stremio.Catalog{Type: "movie", ID: kind}).Key() {
			media = MediaMovie
		}
		if shelf == (stremio.Catalog{Type: "series", ID: kind}).Key() {
			media = MediaShow
		}
	}
	switch strings.ToLower(title) {
	case "featured":
		if media == MediaMovie {
			title = extend.T("Featured movies").Source
		}
		if media == MediaShow {
			title = extend.T("Featured series").Source
		}
	case "new":
		if media == MediaMovie {
			title = extend.T("New movies").Source
		}
		if media == MediaShow {
			title = extend.T("New series").Source
		}
	case "popular":
		if media == MediaMovie {
			title = extend.T("Popular movies").Source
		}
		if media == MediaShow {
			title = extend.T("Popular series").Source
		}
	}
	return title, description
}

// PruneEtherRowPlugins removes generated rows for uninstalled plugins and the
// old unscoped shelf records after the scoped copies have been created.
func (s *Service) PruneEtherRowPlugins(ctx context.Context) error {
	if s.rowPlugins == nil {
		return nil
	}
	plugins, err := s.etherRowPlugins(ctx)
	if err != nil {
		return err
	}
	return s.removeEtherRowPlugins(ctx, func(id string) bool {
		_, installed := plugins[id]
		return !installed
	})
}

// RemoveEtherRowPlugin removes a plugin's generated collections on uninstall.
func (s *Service) RemoveEtherRowPlugin(ctx context.Context, id string) error {
	return s.removeEtherRowPlugins(ctx, func(plugin string) bool { return id == plugin })
}

func (s *Service) removeEtherRowPlugins(ctx context.Context, remove func(string) bool) error {
	rows, err := s.readSpecRows(ctx, " WHERE id>=? AND builtin=1", etherRowIDBase)
	if err != nil {
		return err
	}
	for _, row := range rows {
		src, ok := etherSource(row.spec)
		if !ok {
			continue
		}
		id, fromPlugin := etherRowPlugin(src)
		if !fromPlugin || !remove(id) {
			continue
		}
		if err := s.purgeSpecs(ctx, "id=?", row.id); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM collections_meta WHERE k=?`, "default:"+row.slug); err != nil {
			return err
		}
	}
	s.forgetRowMemo(ctx)
	return nil
}
