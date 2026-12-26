package pluginitems

import "github.com/braedonsaunders/ether/internal/store"

const pluginIndexRetirementVersion = 94

func init() {
	store.RetireIndexes("pluginitems", pluginIndexRetirementVersion, sqlitePluginRetirements(
		// Each track seek fixes its scope and reverses both ordered columns.
		"plugin_items_track_order_desc",
		"plugin_items_level_track_order_desc",
		"plugin_items_children_track_order_desc",
		// The full library title index begins with the same two SQLite keys.
		"plugin_items_search_title",
		"plugin_items_released_ascending",
		"plugin_items_updated_desc",
		"plugin_items_level_updated_desc",
		"plugin_items_parent_updated_desc",
		"plugin_items_union_title_desc",
		"plugin_items_union_added_desc",
	)...)
	store.RetireIndexes("plugin_library_browse_order", 3, sqlitePluginRetirements(
		"plugin_items_added_ascending",
		"plugin_items_title_descending",
		"plugin_items_level_added_desc",
		"plugin_items_level_released_desc",
		"plugin_items_level_title_desc",
	)...)
	store.RetireIndexes(titleRankPopularityMigration, 3, sqlitePluginRetirements("plugin_items_union_popularity_desc")...)
}

func sqlitePluginRetirements(names ...string) []store.RetiredIndex {
	indexes := make([]store.RetiredIndex, 0, len(names))
	for _, name := range names {
		indexes = append(indexes, store.RetiredIndex{Name: name, Only: store.SQLite})
	}
	return indexes
}
