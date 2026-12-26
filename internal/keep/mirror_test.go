package keep

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// After a restart the mirror is rebuilt from the database alone: a new
// Store and Mirror on the same database answer every bound title, and
// answer nothing for an unbound one.
func TestMirrorRebuildAfterRestart(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	s := fixedStore(db)
	film, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "4K"}, owner)
	if err != nil {
		t.Fatal(err)
	}
	early := core.EpisodeKey(9, 1, 3)
	earlyKeep, err := s.Add(ctx, Keep{TitleKey: early}, owner)
	if err != nil {
		t.Fatal(err)
	} // kept on its own before the show
	show, err := s.Add(ctx, Keep{TitleKey: core.ShowKey(9), Scope: ScopeShow}, owner)
	if err != nil {
		t.Fatal(err)
	}
	ep := core.EpisodeKey(9, 1, 2)
	epKeep, err := s.Add(ctx, Keep{TitleKey: ep}, owner)
	if err != nil {
		t.Fatal(err)
	} // kept on its own after the show
	unbound, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(5)}, owner)
	if err != nil {
		t.Fatal(err)
	}

	h, err := s.PutHold(ctx, Hold{ReleaseID: "film", Protocol: "torrent", ContentKey: "aa", VaultKey: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	pack, err := s.PutHold(ctx, Hold{ReleaseID: "pack", Protocol: "torrent", ContentKey: "bb"})
	if err != nil {
		t.Fatal(err)
	}
	single, err := s.PutHold(ctx, Hold{ReleaseID: "single", Protocol: "usenet", ContentKey: "nzb:file"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: 1, KeepID: film.ID, KeepRevision: film.Revision, TitleKey: film.TitleKey, HoldID: h.ID, FilePath: "/f.mkv", FileSize: 7, BoundBy: BoundByAdd}); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: 1, KeepID: show.ID, KeepRevision: show.Revision, TitleKey: core.EpisodeKey(9, 1, 1), HoldID: pack.ID, FilePath: "/e1.mkv", BoundBy: BoundByMatch}); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: 1, KeepID: show.ID, KeepRevision: show.Revision, TitleKey: ep, HoldID: pack.ID, FilePath: "/e2.mkv", BoundBy: BoundByMatch}); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: 1, KeepID: epKeep.ID, KeepRevision: epKeep.Revision, TitleKey: ep, HoldID: single.ID, BoundBy: BoundByAdd}); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: 1, KeepID: show.ID, KeepRevision: show.Revision, TitleKey: early, HoldID: pack.ID, FilePath: "/e3.mkv", BoundBy: BoundByMatch}); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: 1, KeepID: earlyKeep.ID, KeepRevision: earlyKeep.Revision, TitleKey: early, HoldID: single.ID, BoundBy: BoundByAdd}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutRoute(ctx, Route{HoldID: h.ID, AccountFP: "account", ProviderID: "rd", ItemID: "T1", Origin: OriginAdded, Status: RoutePresent}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutRoute(ctx, Route{HoldID: h.ID, AccountFP: "account", ProviderID: "tb", ItemID: "9", Origin: OriginMatched, Status: RoutePending}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutRoute(ctx, Route{HoldID: pack.ID, AccountFP: "account", ProviderID: "ad", ItemID: "P", Origin: OriginMatched, Status: RoutePresent}); err != nil {
		t.Fatal(err)
	}

	accounts := map[string]string{"rd": "account", "tb": "account", "ad": "account"}
	var before Mirror
	if _, ok := before.Lookup(film.TitleKey, AutoSlot, accounts); ok || before.Len() != 0 {
		t.Fatal("an unbuilt mirror answered")
	}
	// "Restart": a fresh store and mirror over the same rows.
	var m Mirror
	if err := m.Rebuild(ctx, fixedStore(db)); err != nil {
		t.Fatal(err)
	}
	if m.Len() != 4 {
		t.Fatalf("mirror holds %d titles, want 4", m.Len())
	}
	got, ok := m.Lookup(film.TitleKey, AutoSlot, accounts)
	if !ok || got.KeepID != film.ID || got.HoldID != h.ID || got.ReleaseID != "film" || got.VaultKey != "v1" || got.FilePath != "/f.mkv" ||
		got.FileSize != 7 || got.Profile != "4K" || got.Revision != film.Revision || len(got.Routes) != 2 ||
		got.Routes[0] != (HeldRoute{AccountFP: "account", ProviderID: "rd", ItemID: "T1", Origin: OriginAdded, Status: RoutePresent}) || got.Routes[1].Status != RoutePending {
		t.Fatalf("film %+v %v", got, ok)
	}
	if e1, ok := m.Lookup(core.EpisodeKey(9, 1, 1), AutoSlot, accounts); !ok || e1.KeepID != show.ID || e1.FilePath != "/e1.mkv" || len(e1.Routes) != 1 {
		t.Fatalf("episode of a kept show %+v %v", e1, ok)
	}
	// An episode kept on its own wins over the kept show's binding,
	// whichever keep is older.
	if e2, ok := m.Lookup(ep, AutoSlot, accounts); !ok || e2.KeepID != epKeep.ID || e2.ReleaseID != "single" || len(e2.Routes) != 0 {
		t.Fatalf("episode kept after its show %+v %v", e2, ok)
	}
	if e3, ok := m.Lookup(early, AutoSlot, accounts); !ok || e3.KeepID != earlyKeep.ID || e3.ReleaseID != "single" {
		t.Fatalf("episode kept before its show %+v %v", e3, ok)
	}
	if _, ok := m.Lookup(unbound.TitleKey, AutoSlot, accounts); ok {
		t.Fatal("an unbound keep is in the mirror")
	}
	if _, ok := m.Lookup(film.TitleKey, "hdr", accounts); ok {
		t.Fatal("another slot answered")
	}

	// Unkeep, rebuild: gone.
	if _, err := s.RemoveReason(ctx, film.ID, owner); err != nil {
		t.Fatal(err)
	}
	if err := m.Rebuild(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Lookup(film.TitleKey, AutoSlot, accounts); ok || m.Len() != 3 {
		t.Fatalf("unkept film still in the mirror (len %d)", m.Len())
	}
}

// Lookup reads memory only: it answers after the database is closed.
func TestMirrorLookupNeedsNoDatabase(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	s := fixedStore(db)
	k, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.PutHold(ctx, Hold{ReleaseID: "r", Protocol: "torrent", ContentKey: "aa"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: 1, KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, HoldID: h.ID, BoundBy: BoundByAdd}); err != nil {
		t.Fatal(err)
	}
	var m Mirror
	if err := m.Rebuild(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if got, ok := m.Lookup(k.TitleKey, AutoSlot, nil); !ok || got.HoldID != h.ID {
		t.Fatalf("lookup with the database closed %+v %v", got, ok)
	}
	// A failed rebuild keeps the last snapshot.
	if err := m.Rebuild(ctx, s); err == nil {
		t.Fatal("rebuild on a closed database succeeded")
	}
	if _, ok := m.Lookup(k.TitleKey, AutoSlot, nil); !ok {
		t.Fatal("a failed rebuild dropped the mirror")
	}
}

type mirrorSource struct {
	querier
	mirror *Mirror
}

func (s mirrorSource) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if s.mirror.rebuild.TryLock() {
		s.mirror.rebuild.Unlock()
		return nil, errors.New("another rebuild could start while reading the snapshot")
	}
	return s.querier.QueryContext(ctx, q, args...)
}

func TestRebuildSerializesSnapshots(t *testing.T) {
	s, _, _ := newTestStore(t)
	var m Mirror
	s.db = mirrorSource{s.db, &m}
	check(t, m.Rebuild(t.Context(), s))
}
