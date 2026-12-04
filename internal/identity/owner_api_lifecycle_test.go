package identity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// hookViewer stands in for a node's cached viewer lookup: when armed, it
// runs a membership change in the shared database and still answers with
// the viewer it had cached, as a node that has not seen the change would.
type hookViewer struct {
	db   *sql.DB
	hook func()
}

func (v *hookViewer) ActiveUser(ctx context.Context, id int64) (*core.User, error) {
	if v.hook != nil {
		hook := v.hook
		v.hook = nil
		hook()
		return &core.User{ID: id, IsOwner: true}, nil
	}
	return touchViewer{v.db}.ActiveUser(ctx, id)
}

// dropOwnerAPITrigger removes the database trigger that ends owner API tokens
// when their owner leaves, so a test can show that the resolve and touch
// paths check the owner on their own.
func dropOwnerAPITrigger(t *testing.T, db *sql.DB) {
	t.Helper()
	drop := `DROP TRIGGER IF EXISTS identity_owner_api_owner_lost`
	if store.DialectOf(db) == store.Postgres {
		drop += ` ON auth_users`
	}
	if _, err := db.ExecContext(context.Background(), drop); err != nil {
		t.Fatal(err)
	}
}

func viewerActivityRows(t *testing.T, db *sql.DB, viewerID int64) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM identity_viewer_times WHERE viewer_id=?`, viewerID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func grantLastUsed(t *testing.T, db *sql.DB, hash string) int64 {
	t.Helper()
	var lastUsed int64
	if err := db.QueryRowContext(context.Background(), `SELECT last_used FROM identity_grants WHERE hash=?`, hash).Scan(&lastUsed); err != nil {
		t.Fatal(err)
	}
	return lastUsed
}

// A disabled owner's tokens end for good: enabling the viewer again does not
// bring back a token issued before.
func TestOwnerAPITokenEndsWhenOwnerDisabled(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	token, rec, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE auth_users SET active=0 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("disabled owner resolved: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE auth_users SET active=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("token issued before the owner was disabled works again: %v", err)
	}
	if !grantRevoked(t, db, rec.ID) {
		t.Fatal("token row not revoked")
	}
	if _, fresh, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{}); err != nil || grantRevoked(t, db, fresh.ID) {
		t.Fatalf("a new token after re-enabling: %v", err)
	}
}

// Ownership moving to another Plex account ends the old owner's tokens, and
// reclaiming ownership on the same viewer row does not revive them.
func TestOwnerAPITokenEndsOnOwnershipTransfer(t *testing.T) {
	ctx := context.Background()
	db := testDBWithOwnerAPITrigger(t)
	service, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetOwner(ctx, plextv.Account{ID: 100, Username: "first"}, ""); err != nil {
		t.Fatal(err)
	}
	var ownerID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM auth_users WHERE plex_id=100`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	g, err := NewGrants(db, service, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, rec, err := g.IssueOwnerAPI(ctx, ownerID, "deploy", ScopeFull, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, token); err != nil {
		t.Fatal(err)
	}
	if err := service.SetOwner(ctx, plextv.Account{ID: 200, Username: "second"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("token resolved after ownership moved: %v", err)
	}
	if err := service.SetOwner(ctx, plextv.Account{ID: 100, Username: "first"}, ""); err != nil {
		t.Fatal(err)
	}
	var owner, active int
	if err := db.QueryRowContext(ctx, `SELECT is_owner,active FROM auth_users WHERE id=?`, ownerID).Scan(&owner, &active); err != nil || owner != 1 || active != 1 {
		t.Fatalf("reclaim did not restore the viewer row: owner=%d active=%d err=%v", owner, active, err)
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("token works again after ownership was reclaimed: %v", err)
	}
	if !grantRevoked(t, db, rec.ID) {
		t.Fatal("token row not revoked")
	}
}

func testDBWithOwnerAPITrigger(t *testing.T) *sql.DB {
	t.Helper()
	db, _, _ := ownerAPIFixture(t)
	if _, err := db.ExecContext(context.Background(), `DELETE FROM auth_users`); err != nil {
		t.Fatal(err)
	}
	return db
}

// Removing the viewer still removes its tokens.
func TestOwnerAPITokenDeletedWithViewer(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	if _, _, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM auth_users WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM identity_grants WHERE surface=?`, SurfaceOwnerAPI).Scan(&n); err != nil || n != 0 {
		t.Fatalf("tokens left after the viewer was deleted: %d (%v)", n, err)
	}
}

// The stored scope must be exactly read or full: a padded value is refused,
// not trimmed into a valid one.
func TestResolveOwnerAPIRequiresExactStoredScope(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	for _, scope := range []string{" full ", "full ", " read", "read\t", "\nfull"} {
		token, _ := ownerAPIRow(t, db, 1, "padded", scope, 1)
		if _, _, err := g.ResolveOwnerAPI(ctx, token); !errors.Is(err, core.ErrUnauthorized) {
			t.Fatalf("stored scope %q resolved: %v", scope, err)
		}
	}
}

// The owner and grant checks are made by the final authorization query, not
// taken from an earlier read or from a node's cached viewer: a demotion, a
// disable or a revoke that lands between the lookups is caught. The trigger that revokes the tokens is
// removed here so the resolve path is shown to check on its own.
func TestResolveOwnerAPIRechecksOwnerAfterLookup(t *testing.T) {
	for name, change := range map[string]string{
		"demoted":  `UPDATE auth_users SET is_owner=0 WHERE id=1`,
		"disabled": `UPDATE auth_users SET active=0 WHERE id=1`,
		"revoked":  `UPDATE identity_grants SET revoked=1 WHERE surface='owner-api'`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db, _, now := ownerAPIFixture(t)
			dropOwnerAPITrigger(t, db)
			viewers := &hookViewer{db: db}
			g, err := NewGrants(db, viewers, time.Hour, func() time.Time { return *now })
			if err != nil {
				t.Fatal(err)
			}
			token, rec, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeFull, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			viewers.hook = func() {
				if _, err := db.ExecContext(ctx, change); err != nil {
					t.Fatal(err)
				}
			}
			if v, _, err := g.ResolveOwnerAPI(ctx, token); !errors.Is(err, core.ErrUnauthorized) {
				t.Fatalf("token resolved for a viewer %s between lookups: %+v %v", name, v, err)
			}
			if viewers.hook != nil {
				t.Fatal("the change did not run between the lookups")
			}
			// A refused token leaves no trace of use.
			if pending, _ := g.snapshotTouches(); len(pending) != 0 {
				t.Fatalf("refused token queued a touch: %+v", pending)
			}
			g.flushTouches(ctx)
			if lastUsed := grantLastUsed(t, db, rec.ID); lastUsed != 0 {
				t.Fatalf("refused token recorded last used %d", lastUsed)
			}
			if n := viewerActivityRows(t, db, 1); n != 0 {
				t.Fatalf("refused token recorded viewer activity: %d rows", n)
			}
		})
	}
}

// Merging a viewer into an owner never hands the source's owner API tokens
// to the target: they are deleted with the source, while the source's other
// grants move and the target's own token stays live.
func TestViewerMergeDropsSourceOwnerAPIGrants(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,is_owner,active,created_at,updated_at) VALUES(2,200,0,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	_, sourceHash := ownerAPIRow(t, db, 2, "imported", ScopeFull, 1)
	sourceLogin, err := g.Issue(ctx, 2, nil, "web", core.Device{ID: "phone", Client: "Ether browser"})
	if err != nil {
		t.Fatal(err)
	}
	loginHash, _ := grantHash(sourceLogin)
	targetToken, target, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := store.MergeViewer(ctx, tx, 2, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.PurgeViewer(ctx, tx, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_users WHERE id=2`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM identity_grants WHERE hash=?`, sourceHash).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("the source's owner API token arrived on the target")
	}
	var loginViewer int64
	if err := db.QueryRowContext(ctx, `SELECT viewer_id FROM identity_grants WHERE hash=?`, loginHash).Scan(&loginViewer); err != nil {
		t.Fatalf("the source's ordinary grant did not move: %v", err)
	}
	if loginViewer != 1 {
		t.Fatalf("the source's ordinary grant belongs to viewer %d", loginViewer)
	}
	if grantRevoked(t, db, target.ID) {
		t.Fatal("the target's own owner API token was revoked")
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, targetToken); err != nil {
		t.Fatalf("the target's own owner API token stopped resolving: %v", err)
	}
}

// A token that fails authorization (here a malformed stored scope) records no
// use.
func TestOwnerAPIBookkeepingOnlyAfterAuthorization(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	bad, badHash := ownerAPIRow(t, db, 1, "bad", "admin", 1)
	if _, _, err := g.ResolveOwnerAPI(ctx, bad); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("bad scope resolved: %v", err)
	}
	if pending, _ := g.snapshotTouches(); len(pending) != 0 {
		t.Fatalf("refused token queued a touch: %+v", pending)
	}
	g.flushTouches(ctx)
	if lastUsed := grantLastUsed(t, db, badHash); lastUsed != 0 {
		t.Fatalf("refused token recorded last used %d", lastUsed)
	}
	if n := viewerActivityRows(t, db, 1); n != 0 {
		t.Fatalf("refused token recorded viewer activity: %d rows", n)
	}
}

// A token that passes records its own last use but no viewer activity: a
// polling script must not make the owner look active.
func TestOwnerAPIUseRecordsNoViewerActivity(t *testing.T) {
	ctx := context.Background()
	db, g, now := ownerAPIFixture(t)
	token, rec, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, token); err != nil {
		t.Fatal(err)
	}
	g.flushTouches(ctx)
	if lastUsed := grantLastUsed(t, db, rec.ID); lastUsed != now.UnixMilli() {
		t.Fatalf("last used = %d, want %d", lastUsed, now.UnixMilli())
	}
	if n := viewerActivityRows(t, db, 1); n != 0 {
		t.Fatalf("owner API use recorded viewer activity: %d rows", n)
	}
}

// A queued touch for an owner API token lands only while the row's viewer is
// an active owner; with the revoking trigger removed, a demotion after the
// resolve still keeps the touch from writing.
func TestOwnerAPITouchNeedsActiveOwner(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	dropOwnerAPITrigger(t, db)
	token, rec, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	// Hold the background writer off, so the touch stays queued until the
	// synchronous flush below.
	g.touchRunning.Store(true)
	if _, _, err := g.ResolveOwnerAPI(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.pendingTouch(grantTouchKey{hash: rec.ID, surface: SurfaceOwnerAPI}); !ok {
		t.Fatal("resolve queued no touch")
	}
	if _, err := db.ExecContext(ctx, `UPDATE auth_users SET is_owner=0 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	g.flushTouches(ctx)
	if lastUsed := grantLastUsed(t, db, rec.ID); lastUsed != 0 {
		t.Fatalf("touch landed for a demoted owner: last used %d", lastUsed)
	}
}

// Other grants keep the strict expiry guard: a touch that does not move the
// expiry writes nothing, as before owner API tokens existed.
func TestOrdinaryGrantTouchNeedsLaterExpiry(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	console, err := g.IssueOwnerLogin(ctx, 1, nil, "owner", core.Device{Client: "Ether browser"})
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := grantHash(console)
	var lastUsed, expires int64
	if err := db.QueryRowContext(ctx, `SELECT last_used,expires FROM identity_grants WHERE hash=?`, hash).Scan(&lastUsed, &expires); err != nil {
		t.Fatal(err)
	}
	g.enqueueTouch(grantTouchKey{hash: hash, surface: "owner"}, grantTouch{viewerID: 1, now: lastUsed + 60000, expires: expires})
	g.flushTouches(ctx)
	if got := grantLastUsed(t, db, hash); got != lastUsed {
		t.Fatalf("equal-expiry touch moved last used of a console grant: %d, want %d", got, lastUsed)
	}
}

// The capability services never run on the owner API surface.
func TestCapabilityServicesRefuseOwnerAPI(t *testing.T) {
	db, g, _ := ownerAPIFixture(t)
	if _, err := NewImageGrantService(db, frontend.Protocol(SurfaceOwnerAPI), g, func() frontend.Experience { return nil }, unavailableImageSource{}, time.Minute, nil); err == nil {
		t.Fatal("image grant service built on the owner API surface")
	}
	if _, err := NewTicketService(db, frontend.Protocol(SurfaceOwnerAPI), g, nil); err == nil {
		t.Fatal("ticket service built on the owner API surface")
	}
}

// The raw ticket checks refuse the owner API surface, so a listed token id
// cannot back a ticket even with the matching owner and device.
func TestOwnerAPIListedIDRefusedAsTicketSource(t *testing.T) {
	ctx := context.Background()
	db, g, now := ownerAPIFixture(t)
	_, rec, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeFull, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var deviceID string
	if err := db.QueryRowContext(ctx, `SELECT device_id FROM identity_grants WHERE hash=?`, rec.ID).Scan(&deviceID); err != nil {
		t.Fatal(err)
	}
	tickets, err := capability.NewTicketsWithClock(db, func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("ab", 32)
	scope := capability.TicketScope{ViewerID: 1, Surface: SurfaceOwnerAPI, DeviceID: deviceID, SourceHash: rec.ID, DeviceJSON: `{"ID":"` + deviceID + `"}`}
	if _, err := tickets.IssueBatch(ctx, scope, []capability.TicketEntry{{Digest: digest, Purpose: "socket"}}); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("listed owner API token id admitted as a ticket source: %v", err)
	}
	if _, err := tickets.Consume(ctx, SurfaceOwnerAPI, "socket", digest); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("ticket consumption on the owner API surface: %v", err)
	}
}

func quickSecret(t *testing.T) (secret, hash string) {
	t.Helper()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	secret = base64.RawURLEncoding.EncodeToString(raw[:])
	hash, _ = secretHash(secret)
	return secret, hash
}

// A Quick Connect request stored on the owner API surface (written before
// Initiate refused it) is not redeemed, and a stored replay does not hand
// out an owner API token.
func TestQuickConnectRefusesStoredOwnerAPIRequest(t *testing.T) {
	ctx := context.Background()
	db, _, now := ownerAPIFixture(t)
	q, err := NewQuickConnect(db, time.Minute, time.Hour, func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	expires := now.Add(time.Minute).UnixMilli()
	pending, pendingHash := quickSecret(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO identity_quickconnect(code,secret_hash,surface,device_id,client,product,version,expires,viewer_id) VALUES('AAAAAA',?,?,'dev','script','x','',?,1)`, pendingHash, SurfaceOwnerAPI, expires); err != nil {
		t.Fatal(err)
	}
	if token, err := q.PollSurface(ctx, SurfaceOwnerAPI, pending); err == nil || token != "" {
		t.Fatal("stored owner API request redeemed through its surface")
	}
	if token, err := q.Poll(ctx, pending); err == nil || token != "" {
		t.Fatal("stored owner API request redeemed by an unscoped poll")
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM identity_grants`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("grants written: %d (%v)", n, err)
	}
}

func TestQuickConnectRefusesStoredOwnerAPIReplay(t *testing.T) {
	ctx := context.Background()
	db, _, now := ownerAPIFixture(t)
	q, err := NewQuickConnect(db, time.Minute, time.Hour, func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	expires := now.Add(time.Minute).UnixMilli()
	token, _ := ownerAPIRow(t, db, 1, "script", ScopeFull, 1)
	replayed, replayedHash := quickSecret(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO identity_quickconnect(code,secret_hash,surface,device_id,client,product,version,expires,viewer_id,consumed,replay_token,replay_until) VALUES('BBBBBB',?,?,'dev','script','x','',?,1,1,?,?)`, replayedHash, SurfaceOwnerAPI, expires, token, expires); err != nil {
		t.Fatal(err)
	}
	if got, err := q.PollSurfaceDevice(ctx, SurfaceOwnerAPI, replayed, core.Device{ID: "dev", Client: "script"}); err == nil || got != "" {
		t.Fatal("stored owner API request replayed the token")
	}
}

// A refresh family on the owner API surface (none can be created) neither
// rotates nor resolves.
func TestRefreshRefusesOwnerAPIFamily(t *testing.T) {
	ctx := context.Background()
	db, g, now := ownerAPIFixture(t)
	_, hash := ownerAPIRow(t, db, 1, "script", ScopeFull, 1)
	deviceID := "owner-api-" + hash[:32]
	refresh, err := randomCredential(refreshPrefix)
	if err != nil {
		t.Fatal(err)
	}
	refreshDigest, _ := refreshHash(refresh)
	family, err := randomCredential("f_")
	if err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Hour).UnixMilli()
	if _, err := db.ExecContext(ctx, `INSERT INTO identity_refresh_families(id,viewer_id,surface,device_id,current_hash,access_hash,absolute_expiry,idle_expiry) VALUES(?,1,?,?,?,?,?,?)`, family, SurfaceOwnerAPI, deviceID, refreshDigest, hash, later, later); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO identity_refresh_tokens(hash,family_id,access_hash) VALUES(?,?,?)`, refreshDigest, family, hash); err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: deviceID}
	if v, err := g.GrantScopeCurrent(ctx, SurfaceOwnerAPI, family, device); err == nil {
		t.Errorf("owner API family resolved: %+v", v)
	}
	if access, _, err := g.Refresh(ctx, SurfaceOwnerAPI, refresh, device); err == nil {
		t.Errorf("owner API family rotated into %q", access)
	}
	if grantRevoked(t, db, hash) {
		t.Fatal("refusing the refresh revoked the token")
	}
}

// A malformed ordinary refresh family whose lineage points at an owner API
// token can neither revoke that token nor clone its row, whether the token is
// presented for rotation or replayed.
func TestRefreshFamilyCannotReachOwnerAPIGrant(t *testing.T) {
	for _, tc := range []struct {
		name string
		// familyAccess is the family's current access grant and tokenAccess
		// the presented refresh token's; "owner" names the owner API hash
		// and "login" an ordinary grant on the family's surface and device.
		familyAccess, tokenAccess string
		replay                    bool
	}{
		{name: "rotation", familyAccess: "owner", tokenAccess: "owner"},
		{name: "rotation old row", familyAccess: "login", tokenAccess: "owner"},
		{name: "replay", familyAccess: "owner", tokenAccess: "owner", replay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, g, now := ownerAPIFixture(t)
			ownerToken, ownerHash := ownerAPIRow(t, db, 1, "script", ScopeFull, 1)
			device := core.Device{ID: "phone", Client: "Vela"}
			login, err := g.Issue(ctx, 1, nil, "vela", device)
			if err != nil {
				t.Fatal(err)
			}
			loginHash, _ := grantHash(login)
			hashes := map[string]string{"owner": ownerHash, "login": loginHash}
			presented, err := randomCredential(refreshPrefix)
			if err != nil {
				t.Fatal(err)
			}
			presentedDigest, _ := refreshHash(presented)
			current := presentedDigest
			if tc.replay {
				next, err := randomCredential(refreshPrefix)
				if err != nil {
					t.Fatal(err)
				}
				current, _ = refreshHash(next)
			}
			family, err := randomCredential("f_")
			if err != nil {
				t.Fatal(err)
			}
			later := now.Add(time.Hour).UnixMilli()
			if _, err := db.ExecContext(ctx, `INSERT INTO identity_refresh_families(id,viewer_id,surface,device_id,current_hash,access_hash,absolute_expiry,idle_expiry) VALUES(?,1,'vela',?,?,?,?,?)`, family, device.ID, current, hashes[tc.familyAccess], later, later); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO identity_refresh_tokens(hash,family_id,access_hash) VALUES(?,?,?)`, presentedDigest, family, hashes[tc.tokenAccess]); err != nil {
				t.Fatal(err)
			}
			if access, _, err := g.Refresh(ctx, "vela", presented, device); err == nil {
				t.Errorf("refresh succeeded with access %q", access)
			}
			if grantRevoked(t, db, ownerHash) {
				t.Fatal("the refresh revoked an owner API token")
			}
			var n int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM identity_grants WHERE surface=?`, SurfaceOwnerAPI).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 1 {
				t.Fatalf("owner API rows = %d after refresh, want 1", n)
			}
			if _, _, err := g.ResolveOwnerAPI(ctx, ownerToken); err != nil {
				t.Fatalf("owner API token stopped resolving: %v", err)
			}
		})
	}
}
