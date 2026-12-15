package identity_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestInviteSingleUse(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	var viewerID int64
	err := db.QueryRow(`INSERT INTO auth_users(plex_id,created_at,updated_at) VALUES(123,0,0) RETURNING id`).Scan(&viewerID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	i, err := identity.NewInvite(db, time.Hour, time.Hour, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	secret, err := i.Create(ctx, viewerID)
	if err != nil {
		t.Fatal(err)
	}
	token, err := i.Redeem(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := identity.NewGrants(db, members{db}, time.Hour, func() time.Time { return now })
	if _, err = g.Resolve(ctx, "viewer-portal", token); err != nil {
		t.Fatal(err)
	}
	if _, err = i.Redeem(ctx, secret); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("reused invite: %v", err)
	}
	secret, err = i.Create(ctx, viewerID)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if _, err = i.Redeem(ctx, secret); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("expired invite: %v", err)
	}
	var ownerID int64
	err = db.QueryRow(`INSERT INTO auth_users(plex_id,is_owner,created_at,updated_at) VALUES(124,1,0,0) RETURNING id`).Scan(&ownerID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = i.Create(ctx, ownerID); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("owner invite: %v", err)
	}
	secret, err = i.Create(ctx, viewerID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE auth_users SET is_owner=0 WHERE id=?`, ownerID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE auth_users SET is_owner=1 WHERE id=?`, viewerID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = i.Redeem(ctx, secret); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("promoted owner invite: %v", err)
	}

	id, secret, err := i.CreateViewer(ctx, "Invited Viewer")
	if err != nil {
		t.Fatal(err)
	}
	var origin string
	var pid *int64
	if err = db.QueryRow(`SELECT origin,plex_id FROM auth_users WHERE id=?`, id).Scan(&origin, &pid); err != nil || origin != "invite" || pid != nil {
		t.Fatalf("viewer origin=%s plex=%v err=%v", origin, pid, err)
	}
	local, _ := identity.NewLocal(db)
	if _, _, err = local.Authenticate(ctx, "Invited Viewer", ""); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("empty password accepted: %v", err)
	}
	if _, err = i.Redeem(ctx, secret); err != nil {
		t.Fatal(err)
	}

}

func TestInviteRequestStaysReservedAfterViewerPurge(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	invites, err := identity.NewInvite(db, time.Hour, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("ab", 32)
	viewerID, _, err := invites.CreateViewerForRequest(ctx, "Invited Viewer", key)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := store.PurgeViewer(ctx, tx, viewerID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var linked bool
	if err := db.QueryRowContext(ctx, `SELECT viewer_id IS NOT NULL FROM identity_invite_requests`).Scan(&linked); err != nil || linked {
		t.Fatalf("purged invite request still linked=%t, query error=%v", linked, err)
	}
	if _, _, err := invites.CreateViewerForRequest(ctx, "Invited Viewer", key); !errors.Is(err, identity.ErrInviteRequestConflict) {
		t.Fatalf("retry after purge: %v", err)
	}
}
