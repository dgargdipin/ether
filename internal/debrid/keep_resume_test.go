package debrid

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestResumeKeepSelection(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"own", []string{"77:2,1"}}, {"denied pack", []string{"77:2,1", "77:2"}}, {"one left", []string{"77:2"}},
		{"play", nil}, {"finished", nil}, {"missing", nil}, {"off", nil}, {"closed", nil}, {"foreign", nil}, {"other account", nil}, {"other hash", nil},
		{"other item", nil}, {"other lane", nil}, {"partial", nil}, {"reconciled", nil},
		{"spent", nil}, {"veto", nil}, {"changed hash", nil},
		{"private", nil}, {"permission revoked during authorization", nil},
		{"permission revoked before fallback", []string{"77:2,1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			a := newRDSelect(t, true, tc.name == "denied pack" || tc.name == "permission revoked before fallback", "/Show.S01E01.mkv", "/Show.S01E02.mkv")
			s := a.f.service(db, nil)
			if tc.name != "off" {
				keepAll(s)
			}
			fp := s.active()[0].accountFP()
			row := removingClaim{id: "claim", provider: "account", kind: "realdebrid", account: fp, hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "77"}
			lane, proof, origin := "keep-add", "strong", "created"
			n := 0
			switch tc.name {
			case "finished":
				a.chosen = []string{"2"}
			case "foreign":
				row.install = "other"
			case "other account":
				row.account = "other"
			case "other hash":
				row.hash = strings.Repeat("b", 40)
			case "other item":
				row.item = "78"
			case "other lane":
				lane = "play"
			case "partial":
				proof = "partial"
			case "reconciled":
				origin = "reconciled"
			case "spent":
				n = 2
			case "one left":
				n = 1
			case "changed hash":
				a.f.hash.Store(strings.Repeat("b", 40))
			}
			if tc.name != "missing" && tc.name != "off" && tc.name != "closed" {
				insertClaim(t, db, row)
			}
			if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET lane=?,proof=?,origin=? WHERE claim_id='claim'`, lane, proof, origin); err != nil {
				t.Fatal(err)
			}
			var allowed []string
			var sent bool
			permitted := true
			q := KeepResume{Sent: &sent, ClaimID: "claim", CredentialFP: fp, ItemID: "77", Release: keepEpisode(), SelectCount: n,
				AllowDownload: func() bool {
					return permitted && (tc.name != "permission revoked before fallback" || len(a.selects()) == 0)
				}, AuthorizeSelect: func(ctx context.Context, sel KeepSelection) error {
					if tc.name == "veto" {
						return context.Canceled
					}
					if len(a.selects()) != len(allowed) {
						t.Fatal("request before authorization")
					}
					allowed = append(allowed, sel.ItemID+":"+strings.Join(sel.FileIDs, ","))
					if tc.name == "permission revoked during authorization" {
						permitted = false
					}
					return nil
				}}
			q.Release.Private = tc.name == "private"
			if tc.name == "closed" {
				s.endLife()
			}
			ctx := t.Context()
			if tc.name == "play" {
				ctx = core.WithExplicitPlay(ctx)
			}
			err := s.ResumeKeepSelection(ctx, "account", q)
			if tc.name == "private" || strings.HasPrefix(tc.name, "permission revoked") {
				if !errors.Is(err, errKeepSelectionDownloadOff) || !slices.Equal(a.selects(), tc.want) || sent != (tc.want != nil) {
					t.Fatalf("download policy: authorized %v, sent %v, error %v", allowed, a.selects(), err)
				}
				return
			}
			if tc.name == "off" && !errors.Is(err, ErrKeepAddsOff) || tc.name == "closed" && !errors.Is(err, errKeepClosed) {
				t.Fatalf("claim checked before admission: %v", err)
			}
			if sent != (tc.want != nil) {
				t.Errorf("selection sent %v, want %v", sent, tc.want != nil)
			}
			if (err == nil) != (tc.want != nil) || !slices.Equal(allowed, tc.want) || !slices.Equal(a.selects(), tc.want) || a.f.adds.Load() != 0 {
				t.Fatalf("allowed %v, selected %v, err %v", allowed, a.selects(), err)
			}
			if tc.want == nil && tc.name != "veto" && tc.name != "changed hash" && tc.name != "finished" && a.f.requests.Load() != 0 {
				t.Fatal("provider contacted without authority")
			}
		})
	}
}
