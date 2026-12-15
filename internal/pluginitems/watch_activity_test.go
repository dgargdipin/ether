package pluginitems

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestWatchActivityScopesPluginAndViewer(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	setupViewerStateTables(t, db)
	decl := plugins.MediaKindMeta{
		Key: "doc", Label: "Docs", Library: plugins.KindLibraryDecl{Name: "Docs"},
		Levels: []plugins.KindLevel{{Key: "doc", Label: "Doc", Playable: true}},
		Browse: plugins.KindBrowseDecl{Sorts: []string{"title"}},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	itemKey := func(plugin string, library core.LibraryID) core.RatingKey {
		t.Helper()
		if _, err := s.UpsertKind(ctx, plugin, library, decl, false); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpsertItems(ctx, plugin, "doc", []core.KindItem{{ID: "same-id", Level: "doc", Title: "Doc", Playable: true}}); err != nil {
			t.Fatal(err)
		}
		item, _, err := s.GetByExternal(ctx, plugin, "doc", "same-id")
		if err != nil {
			t.Fatal(err)
		}
		return item.Key
	}
	own := itemKey("org.example.first", 40)
	other := itemKey("org.example.second", 41)
	_, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at) VALUES (7,?,0,100),(7,?,1,200),(8,?,1,300),(7,?,1,400)`, own, other, own, core.MovieKey(32))
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.WatchActivity(ctx, 7, "org.example.first")
	ref := core.NewItemRef("org.example.first", "doc", "same-id")
	if err != nil || len(got) != 1 || !got[ref].Equal(time.Unix(0, 100)) {
		t.Fatalf("history = %v, %v", got, err)
	}
}
