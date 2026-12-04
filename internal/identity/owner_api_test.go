package identity

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestIssueOwnerAPIStoresNamedScopedGrant(t *testing.T) {
	ctx := context.Background()
	db, g, now := ownerAPIFixture(t)
	token, rec, err := g.IssueOwnerAPI(ctx, 1, "plugin dev", ScopeFull, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	hash, ok := grantHash(token)
	if !ok || !strings.HasPrefix(token, core.GrantCredentialPrefix) {
		t.Fatal("issued token is not an Ether grant credential")
	}
	if rec.ID != hash || rec.Name != "plugin dev" || rec.Scope != ScopeFull || rec.Created != now.UnixMilli() || rec.LastUsed != 0 {
		t.Fatalf("record = %+v", rec)
	}
	var surface, deviceID, client, product, scopes string
	var lastUsed, expires int64
	if err := db.QueryRowContext(ctx, `SELECT surface,device_id,client,product,scopes,last_used,expires FROM identity_grants WHERE hash=?`, hash).Scan(&surface, &deviceID, &client, &product, &scopes, &lastUsed, &expires); err != nil {
		t.Fatal(err)
	}
	if surface != SurfaceOwnerAPI || client != "plugin dev" || product != "Ether Owner API" || scopes != ScopeFull || lastUsed != 0 || expires != ownerAPINoExpiry {
		t.Fatalf("stored row: surface=%q client=%q product=%q scopes=%q last_used=%d expires=%d", surface, client, product, scopes, lastUsed, expires)
	}
	if !strings.HasPrefix(deviceID, SurfaceOwnerAPI+"-") {
		t.Fatalf("device id %q", deviceID)
	}
	if strings.Contains(deviceID, hash) || strings.Contains(deviceID, token[len(core.GrantCredentialPrefix):]) {
		t.Fatalf("device id %q is derived from the credential", deviceID)
	}
	_, other, err := g.IssueOwnerAPI(ctx, 1, "plugin dev", ScopeFull, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var otherDevice string
	if err := db.QueryRowContext(ctx, `SELECT device_id FROM identity_grants WHERE hash=?`, other.ID).Scan(&otherDevice); err != nil {
		t.Fatal(err)
	}
	if otherDevice == deviceID {
		t.Fatal("two tokens share a device id")
	}

	viewer, scope, err := g.ResolveOwnerAPI(ctx, token)
	if err != nil || viewer.ID != 1 || !viewer.IsOwner || scope != ScopeFull {
		t.Fatalf("ResolveOwnerAPI: viewer=%+v scope=%q err=%v", viewer, scope, err)
	}
	viewer, scopesOut, err := g.ResolveScoped(ctx, SurfaceOwnerAPI, token)
	if err != nil || viewer.ID != 1 || !slices.Equal(scopesOut, []string{ScopeFull}) {
		t.Fatalf("ResolveScoped: viewer=%+v scopes=%v err=%v", viewer, scopesOut, err)
	}
}

func TestIssueOwnerAPIRequiresOneExplicitScope(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	for _, scope := range []string{"", " ", "admin", "Read", " read", "full ", "read full", "read read"} {
		if _, _, err := g.IssueOwnerAPI(ctx, 1, "script", scope, time.Time{}); err == nil {
			t.Fatalf("scope %q was accepted", scope)
		}
	}
	for _, name := range []string{"", "   ", strings.Repeat("n", ownerAPINameMax+1), "line\nbreak"} {
		if _, _, err := g.IssueOwnerAPI(ctx, 1, name, ScopeRead, time.Time{}); err == nil {
			t.Fatalf("name %q was accepted", name)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,is_owner,active,created_at,updated_at) VALUES(2,200,0,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.IssueOwnerAPI(ctx, 2, "script", ScopeRead, time.Time{}); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("non-owner issue: %v", err)
	}
	// The surface is minted only by IssueOwnerAPI: no other issuer may
	// create an owner-api row with a default or caller-chosen shape.
	if _, err := g.IssueScoped(ctx, 1, SurfaceOwnerAPI, core.Device{ID: "x"}, []string{ScopeRead}); err == nil {
		t.Fatal("IssueScoped minted an owner API grant")
	}
	if _, err := g.Issue(ctx, 1, nil, SurfaceOwnerAPI, core.Device{ID: "x"}); err == nil {
		t.Fatal("Issue minted an owner API grant")
	}
	if _, err := g.IssueOwnerLogin(ctx, 1, nil, SurfaceOwnerAPI, core.Device{ID: "x"}); err == nil {
		t.Fatal("IssueOwnerLogin minted an owner API grant")
	}
	q, err := NewQuickConnect(db, time.Minute, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.Initiate(ctx, SurfaceOwnerAPI, core.Device{ID: "x"}); err == nil {
		t.Fatal("Quick Connect started an owner API pairing")
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM identity_grants`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("grants written: %d (%v)", n, err)
	}
}

// A row on the owner-api surface that does not carry exactly one known
// scope, or whose owner lost the owner role, never resolves.
func TestResolveOwnerAPIRefusesMalformedOrDemoted(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	for _, scope := range []string{"", "admin", "full read"} {
		token, _ := ownerAPIRow(t, db, 1, "bad", scope, 1)
		if _, _, err := g.ResolveOwnerAPI(ctx, token); !errors.Is(err, core.ErrUnauthorized) {
			t.Fatalf("scope %q resolved: %v", scope, err)
		}
		if _, _, err := g.ResolveScoped(ctx, SurfaceOwnerAPI, token); !errors.Is(err, core.ErrUnauthorized) {
			t.Fatalf("scope %q resolved through ResolveScoped: %v", scope, err)
		}
	}
	token, _, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE auth_users SET is_owner=0 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("demoted owner resolved: %v", err)
	}
}

func TestOwnerAPIHasNoIdleExpiry(t *testing.T) {
	ctx := context.Background()
	db, g, now := ownerAPIFixture(t)
	token, rec, err := g.IssueOwnerAPI(ctx, 1, "monthly report", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	console, err := g.IssueOwnerLogin(ctx, 1, nil, "owner", core.Device{Client: "Ether browser"})
	if err != nil {
		t.Fatal(err)
	}
	// Far past the one-hour TTL and the prune grace, unused all the while.
	*now = now.Add(90 * 24 * time.Hour)
	if _, err := g.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Resolve(ctx, "owner", console); err == nil {
		t.Fatal("the console grant should have idled out")
	}
	if _, scope, err := g.ResolveOwnerAPI(ctx, token); err != nil || scope != ScopeRead {
		t.Fatalf("owner API token after 90 idle days: scope=%q err=%v", scope, err)
	}
	g.flushTouches(ctx)
	list, err := g.ListOwnerAPI(ctx, 1)
	if err != nil || len(list) != 1 || list[0].ID != rec.ID || list[0].LastUsed != now.UnixMilli() {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	// Revoked tokens are still pruned once the grace period passes.
	if ok, err := g.RevokeSurface(ctx, 1, SurfaceOwnerAPI, rec.ID); err != nil || !ok {
		t.Fatalf("revoke: %v %v", ok, err)
	}
	*now = now.Add(8 * 24 * time.Hour)
	if _, err := g.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM identity_grants WHERE hash=?`, rec.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("revoked token kept: %d (%v)", n, err)
	}
}

func TestOwnerAPIRevokeLeavesSiblingsAndConsole(t *testing.T) {
	ctx := context.Background()
	_, g, _ := ownerAPIFixture(t)
	first, firstRec, err := g.IssueOwnerAPI(ctx, 1, "deploy", ScopeFull, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	second, secondRec, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	mcp, err := g.IssueScoped(ctx, 1, SurfaceMCP, core.Device{ID: "mcp-1", Client: "Desktop"}, []string{ScopeRead})
	if err != nil {
		t.Fatal(err)
	}
	console, err := g.IssueOwnerLogin(ctx, 1, nil, "owner", core.Device{Client: "Ether browser"})
	if err != nil {
		t.Fatal(err)
	}
	// The listed id only revokes on its own surface.
	if ok, err := g.RevokeSurface(ctx, 1, SurfaceMCP, firstRec.ID); err != nil || ok {
		t.Fatalf("revoked through the MCP surface: %v %v", ok, err)
	}
	if ok, err := g.RevokeSurface(ctx, 2, SurfaceOwnerAPI, firstRec.ID); err != nil || ok {
		t.Fatalf("revoked by another viewer: %v %v", ok, err)
	}
	if ok, err := g.RevokeSurface(ctx, 1, SurfaceOwnerAPI, firstRec.ID); err != nil || !ok {
		t.Fatalf("revoke: %v %v", ok, err)
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, first); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("revoked token resolved: %v", err)
	}
	if _, scope, err := g.ResolveOwnerAPI(ctx, second); err != nil || scope != ScopeRead {
		t.Fatalf("sibling after revoke: %q %v", scope, err)
	}
	if _, _, err := g.ResolveScoped(ctx, SurfaceMCP, mcp); err != nil {
		t.Fatalf("MCP grant after revoke: %v", err)
	}
	if _, err := g.Resolve(ctx, "owner", console); err != nil {
		t.Fatalf("console grant after revoke: %v", err)
	}
	list, err := g.ListOwnerAPI(ctx, 1)
	if err != nil || len(list) != 1 || list[0].ID != secondRec.ID {
		t.Fatalf("list after revoke = %+v err=%v", list, err)
	}
	// Signing out everywhere leaves the remaining token working.
	if _, err := g.SignOutViewer(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Resolve(ctx, "owner", console); err == nil {
		t.Fatal("console grant survived sign-out")
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, second); err != nil {
		t.Fatalf("token after sign-out: %v", err)
	}
}

// The list carries metadata only, and its last-used time includes a touch
// still waiting for the writer.
func TestListOwnerAPIMetadataAndPendingTouch(t *testing.T) {
	ctx := context.Background()
	db, g, now := ownerAPIFixture(t)
	created := now.UnixMilli()
	token, rec, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	list, err := g.ListOwnerAPI(ctx, 1)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if list[0] != (OwnerAPIGrant{ID: rec.ID, Name: "monitor", Scope: ScopeRead, Created: created, LastUsed: 0}) {
		t.Fatalf("fresh token: %+v", list[0])
	}
	raw, err := json.Marshal(list[0])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"createdAt", "expiresAt", "id", "lastUsed", "name", "scope"}) {
		t.Fatalf("listed fields %v", keys)
	}
	if strings.Contains(string(raw), token[len(core.GrantCredentialPrefix):]) {
		t.Fatal("list carries the secret")
	}

	ddl := `CREATE TRIGGER block_grant_update BEFORE UPDATE ON identity_grants BEGIN SELECT RAISE(ABORT, 'write slot busy'); END`
	if store.DialectOf(db) == store.Postgres {
		if _, err := db.ExecContext(ctx, `CREATE FUNCTION block_grant_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'write slot busy'; END $$`); err != nil {
			t.Fatal(err)
		}
		ddl = `CREATE TRIGGER block_grant_update BEFORE UPDATE ON identity_grants FOR EACH ROW EXECUTE FUNCTION block_grant_update()`
	}
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(5 * time.Minute)
	if _, _, err := g.ResolveOwnerAPI(ctx, token); err != nil {
		t.Fatal(err)
	}
	g.flushTouches(ctx)
	if _, ok := g.pendingTouch(grantTouchKey{hash: rec.ID, surface: SurfaceOwnerAPI}); !ok {
		t.Fatal("the touch should still be queued behind the blocked writer")
	}
	list, err = g.ListOwnerAPI(ctx, 1)
	if err != nil || len(list) != 1 || list[0].LastUsed != now.UnixMilli() {
		t.Fatalf("list with a queued touch = %+v err=%v", list, err)
	}
}

// Every node shares the grant rows: a token issued on one node works on
// another, a revoke on either ends it everywhere, and last-used written by
// one node lists on the other.
func TestOwnerAPIAcrossNodes(t *testing.T) {
	ctx := context.Background()
	db, nodeA, now := ownerAPIFixture(t)
	nodeB, err := NewGrants(db, touchViewer{db}, time.Hour, func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	token, rec, err := nodeA.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	if _, scope, err := nodeB.ResolveOwnerAPI(ctx, token); err != nil || scope != ScopeRead {
		t.Fatalf("node B resolve: %q %v", scope, err)
	}
	nodeB.flushTouches(ctx)
	list, err := nodeA.ListOwnerAPI(ctx, 1)
	if err != nil || len(list) != 1 || list[0].LastUsed != now.UnixMilli() {
		t.Fatalf("node A list = %+v err=%v", list, err)
	}
	if ok, err := nodeB.RevokeSurface(ctx, 1, SurfaceOwnerAPI, rec.ID); err != nil || !ok {
		t.Fatalf("node B revoke: %v %v", ok, err)
	}
	if _, _, err := nodeA.ResolveOwnerAPI(ctx, token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("node A resolved a token node B revoked: %v", err)
	}
}
