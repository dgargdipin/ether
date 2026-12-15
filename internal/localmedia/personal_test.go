package localmedia_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	_ "github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPersonalDirectoryTreePruningAnd10kPaging(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	db := store.OpenTest(t)
	svc, err := localmedia.New(db, localmedia.Options{
		Now:   func() time.Time { return now },
		Yield: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	const libID = core.LibraryID(11)
	root, err := svc.CreateRoot(ctx, libID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	addPersonal := func(changes []localmedia.Change, props []localmedia.Proposal) {
		t.Helper()
		if err := svc.ApplyChanges(ctx, root.ID, changes); err != nil {
			t.Fatal(err)
		}
		if err := svc.ApplyProposals(ctx, root.ID, props); err != nil {
			t.Fatal(err)
		}
	}

	t1 := now.Add(-3 * time.Hour)
	t2 := now.Add(-2 * time.Hour)
	t3 := now.Add(-1 * time.Hour)
	addPersonal([]localmedia.Change{
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Family/2019/a.mp4", Size: 100, ModTime: t1, Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 1}}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Family/2019/b.mp4", Size: 200, ModTime: t3, Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 2}}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "Trips/road.mp4", Size: 300, ModTime: t2, Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 3}}},
	}, []localmedia.Proposal{
		{RelPath: "Family/2019/a.mp4", Kind: "personal"},
		{RelPath: "Family/2019/b.mp4", Kind: "personal"},
		{RelPath: "Trips/road.mp4", Kind: "personal"},
	})

	rootPage, err := svc.ListPersonalDirectory(ctx, libID, "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rootPage.Total != 2 || rootPage.FolderTotal != 2 || len(rootPage.Folders) != 2 || rootPage.Folders[0].Name != "Family" || rootPage.Folders[1].Name != "Trips" {
		t.Fatalf("root directory: %+v", rootPage)
	}
	family := rootPage.Folders[0]
	if family.ChildCount != 1 {
		t.Fatalf("Family childCount = %d, want 1", family.ChildCount)
	}
	famPage, err := svc.ListPersonalDirectory(ctx, libID, family.Path, 50, 0)
	if err != nil || len(famPage.Folders) != 1 || famPage.Folders[0].Name != "2019" || famPage.Folders[0].ParentID != family.ID {
		t.Fatalf("Family page: %+v, %v", famPage, err)
	}
	y2019 := famPage.Folders[0]
	leafPage, err := svc.ListPersonalDirectory(ctx, libID, y2019.Path, 50, 0)
	if err != nil || len(leafPage.Items) != 2 || leafPage.Items[0].Title != "a" || leafPage.Items[1].Title != "b" || leafPage.Items[0].ParentFolderID != y2019.ID {
		t.Fatalf("2019 leaf page: %+v, %v", leafPage, err)
	}

	recent, err := svc.ListRecentPersonal(ctx, libID, 10)
	if err != nil || len(recent) != 3 || recent[0].Title != "b" || recent[1].Title != "road" || recent[2].Title != "a" {
		t.Fatalf("recent mtime order: %+v, %v", recent, err)
	}

	// Viewer restriction hides folders and items of another library.
	restricted := core.WithCatalogViewer(ctx, &core.User{ID: 2, AllowedLibraries: []core.LibraryID{99}})
	if _, err := svc.GetPersonalFolder(restricted, family.ID); !errors.Is(err, localmedia.ErrNotFound) {
		t.Fatalf("restricted GetPersonalFolder err = %v", err)
	}
	if _, _, err := svc.GetPersonalItem(restricted, leafPage.Items[0].FileID); !errors.Is(err, localmedia.ErrNotFound) {
		t.Fatalf("restricted GetPersonalItem err = %v", err)
	}

	// Unmatching Trips/road.mp4 prunes the empty Trips folder.
	tripsPage, err := svc.ListPersonalDirectory(ctx, libID, "Trips", 10, 0)
	if err != nil || len(tripsPage.Items) != 1 {
		t.Fatalf("Trips page: %+v, %v", tripsPage, err)
	}
	if err := svc.Unmatch(ctx, tripsPage.Items[0].FileID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetPersonalFolderByPath(ctx, libID, "Trips"); !errors.Is(err, localmedia.ErrNotFound) {
		t.Fatalf("expected Trips folder pruned after last item unmatched, got %v", err)
	}

	// 10,000-file folder pages cleanly via SQL LIMIT/OFFSET.
	const totalBulk = 10_000
	changes := make([]localmedia.Change, totalBulk)
	props := make([]localmedia.Proposal, totalBulk)
	for i := range totalBulk {
		rel := fmt.Sprintf("Archive/clip_%05d.mp4", i)
		changes[i] = localmedia.Change{
			Op: localmedia.OpAdded,
			Entry: localmedia.Entry{
				RelPath: rel,
				Size:    1024,
				ModTime: now.Add(time.Duration(i) * time.Second),
				Kind:    localmedia.KindVideo,
			},
		}
		props[i] = localmedia.Proposal{RelPath: rel, Kind: "personal"}
	}
	// Keep one old leaf at its split boundary and seed a viewer's state for
	// an existing item and a file that has yet to join the folder.
	if err := svc.ApplyChanges(ctx, root.ID, changes); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyProposals(ctx, root.ID, props[:128]); err != nil {
		t.Fatal(err)
	}
	const splitViewer = 43
	for _, i := range []int{0, 128} {
		var id int64
		if err := db.QueryRowContext(ctx, "SELECT id FROM local_files WHERE root_id=? AND relpath=?", root.ID, props[i].RelPath).Scan(&id); err != nil {
			t.Fatal(err)
		}
		key := core.LocalKey(id)
		if _, err := db.ExecContext(ctx, "INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(?,?,1)", splitViewer, key); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at) VALUES(?,'title',?,0)", splitViewer, key.String()); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.ApplyProposals(ctx, root.ID, props[128:]); err != nil {
		t.Fatal(err)
	}
	selected := true
	ordered := localmedia.PersonalBrowse{Scope: "Archive", Videos: true, Limit: 10, ViewerID: splitViewer,
		Secondary: localmedia.PersonalSecondarySort(core.SortTitle, false)}
	for _, filter := range []struct{ watched, favorite *bool }{{&selected, nil}, {nil, &selected}} {
		ordered.Watched, ordered.Favorite = filter.watched, filter.favorite
		p, err := svc.BrowsePersonal(ctx, libID, ordered)
		if err != nil || p.Total != 2 || len(p.Items) != 2 ||
			p.Items[0].Title != "clip 00000" || p.Items[1].Title != "clip 00128" {
			t.Fatalf("viewer counts after bulk rank split: %+v, %v", p, err)
		}
	}

	firstPage, err := svc.ListPersonalDirectory(ctx, libID, "Archive", 50, 0)
	if err != nil || firstPage.Total != totalBulk || len(firstPage.Items) != 50 || firstPage.Items[0].Title != "clip 00000" || firstPage.Items[49].Title != "clip 00049" {
		t.Fatalf("10k first page: total=%d len=%d err=%v", firstPage.Total, len(firstPage.Items), err)
	}
	midPage, err := svc.ListPersonalDirectory(ctx, libID, "Archive", 50, 5000)
	if err != nil || midPage.Total != totalBulk || len(midPage.Items) != 50 || midPage.Items[0].Title != "clip 05000" {
		t.Fatalf("10k mid page: total=%d len=%d first=%+v err=%v", midPage.Total, len(midPage.Items), midPage.Items, err)
	}
	tailPage, err := svc.ListPersonalDirectory(ctx, libID, "Archive", 50, 9975)
	if err != nil || len(tailPage.Items) != 25 || tailPage.Items[24].Title != "clip 09999" {
		t.Fatalf("10k tail page: len=%d err=%v", len(tailPage.Items), err)
	}
	console, err := svc.ListPersonal(ctx, 0, 1, 9999)
	if err != nil || len(console) != 1 || console[0].Title != "clip 09999" {
		t.Fatalf("unscoped console rank: %+v, %v", console, err)
	}
	restrictedConsole := core.WithCatalogViewer(ctx, &core.User{ID: 7, AllowedLibraries: []core.LibraryID{libID, 99}})
	console, err = svc.ListPersonal(restrictedConsole, 0, 1, 9999)
	if err != nil || len(console) != 1 || console[0].Title != "clip 09999" {
		t.Fatalf("allowed console rank: %+v, %v", console, err)
	}
	sorted, err := svc.BrowsePersonal(ctx, libID, localmedia.PersonalBrowse{Scope: "Archive", Videos: true, Limit: 1,
		Secondary: localmedia.PersonalSecondarySort(core.SortTitle, true)})
	if err != nil || len(sorted.Items) != 1 || sorted.Items[0].Title != "clip 09999" {
		t.Fatalf("canonical descending title rank: %+v, %v", sorted, err)
	}

	anchor := core.LocalKey(tailPage.Items[10].FileID)
	adjacent, err := svc.BrowsePersonal(ctx, libID, localmedia.PersonalBrowse{Scope: "Archive", Videos: true, AdjacentTo: anchor})
	if err != nil || adjacent.Total != 3 || len(adjacent.Items) != 3 || adjacent.Items[0].Title != "clip 09984" {
		t.Fatalf("adjacent page: total=%d items=%+v err=%v", adjacent.Total, adjacent.Items, err)
	}

	for _, f := range []core.StringFilter{
		{Op: "=", Value: "09999"},
		{Op: "==", Value: "CLIP 09999"},
		{Op: "<=", Value: "clip 09999"},
		{Op: ">=", Value: "9999"},
	} {
		p, err := svc.BrowsePersonal(ctx, libID, localmedia.PersonalBrowse{Scope: "Archive", Videos: true, Limit: 1, TitleFilters: []core.StringFilter{f}})
		if err != nil || len(p.Items) != 1 || p.Items[0].Title != "clip 09999" {
			t.Fatalf("personal search %+v: %+v, %v", f, p, err)
		}
	}

	// The only watched item is past the old 5,000-candidate window.
	last := tailPage.Items[24]
	const viewerID = 42
	if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(?,?,1)`, viewerID, core.LocalKey(last.FileID)); err != nil {
		t.Fatal(err)
	}
	watched := true
	q := localmedia.PersonalBrowse{Scope: "Archive", Videos: true, Watched: &watched, ViewerID: viewerID, Limit: 50}
	filtered, err := svc.BrowsePersonal(ctx, libID, q)
	if err != nil || len(filtered.Items) != 1 || filtered.Items[0].FileID != last.FileID {
		t.Fatalf("watched page: items=%+v err=%v", filtered.Items, err)
	}
	q.After = core.LocalKey(last.FileID)
	filtered, err = svc.BrowsePersonal(ctx, libID, q)
	if err != nil || len(filtered.Items) != 0 {
		t.Fatalf("watched continuation: items=%+v err=%v", filtered.Items, err)
	}

	// The unwatched query skips a prefix that covers several full buckets.
	if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count)
		SELECT ?,file_id+?,1 FROM local_personal
		WHERE library_id=? AND parent_path='Archive' AND title<'clip 00257'`,
		viewerID, core.LocalKey(0), libID); err != nil {
		t.Fatal(err)
	}
	watched = false
	q.After = 0
	filtered, err = svc.BrowsePersonal(ctx, libID, q)
	if err != nil || filtered.Total != totalBulk-258 || len(filtered.Items) != 50 || filtered.Items[0].Title != "clip 00257" {
		t.Fatalf("dense unwatched page: total=%d items=%+v err=%v", filtered.Total, filtered.Items, err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at)
		VALUES(?,'title',?,0)`, viewerID, core.LocalKey(last.FileID).String()); err != nil {
		t.Fatal(err)
	}
	favorite := true
	q.Watched, q.Favorite = nil, &favorite
	filtered, err = svc.BrowsePersonal(ctx, libID, q)
	if err != nil || len(filtered.Items) != 1 || filtered.Items[0].FileID != last.FileID {
		t.Fatalf("favorite beyond entry 5000: items=%+v err=%v", filtered.Items, err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at)
		SELECT ?,'title',CAST(file_id+? AS TEXT),0 FROM local_personal
		WHERE library_id=? AND parent_path='Archive' AND title<'clip 00257'`,
		viewerID, core.LocalKey(0), libID); err != nil {
		t.Fatal(err)
	}
	favorite = false
	filtered, err = svc.BrowsePersonal(ctx, libID, q)
	if err != nil || filtered.Total != totalBulk-258 || len(filtered.Items) != 50 || filtered.Items[0].Title != "clip 00257" {
		t.Fatalf("dense negative favorites: %+v, %v", filtered, err)
	}

}

func TestPersonalLogicalRestorePreservesWatchRanks(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	svc, err := localmedia.New(db, localmedia.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const libID = core.LibraryID(11)
	root, err := svc.CreateRoot(ctx, libID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const file = "Archive/clip.mp4"
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{Op: localmedia.OpAdded, Entry: localmedia.Entry{
		RelPath: file, Size: 1024, Kind: localmedia.KindVideo,
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{RelPath: file, Kind: "personal"}}); err != nil {
		t.Fatal(err)
	}
	original, err := svc.ListPersonalDirectory(ctx, libID, "Archive", 1, 0)
	if err != nil || len(original.Items) != 1 {
		t.Fatalf("personal row before backup: %+v, %v", original, err)
	}
	const viewerID = 37
	key := core.LocalKey(original.Items[0].FileID)
	if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(?,?,1)`, viewerID, key); err != nil {
		t.Fatal(err)
	}
	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, db, &dump); err != nil {
		t.Fatal(err)
	}
	restored := store.OpenTest(t)
	if err := store.ImportLogical(ctx, restored, &dump); err != nil {
		t.Fatal(err)
	}
	restoredSvc, err := localmedia.New(restored, localmedia.Options{})
	if err != nil {
		t.Fatal(err)
	}
	watched := true
	page, err := restoredSvc.BrowsePersonal(ctx, libID, localmedia.PersonalBrowse{
		Scope: "Archive", Videos: true, Watched: &watched, ViewerID: viewerID,
	})
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].FileID != original.Items[0].FileID {
		t.Fatalf("restored watched page: %+v, %v", page, err)
	}
}
