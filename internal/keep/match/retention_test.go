package match

import (
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestVaultRetentionSchema(t *testing.T) {
	for _, tc := range []struct{ name, alter string }{
		{"installed", ""},
		{"without holds", "ALTER TABLE keep_holds RENAME TO old_holds"},
		{"without bindings", "ALTER TABLE keep_bindings RENAME TO old_bindings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			if tc.alter != "" {
				_, err := db.ExecContext(ctx, tc.alter)
				check(t, err)
			}
			v := must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
			for _, c := range []string{"a", "b"} {
				_, err := v.Put(ctx, vault.PutRequest{Torrent: &vault.Torrent{InfoHash: strings.Repeat(c, 40)}})
				check(t, err)
				v.(vault.Capper).SetCapBytes(1)
			}
		})
	}
}

func TestVaultEvictedBeforePublish(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := keep.NewStore(db, nil)
	v := must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
	k := must(s.Add(ctx, keep.Keep{TitleKey: episode.Key}, keep.Reason{Reason: "owner"}))
	j := must(s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
	key := must(v.Put(ctx, vault.TorrentRecord(pack, []vault.TorrentFile{{Path: member, Size: 1 << 30}}, nil)))
	_, err := db.ExecContext(ctx, "UPDATE vault_releases SET dead=1 WHERE key=?", key)
	check(t, err)
	h := keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: fixtureHash, VaultKey: string(key)}
	route := keep.Route{Origin: keep.OriginMatched, ProviderID: "p", AccountFP: "fp", ItemID: "item", Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{member}}}
	b := keep.Binding{BoundBy: keep.BoundByMatch, FilePath: member, FileSize: 1 << 30}
	if err := s.Publish(ctx, j, h, route, b); !errors.Is(err, keep.ErrStale) || must(s.Bindings(ctx, k.ID))[0].HoldID != 0 {
		t.Fatal("published after eviction", err)
	}
	must(v.Put(ctx, vault.TorrentRecord(pack, []vault.TorrentFile{{Path: member, Size: 1 << 30}}, nil)))
	check(t, s.Publish(ctx, j, h, route, b))
}
