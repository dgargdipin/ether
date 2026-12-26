package keep

import (
	"database/sql"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func checkRouteClaim(t *testing.T, db *sql.DB, r Route, want string) {
	t.Helper()
	var got sql.NullString
	check(t, db.QueryRowContext(t.Context(), `SELECT claim_id FROM keep_routes WHERE hold_id=? AND provider_id=? AND account_fp=? AND item_id=?`,
		r.HoldID, r.ProviderID, r.AccountFP, r.ItemID).Scan(&got))
	if got != (sql.NullString{String: want, Valid: want != ""}) {
		t.Errorf("item %s: claim %v, want %q (empty means NULL)", r.ItemID, got, want)
	}
}

func TestSettleRouteClaim(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	h := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashA}))
	route := Route{HoldID: h.ID, ProviderID: "rd-1", AccountFP: "acct", Origin: OriginMatched, Status: RoutePresent}

	// Successive observations of the same content on one account.
	for i, tc := range []struct {
		name, item, claim string
		created           bool
		want              string
	}{
		{"bind without proof", "other", "first", false, ""},
		{"created bind", "copy", "creator", true, "creator"},
		{"matched sighting", "copy", "", false, "creator"},
		{"another item", "other", "", false, ""},
		{"matched bind", "copy", "match", false, "creator"},
		{"second creation claim", "copy", "later", true, "creator"},
		{"no backfill of a match", "other", "later-other", true, ""},
	} {
		t.Log(tc.name)
		r := route
		r.ItemID = tc.item
		if tc.claim == "" {
			check(t, s.PutRoute(ctx, r))
		} else {
			j := runningJob(t, s, clock, int64(i+1))
			d := dispatchFor(j, r.AccountFP, hashA)
			d.ClaimID = tc.claim
			d = must(s.BeginDispatch(ctx, d))
			in := Settlement{DispatchID: d.ID, Publication: pubFor(d, tc.item),
				Receipt: Receipt{Outcome: ReceiptReady, ItemID: tc.item}}
			if tc.created {
				in.Claim = strongClaim(d, tc.item)
			}
			if out := must(s.SettleDispatch(ctx, inline(j), in, park)); !out.Bound || out.Decision.Created != tc.created {
				t.Fatalf("settlement: %+v", out)
			}
		}
		checkRouteClaim(t, db, r, tc.want)
	}
}

func TestRouteClaimMigration(t *testing.T) {
	for _, name := range []string{"fresh", "upgrade"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			open := ctx
			if name == "upgrade" {
				open = store.WithMigrationCeiling(ctx, map[string]int{"keep": 5})
			}
			db := must(store.OpenMemory(open))
			defer db.Close()
			s := fixedStore(db)
			h := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashA}))
			r := Route{HoldID: h.ID, ProviderID: "rd-1", AccountFP: "acct", ItemID: "old", Origin: OriginAdded, Status: RoutePresent}
			// Insert as the old version did, before the column existed.
			_, err := db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,origin,status,updated_at) VALUES(?,?,?,?,?,?,0)`,
				r.HoldID, r.ProviderID, r.AccountFP, r.ItemID, r.Origin, r.Status)
			check(t, err)
			check(t, store.Migrate(ctx, db))
			checkRouteClaim(t, db, r, "")
		})
	}
}
