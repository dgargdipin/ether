package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// Older issuers still publish the receipt and its mirror in SQLite. Exercise
// that path without a seal key, including the deferred sweep it schedules.
func TestProductionReceiptMirrorFailureRollsBack(t *testing.T) {
	for _, mode := range []string{"bind", "later-bind", "cleanup"} {
		t.Run(mode, func(t *testing.T) {
			a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
			ctx := context.Background()
			if err := a.users.SetOwner(ctx, plextv.Account{ID: 321, Username: "owner"}, "token"); err != nil {
				t.Fatal(err)
			}
			viewer, err := a.users.Owner(ctx)
			if err != nil {
				t.Fatal(err)
			}
			legacy, err := experience.NewReceipts(experience.ReceiptOptions{
				DB: a.db, Active: a.users.PolicyUser, TTL: 30 * time.Minute, MaxPerDevice: 10,
				Allowed: func(context.Context, *core.User, core.Device, core.Protocol, experience.ReceiptSubject) bool {
					return true
				},
				AllowedAction: func(context.Context, *core.User, core.Device, core.Protocol, experience.ReceiptSubject, frontend.RowInteractionKind) bool {
					return true
				},
				Record: func(context.Context, *core.User, core.Device, core.Protocol, experience.ReceiptSubject, frontend.RowInteractionKind) error {
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			subjects := []experience.ReceiptSubject{{Kind: "row", ID: "first"}, {Kind: "row", ID: "second"}}
			other := strings.Repeat("b", 64)
			if _, err = a.db.ExecContext(ctx, `INSERT INTO capability_headers(namespace,digest,shard,viewer_id,surface,device_id,expires) VALUES(?,?,?,?,?,?,?)`, "experience.receipt", other, viewer.ID%64, viewer.ID, "jellyfin", "other", 1000); err != nil {
				t.Fatal(err)
			}

			if _, err = a.db.ExecContext(ctx, `INSERT INTO experience_receipts(hash,viewer_id,device_id,protocol,expires,kind,subject,purpose,rank) VALUES(?,?,?,?,?,?,?,?,?)`, other, viewer.ID, "other", "jellyfin", 1, "row", "other", "continue", 0); err != nil {
				t.Fatal(err)
			}
			digest := strings.Repeat("a", 64)
			if mode == "cleanup" {
				if _, err = a.db.ExecContext(ctx, `INSERT INTO capability_headers(namespace,digest,shard,viewer_id,surface,device_id,expires) VALUES(?,?,?,?,?,?,?)`, "experience.receipt", digest, viewer.ID%64, viewer.ID, "jellyfin", "tv", 1000); err != nil {
					t.Fatal(err)
				}

				if _, err = a.db.ExecContext(ctx, `INSERT INTO experience_receipts(hash,viewer_id,device_id,protocol,expires,kind,subject,purpose,rank) VALUES(?,?,?,?,?,?,?,?,?)`, digest, viewer.ID, "tv", "jellyfin", 1, "row", "old", "continue", 0); err != nil {
					t.Fatal(err)
				}
			}
			trigger := `CREATE TRIGGER receipt_bind_fail BEFORE INSERT ON capability_headers WHEN NEW.namespace='experience.receipt' BEGIN SELECT RAISE(ABORT,'receipt bind fault'); END`
			if mode == "later-bind" {
				trigger = `CREATE TRIGGER receipt_later_bind_fail BEFORE INSERT ON capability_headers WHEN NEW.namespace='experience.receipt' AND EXISTS(SELECT 1 FROM capability_headers WHERE namespace='experience.receipt' AND viewer_id=NEW.viewer_id AND device_id=NEW.device_id) BEGIN SELECT RAISE(ABORT,'receipt later bind fault'); END`
			}
			if mode == "cleanup" {
				trigger = `CREATE TRIGGER receipt_drop_fail BEFORE DELETE ON capability_headers WHEN OLD.namespace='experience.receipt' AND OLD.device_id='tv' BEGIN SELECT RAISE(ABORT,'receipt drop fault'); END`
			}
			if _, err = a.db.ExecContext(ctx, trigger); err != nil {
				t.Fatal(err)
			}
			tokens, err := legacy.IssueBatch(ctx, viewer, core.Device{ID: "tv"}, "jellyfin", subjects)
			expected := 1
			var sweep []store.BookkeepingKey
			if mode == "cleanup" {
				// Shared authority commits before the deferred expiry sweep.
				if err != nil {
					t.Fatalf("publish before cleanup: %v", err)
				}
				if len(tokens) != len(subjects) || tokens[0] == "" || tokens[1] == "" {
					t.Fatalf("cleanup fault prevented new authority from being published: %v", tokens)
				}
				expected = 2 + len(subjects)
				sweep = []store.BookkeepingKey{{Kind: "experience receipt cleanup", ID: fmt.Sprintf("experience:receipts:%d:tv", viewer.ID)}}
				if err := store.FlushBookkeeping(ctx, a.db, sweep); err == nil || !strings.Contains(err.Error(), "receipt drop fault") {
					t.Fatalf("deferred sweep did not reach the injected fault: %v", err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "receipt "+strings.ReplaceAll(mode, "-", " ")+" fault") {
					t.Fatalf("%s fault returned tokens %v and error %v", mode, tokens, err)
				}
				if tokens != nil {
					t.Fatalf("fault returned non-nil tokens: %v", tokens)
				}
			}
			var receipts, headers int
			if err = a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM experience_receipts`).Scan(&receipts); err != nil {
				t.Fatal(err)
			}
			if err = a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM capability_headers WHERE namespace='experience.receipt'`).Scan(&headers); err != nil {
				t.Fatal(err)
			}
			if receipts != expected || headers != expected {
				t.Fatalf("rollback receipts=%d headers=%d expected=%d", receipts, headers, expected)
			}
			for _, seed := range []struct{ hash, device string }{{other, "other"}, {digest, "tv"}} {
				if seed.device == "tv" && mode != "cleanup" {
					continue
				}
				var receiptCount, headerCount int
				if err = a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM experience_receipts WHERE hash=? AND viewer_id=? AND device_id=? AND protocol=?`, seed.hash, viewer.ID, seed.device, "jellyfin").Scan(&receiptCount); err != nil {
					t.Fatal(err)
				}
				if err = a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM capability_headers WHERE namespace=? AND digest=? AND viewer_id=? AND surface=? AND device_id=?`, "experience.receipt", seed.hash, viewer.ID, "jellyfin", seed.device).Scan(&headerCount); err != nil {
					t.Fatal(err)
				}
				if receiptCount != 1 || headerCount != 1 {
					t.Fatalf("seed %s receipt=%d header=%d", seed.device, receiptCount, headerCount)
				}
			}
			if mode == "cleanup" {
				if _, err = a.db.ExecContext(ctx, `DROP TRIGGER receipt_drop_fail`); err != nil {
					t.Fatal(err)
				}
				if err = store.FlushBookkeeping(ctx, a.db, sweep); err != nil {
					t.Fatal(err)
				}
				if err = a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM experience_receipts WHERE hash=?`, digest).Scan(&receipts); err != nil {
					t.Fatal(err)
				}
				if err = a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM capability_headers WHERE namespace='experience.receipt' AND digest=?`, digest).Scan(&headers); err != nil {
					t.Fatal(err)
				}
				if receipts != 0 || headers != 0 {
					t.Fatalf("sweep retry retained expired receipt=%d header=%d", receipts, headers)
				}
			}
		})
	}
}

func TestProductionReceiptTokenClaimFailureRollsBack(t *testing.T) {
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	ctx := context.Background()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 321, Username: "owner"}, "token"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, IDs: core.IDs{TMDB: 42}, Title: "Visible", Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err = a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.ExecContext(ctx, `UPDATE catalog_titles SET detail=1,detail_at=? WHERE key=?`, time.Now().Unix(), int64(title.Key)); err != nil {
		t.Fatal(err)
	}
	if err = a.state.Progress(ctx, viewer.ID, title.Key, 10*time.Minute, 90*time.Minute, "paused"); err != nil {
		t.Fatal(err)
	}

	exp, err := a.newSurfaceExperience("jellyfin", nil)
	if err != nil {
		t.Fatal(err)
	}
	req := frontend.RowRequest{Viewer: viewer, Device: core.Device{ID: "tv"}, Placement: frontend.PlacementHome}
	// Abort after SQLite inserts the claim so this exercises statement rollback.
	if _, err = a.db.ExecContext(ctx, `CREATE TRIGGER receipt_claim_fail AFTER INSERT ON experience_receipt_token_claims BEGIN SELECT RAISE(ABORT,'receipt claim fault'); END`); err != nil {
		t.Fatal(err)
	}
	assertState := func(wantClaims int) {
		t.Helper()
		var receipts, headers, actions, claims int
		if err := a.db.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM experience_receipts),
			(SELECT COUNT(*) FROM capability_headers WHERE namespace=?),
			(SELECT COUNT(*) FROM capability_claims WHERE namespace=?),
			(SELECT COUNT(*) FROM experience_receipt_token_claims)`,
			experience.ReceiptCapabilityNamespace, experience.ReceiptCapabilityNamespace).Scan(&receipts, &headers, &actions, &claims); err != nil {
			t.Fatal(err)
		}
		if receipts != 0 || headers != 0 || actions != 0 || claims != wantClaims {
			t.Fatalf("receipts=%d headers=%d actions=%d claims=%d, want 0/0/0/%d", receipts, headers, actions, claims, wantClaims)
		}
	}
	rows, err := exp.Rows(ctx, req)
	if err != nil {
		t.Fatalf("issue sealed rows: %v", err)
	}
	var handle string
	for _, row := range rows {
		if row.Handle != "" {
			handle = row.Handle
			break
		}
	}
	if !strings.HasPrefix(handle, "vr1.") {
		t.Fatal("row issuance did not return a sealed receipt")
	}
	assertState(0)

	interaction := frontend.RowInteraction{Viewer: viewer, Device: req.Device, Protocol: "jellyfin", Handle: handle, Kind: frontend.RowPlay}
	reporter := exp.(frontend.RowInteractionReporter)
	if err := reporter.ReportRowInteraction(ctx, interaction); err == nil || !strings.Contains(err.Error(), "receipt claim fault") {
		t.Fatalf("redemption did not reach the injected fault: %v", err)
	}
	assertState(0)
	if _, err := a.db.ExecContext(ctx, `DROP TRIGGER receipt_claim_fail`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := reporter.ReportRowInteraction(ctx, interaction); err != nil {
			t.Fatalf("retry redemption: %v", err)
		}
		assertState(1)
	}
}
