package plex

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestPlaybackWebhookEpisodePayload(t *testing.T) {
	viewer := frontend.User{ID: 7, PlexID: 12345, Username: "viewer"}
	title := &frontend.Title{
		Key: frontend.EpisodeKey(100, 2, 3), Type: frontend.TypeEpisode,
		Title: "Episode", ShowTitle: "Series", Season: 2, Episode: 3, Year: 2025,
		IDs: frontend.IDs{IMDB: "tt123", TMDB: 456, TVDB: 789}, ShowIDs: frontend.IDs{TMDB: 100},
	}
	got, err := json.Marshal(PlaybackWebhookPayload("media.scrobble", "Ether", "machine", viewer, title, WebhookPlayer{}))
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Event   string
		Owner   bool
		User    bool
		Account struct {
			ID int64
		}
		Metadata struct {
			RatingKey        string
			Type             string
			GrandparentTitle string
			ParentIndex      int
			Index            int
			GUID             string                `json:"guid"`
			Guid             []struct{ ID string } `json:"Guid"`
		}
	}
	if err := json.Unmarshal(got, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Event != "media.scrobble" || !payload.Owner || payload.User || payload.Account.ID != viewer.PlexID {
		t.Fatalf("unexpected webhook envelope: %s", got)
	}
	md := payload.Metadata
	if md.RatingKey != title.Key.String() || md.Type != "episode" || md.GrandparentTitle != "Series" ||
		md.ParentIndex != 2 || md.Index != 3 || md.GUID != "com.plexapp.agents.themoviedb://100/2/3?lang=en" {
		t.Fatalf("unexpected episode metadata: %s", got)
	}
	var ids []string
	for _, g := range md.Guid {
		ids = append(ids, g.ID)
	}
	if !reflect.DeepEqual(ids, []string{"imdb://tt123", "tmdb://456", "tvdb://789"}) {
		t.Fatalf("unexpected external IDs: %v", ids)
	}
}
