package app

import (
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

func TestPersonalVideoFavoriteUsesLocalViewerPolicy(t *testing.T) {
	dsn, _ := store.NewTestPostgresTarget(t)
	t.Setenv(config.DatabaseURLEnv, dsn)
	a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
	})
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lib, err := a.libraries.Create(ctx, "Family videos", core.TypeHomeVideo, nil, "show", core.Presentations{
		Vela: &core.VelaPresentation{Type: "mixed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := a.localMediaService()
	root, err := svc.CreateRoot(ctx, lib.ID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const clip = "family.mp4"
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{{Op: localmedia.OpAdded, Entry: localmedia.Entry{
		RelPath: clip, Size: 1024, ModTime: time.Unix(1700000000, 0), Kind: localmedia.KindVideo,
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{RelPath: clip, Kind: "personal"}}); err != nil {
		t.Fatal(err)
	}
	items, err := svc.ListRecentPersonal(ctx, lib.ID, 1)
	if err != nil || len(items) != 1 {
		t.Fatalf("seeded personal titles: %v, error %v", items, err)
	}
	key := core.LocalKey(items[0].FileID)
	exp, err := a.newSurfaceExperience("vela")
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "personal-favorites", Product: "Vela", Platform: "Web"}
	for _, on := range []bool{true, false} {
		if err := exp.SetFavorite(ctx, owner, key, on); err != nil {
			t.Fatalf("SetFavorite(%t): %v", on, err)
		}
		item, err := exp.Item(ctx, frontend.ItemRequest{Viewer: owner, Key: key, Device: device})
		if err != nil || item.UserData.IsFavorite != on {
			t.Fatalf("favorite = %t, want %t, item error %v", item.UserData.IsFavorite, on, err)
		}
	}
	if err := a.users.SyncFriends(ctx, []plextv.Friend{{PlexID: 43, Username: "restricted", AllLibs: true}}); err != nil {
		t.Fatal(err)
	}
	users, err := a.users.Users(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var restricted *core.User
	for _, user := range users {
		if user.PlexID == 43 {
			restricted = &user
			break
		}
	}
	if restricted == nil {
		t.Fatal("restricted viewer missing")
	}
	restricted.AllowedLibraries = []core.LibraryID{core.LibraryMovies}
	if err := a.users.UpdateUser(ctx, *restricted); err != nil {
		t.Fatal(err)
	}
	if err := exp.SetFavorite(ctx, restricted, key, true); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("restricted favorite write: %v", err)
	}
	subject := favorites.Subject{Kind: favorites.KindTitle, ID: key.String()}
	if _, err := a.favorites.Set(ctx, restricted, subject, true); !errors.Is(err, favorites.ErrForbidden) {
		t.Fatalf("restricted direct favorite write: %v", err)
	}
	for _, on := range []bool{true, false} {
		if _, err := a.watchlist.Mutate(ctx, owner, key, on, watchlist.MembershipWrite); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("personal watchlist write (%t): %v", on, err)
		}
	}
	var outgoing int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM watchlist_trakt_writes WHERE item_key=?`, key).Scan(&outgoing); err != nil || outgoing != 0 {
		t.Fatalf("personal watchlist outbox entries = %d, error %v", outgoing, err)
	}
}
