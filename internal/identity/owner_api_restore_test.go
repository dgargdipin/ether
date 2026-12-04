package identity

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An expiry chosen at creation ends the token in the final authorization
// query; the list shows it with the creation date, and a token created
// without one lists no expiry.
func TestOwnerAPIOptionalExpiry(t *testing.T) {
	ctx := context.Background()
	db, g, now := ownerAPIFixture(t)
	if _, _, err := g.IssueOwnerAPI(ctx, 1, "late", ScopeRead, now.Add(-time.Second)); !errors.Is(err, ErrOwnerAPIExpiry) {
		t.Fatalf("expiry in the past: %v", err)
	}
	if _, _, err := g.IssueOwnerAPI(ctx, 1, "now", ScopeRead, *now); !errors.Is(err, ErrOwnerAPIExpiry) {
		t.Fatalf("expiry now: %v", err)
	}
	until := now.Add(48 * time.Hour)
	expiring, rec, err := g.IssueOwnerAPI(ctx, 1, "report", ScopeRead, until)
	if err != nil || rec.Expires != until.UnixMilli() || rec.Created != now.UnixMilli() {
		t.Fatalf("issue with expiry: %+v %v", rec, err)
	}
	lasting, lastingRec, err := g.IssueOwnerAPI(ctx, 1, "deploy", ScopeFull, time.Time{})
	if err != nil || lastingRec.Expires != 0 {
		t.Fatalf("issue without expiry: %+v %v", lastingRec, err)
	}
	var stored int64
	if err := db.QueryRowContext(ctx, `SELECT expires FROM identity_grants WHERE hash=?`, rec.ID).Scan(&stored); err != nil || stored != until.UnixMilli() {
		t.Fatalf("stored expiry %d %v", stored, err)
	}
	list, err := g.ListOwnerAPI(ctx, 1)
	if err != nil || len(list) != 2 {
		t.Fatalf("list %+v %v", list, err)
	}
	for _, item := range list {
		want := int64(0)
		if item.ID == rec.ID {
			want = until.UnixMilli()
		}
		if item.Expires != want || item.Created != now.UnixMilli() {
			t.Fatalf("listed %+v", item)
		}
	}
	*now = now.Add(47 * time.Hour)
	if _, _, err := g.ResolveOwnerAPI(ctx, expiring); err != nil {
		t.Fatalf("before its expiry: %v", err)
	}
	g.flushTouches(ctx)
	*now = now.Add(time.Hour)
	if _, _, err := g.ResolveOwnerAPI(ctx, expiring); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("at its expiry: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT expires FROM identity_grants WHERE hash=?`, rec.ID).Scan(&stored); err != nil || stored != until.UnixMilli() {
		t.Fatalf("use moved the expiry: %d %v", stored, err)
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, lasting); err != nil {
		t.Fatalf("token without expiry: %v", err)
	}
	if list, err = g.ListOwnerAPI(ctx, 1); err != nil || len(list) != 1 || list[0].ID != lastingRec.ID {
		t.Fatalf("list after expiry %+v %v", list, err)
	}
}

// RevokeAllOwnerAPI ends every owner API token and nothing else.
func TestRevokeAllOwnerAPI(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	token, rec, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	console, err := g.Issue(ctx, 1, nil, "owner", core.Device{ID: "browser", Client: "Console"})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := RevokeAllOwnerAPI(ctx, db); err != nil || n != 1 {
		t.Fatalf("revoked %d %v", n, err)
	}
	if _, _, err := g.ResolveOwnerAPI(ctx, token); !errors.Is(err, core.ErrUnauthorized) || !grantRevoked(t, db, rec.ID) {
		t.Fatalf("token after revoke-all: %v", err)
	}
	if _, err := g.Resolve(ctx, "owner", console); err != nil {
		t.Fatalf("console grant after revoke-all: %v", err)
	}
}

// A logical import (a cluster's first copy of a server's database) keeps an
// active owner's tokens and revokes a live token row whose viewer is not an
// active owner, which the suspended trigger could not.
func TestOwnerAPILogicalImportRevokesNonOwnerTokens(t *testing.T) {
	ctx := context.Background()
	src, g, now := ownerAPIFixture(t)
	if _, err := src.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,is_owner,active,created_at,updated_at) VALUES(2,200,0,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	token, rec, err := g.IssueOwnerAPI(ctx, 1, "monitor", ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	_, stray := ownerAPIRow(t, src, 2, "stray", ScopeFull, now.UnixMilli())
	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, src, &dump); err != nil {
		t.Fatal(err)
	}
	dst := store.OpenTest(t)
	if err := store.ImportLogical(ctx, dst, &dump); err != nil {
		t.Fatal(err)
	}
	copied, err := NewGrants(dst, touchViewer{dst}, time.Hour, func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := copied.ResolveOwnerAPI(ctx, token); err != nil || grantRevoked(t, dst, rec.ID) {
		t.Fatalf("active owner's token after the copy: %v", err)
	}
	if !grantRevoked(t, dst, stray) {
		t.Fatal("a non-owner's token row stayed live after the import")
	}
}

// Expiry bounds are checked on the time itself before it is converted to
// milliseconds, then again in milliseconds: the last millisecond before
// the no-expiry value is accepted; that value, a time within the creation
// millisecond and a time milliseconds cannot hold are refused.
func TestOwnerAPIExpiryBounds(t *testing.T) {
	ctx := context.Background()
	_, g, now := ownerAPIFixture(t)
	sentinel := time.UnixMilli(ownerAPINoExpiry)
	if _, rec, err := g.IssueOwnerAPI(ctx, 1, "last", ScopeRead, sentinel.Add(-time.Millisecond)); err != nil || rec.Expires != ownerAPINoExpiry-1 {
		t.Fatalf("last valid millisecond: %+v %v", rec, err)
	}
	if _, _, err := g.IssueOwnerAPI(ctx, 1, "sentinel", ScopeRead, sentinel); !errors.Is(err, ErrOwnerAPIExpiry) {
		t.Fatalf("the no-expiry value: %v", err)
	}
	if _, _, err := g.IssueOwnerAPI(ctx, 1, "same ms", ScopeRead, now.Add(time.Microsecond)); !errors.Is(err, ErrOwnerAPIExpiry) {
		t.Fatalf("within the creation millisecond: %v", err)
	}
	// Seconds far past what int64 milliseconds hold, chosen so UnixMilli
	// wraps to an hour after the fixture's now.
	inRange := now.Add(time.Hour).UnixMilli()
	for _, tooFar := range []time.Time{time.Unix(2305843009213747552, 0), time.Unix(-2305843009213640352, 0)} {
		if tooFar.UnixMilli() != inRange {
			t.Fatalf("%v does not wrap into the accepted range", tooFar)
		}
		if _, rec, err := g.IssueOwnerAPI(ctx, 1, "wrapped", ScopeRead, tooFar); !errors.Is(err, ErrOwnerAPIExpiry) {
			t.Fatalf("unrepresentable expiry %v: %+v %v", tooFar, rec, err)
		}
	}
}
