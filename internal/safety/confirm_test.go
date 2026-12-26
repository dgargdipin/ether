package safety

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestConfirmPlaybackSeesDurableRestrictionBeforeCacheReload(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	users, err := auth.New(ctx, db, auth.Options{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := users.BootstrapOwner(ctx, config.Plex{OwnerPlexID: 7, OwnerUsername: "owner", Token: "server-token"}); err != nil {
		t.Fatal(err)
	}
	if err := users.SyncFriends(ctx, []plextv.Friend{{PlexID: 9, Username: "friend", Token: "friend-token", Sections: []string{"1"}}}); err != nil {
		t.Fatal(err)
	}
	friend, err := users.Authenticate(ctx, "friend-token")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	cached := *friend
	cached.AllowedLibraries = nil
	fresh, err := policy.ConfirmPlayback(ctx, &cached, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.AllowedLibraries) != 1 || fresh.AllowedLibraries[0] != 1 {
		t.Fatalf("fresh sections = %#v", fresh.AllowedLibraries)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `UPDATE auth_users SET active=0 WHERE id=?`, friend.ID); err != nil {
		t.Fatal(err)
	}
	// Bound a regression that waits on the writer, which cannot commit
	// until this call returns. Uncommitted policy must stay invisible.
	playCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := policy.ConfirmAdmission(playCtx, friend, false, time.Now()); err != nil {
		t.Fatalf("restricted admission while writer holds a pending deactivation: %v", err)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	// Keep using the viewer acquired before the update, as an in-flight
	// request would. Authenticating again would reload the auth cache.
	if _, err := policy.ConfirmPlayback(ctx, friend, false, time.Now()); err != core.PlaybackViewerInactive {
		t.Fatalf("deactivated viewer: %v", err)
	}
	if _, err := users.Authenticate(ctx, "friend-token"); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("deactivated viewer credential: %v", err)
	}
}

func TestUnrestrictedConfirmSkipsStartupWrite(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	users, err := auth.New(ctx, db, auth.Options{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := users.BootstrapOwner(ctx, config.Plex{OwnerPlexID: 7, OwnerUsername: "owner", Token: "server-token"}); err != nil {
		t.Fatal(err)
	}
	owner, err := users.Authenticate(ctx, "server-token")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policy.ConfirmPlayback(ctx, owner, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	hold, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	if _, err := hold.Exec(`UPDATE viewer_policy_epoch SET generation=generation WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	// hold keeps the write lock until the test returns, so a confirm that
	// tried to write would block until this deadline and fail whatever its
	// length. The deadline only bounds that failure; it must leave room for
	// the epoch read, which opens a fresh SQLite connection (hold has the
	// idle one) and takes hundreds of milliseconds under -race on a loaded
	// runner.
	playCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	started := time.Now()
	fresh, err := policy.ConfirmPlayback(playCtx, owner, false, time.Now())
	if err != nil {
		t.Fatalf("confirm while startup holds the database: %v after %s", err, time.Since(started))
	}
	if fresh == nil || fresh.ID != owner.ID {
		t.Fatalf("viewer %#v", fresh)
	}
}
