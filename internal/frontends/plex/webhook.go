package plex

import (
	"github.com/braedonsaunders/ether/internal/frontend"
)

// WebhookPlayer is the playing device as Plex webhooks describe it.
type WebhookPlayer struct {
	Local         bool
	PublicAddress string
	Title         string
	UUID          string
}

// PlaybackWebhookPayload applies the same primary GUID, external IDs, rating
// key, and account ID as the Plex frontend.
func PlaybackWebhookPayload(event, serverName, machineID string, viewer frontend.User, title *frontend.Title, player WebhookPlayer) any {
	guids := make([]map[string]string, 0, 3)
	for _, g := range externalGuids(title) {
		// The frontend model uses custom plex tags instead of encoding/json.
		guids = append(guids, map[string]string{"id": g.ID})
	}
	metadata := map[string]any{
		"ratingKey": title.Key.String(),
		"key":       metadataKey(title.Key, title.Type),
		"type":      string(title.Type),
		"title":     title.Title,
		"year":      title.Year,
		"guid":      guidFor(title),
		"Guid":      guids,
	}
	if title.Type == frontend.TypeEpisode {
		metadata["grandparentTitle"] = title.ShowTitle
		metadata["parentIndex"] = title.Season
		metadata["index"] = title.Episode
	}
	return map[string]any{
		"event": event,
		"user":  viewer.IsOwner,
		"owner": true,
		"Account": map[string]any{
			"id": plexAccountID(viewer), "title": plexAccountName(viewer),
		},
		"Server": map[string]string{
			"title": serverName, "uuid": machineID,
		},
		"Player": map[string]any{
			"local": player.Local, "publicAddress": player.PublicAddress,
			"title": player.Title, "uuid": player.UUID,
		},
		"Metadata": metadata,
	}
}
