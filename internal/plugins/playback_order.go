package plugins

import (
	"context"
	"database/sql"
	"slices"
)

// PlaybackOrder is the plugin's ordered list of source families, with an
// optional order within its release sources. Nil means undeclared.
type PlaybackOrder struct {
	Sources  []string
	Releases []string
}

func (o PlaybackOrder) Equal(other PlaybackOrder) bool {
	return (o.Sources == nil) == (other.Sources == nil) &&
		(o.Releases == nil) == (other.Releases == nil) &&
		slices.Equal(o.Sources, other.Sources) && slices.Equal(o.Releases, other.Releases)
}

func playbackOrder(settings map[string]any) PlaybackOrder {
	return PlaybackOrder{
		Sources:  orderedSourceNames(settings["playbackSources"]),
		Releases: orderedSourceNames(settings["playbackSourcesReleaseOrder"]),
	}
}

func orderedSourceNames(value any) []string {
	switch list := value.(type) {
	case []string:
		return slices.Clone(list)
	case []any:
		names := make([]string, 0, len(list))
		for _, entry := range list {
			if name, ok := entry.(string); ok && name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		return names
	default:
		return nil
	}
}

func (m *Manager) KindPlaybackOrder(ctx context.Context, pluginID string) (PlaybackOrder, error) {
	settings, err := m.HostFor(pluginID).Settings(ctx)
	return playbackOrder(settings), err
}

// Discard positive picks, misses, and candidate lists together. These share a
// row and all describe answers generated under the old source order.
func invalidatePlaybackOrder(ctx context.Context, tx *sql.Tx, pluginID string) error {
	prefix := "pk:" + pluginID + ":"
	_, err := tx.ExecContext(ctx, `DELETE FROM plugin_resolutions WHERE SUBSTR(item_ref, 1, ?) = ?`, len(prefix), prefix)
	return err
}
