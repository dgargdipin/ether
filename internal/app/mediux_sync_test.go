package app

import (
	"slices"
	"testing"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediux"
)

func TestMediUXSyncPreservesSelection(t *testing.T) {
	ref := mediux.Ref{Kind: mediux.Show, ID: 10}
	asset := func(id string, show, episode int, art string) artworkservice.MediUXPreviewAsset {
		return artworkservice.MediUXPreviewAsset{ID: id, Key: core.EpisodeKey(int64(show), 0, episode), Source: mediux.Asset{
			Set: ref, Kind: mediux.TitleCard, Art: mediux.Art{ID: art},
			Target: mediux.Target{Provider: "tmdb", ProviderID: int64(show), Season: 0, Episode: episode},
		}}
	}
	selected := asset("current", 1, 1, "old")
	selected.Version = "stamp"
	reverted := asset("reverted", 1, 2, "old")
	edited := asset("edited", 1, 3, "old")
	excluded := asset("excluded", 1, 4, "old")
	added := asset("added", 1, 5, "new")
	manual := asset("manual", 1, 6, "new")
	manual.Version = "owner:upload"
	other := asset("other", 2, 7, "new")
	app := artworkservice.MediUXApplication{
		Assets: []artworkservice.MediUXAppliedAsset{
			{MediUXPreviewAsset: selected, Status: "applied"},
			{MediUXPreviewAsset: reverted, Status: "reverted"},
			{MediUXPreviewAsset: edited, Status: "edited_after"},
		},
		Excluded: []artworkservice.MediUXSlot{{Target: excluded.Key, Kind: mediux.TitleCard}},
	}
	update := selected
	update.Source.Art.ID = "new"
	update.Version = "current snapshot"
	out, conflicts := mediuxSyncSelection(app, []artworkservice.MediUXPreviewAsset{update, reverted, edited, excluded, added, manual, other})
	var ids, editedIDs []string
	for _, item := range out {
		ids = append(ids, item.ID)
	}
	for _, conflict := range conflicts {
		editedIDs = append(editedIDs, conflict.AssetID)
	}
	if !slices.Equal(ids, []string{"current", "added"}) || !slices.Equal(editedIDs, []string{"edited", "manual"}) {
		t.Fatalf("sync selected %v, conflicts %v", ids, editedIDs)
	}
	if out[0].Version != "stamp" {
		t.Fatalf("update lost the expected applied revision: %+v", out[0])
	}
}

func TestMediUXSetIDsUseStringsForConsolePreview(t *testing.T) {
	ref := mediux.Ref{Kind: mediux.Show, ID: 27426}
	card := mediuxCard(mediux.Set{Ref: ref}, true)
	app := mediuxApplicationWire(artworkservice.MediUXApplication{Set: ref})
	if card.SetID != "27426" || app["setId"] != card.SetID {
		t.Fatalf("browse and application IDs diverged: %q and %#v", card.SetID, app["setId"])
	}
}
