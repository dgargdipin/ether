package plugins

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/identity"
)

func TestValidateSetupAdapterPairing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pairing SetupPairing
		want    string
	}{
		{name: "adapter", pairing: SetupPairing{Adapter: "reader"}},
		{name: "unknown", pairing: SetupPairing{Adapter: "other"}, want: "ether.contributes.setup.steps[0].pairing.adapter"},
		{name: "no paths", pairing: SetupPairing{Adapter: "plain"}, want: "ether.contributes.setup.steps[0].pairing.adapter"},
		{name: "mixed", pairing: SetupPairing{Adapter: "reader", Start: "/ether/v1/setup/connect/start"}, want: "ether.contributes.setup.steps[0].pairing"},
		{name: "plugin routes", pairing: SetupPairing{Start: "/ether/v1/setup/connect/start", Poll: "/ether/v1/setup/connect/poll"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := EtherBlock{
				Contributes: Contributes{
					FrontendAdapters: []FrontendAdapterMeta{
						{Key: "reader", Auth: "ether_token", PairingPaths: []string{"/pair"}},
						{Key: "plain", Auth: "ether_token"},
					},
					Setup: &SetupMeta{Steps: []SetupStep{{Key: "connect", Label: "Connect a device", Pairing: &tc.pairing}}},
				},
			}
			var fields []string
			validateSetup(&e, func(field, _ string) { fields = append(fields, field) }, func(string, string, int) {})
			if tc.want == "" && len(fields) != 0 || tc.want != "" && !slices.Contains(fields, tc.want) {
				t.Fatalf("validation fields = %v, want %q", fields, tc.want)
			}
		})
	}
}

func TestCompleteAdapterSetupPairingRequiresRedeemedGrant(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	man := contentManifest()
	man.Ether.Contributes.MediaKinds[0].Sync = KindSyncDecl{Mode: KindSyncPush}
	man.Ether.Capabilities = append(man.Ether.Capabilities, CapFrontendAdapter)
	man.Ether.Contributes.FrontendAdapters = []FrontendAdapterMeta{{
		Key: "reader", Label: "Reader", PathPrefix: "/reader", Auth: "ether_token", ProtocolHint: "custom",
		Libraries: []string{"recording"}, PairingPaths: []string{"/pair"},
	}}
	man.Ether.Contributes.Setup = &SetupMeta{Steps: []SetupStep{{
		Key: "connect", Title: "Connect a device", Required: true, Pairing: &SetupPairing{Adapter: "reader"},
	}}}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := env.m.PreviewInstall(ctx, Source{
		Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// library")},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := env.m.Install(ctx, preview, InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(env.m.store.db)
	if err != nil {
		t.Fatal(err)
	}
	viewerID, err := local.CreateOwner(ctx, "owner", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	quick, err := identity.NewQuickConnect(env.m.store.db, time.Minute, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	surface := "plugin:" + rec.ID + ":reader"
	code, err := quick.CreateAdapterCode(ctx, surface, viewerID, "Reader", 6)
	if err != nil {
		t.Fatal(err)
	}
	if paired, err := env.m.CompleteAdapterSetupPairing(ctx, rec.ID, "connect", viewerID); paired || err != nil {
		t.Fatalf("before redemption: paired=%t err=%v", paired, err)
	}
	if blockers, err := env.m.SetupBlockers(ctx, rec.ID); err != nil || !slices.Equal(blockers, []string{"connect"}) {
		t.Fatalf("before redemption: blockers=%v err=%v", blockers, err)
	}
	if _, err := quick.ExchangeAdapterCode(ctx, surface, code.Code); err != nil {
		t.Fatal(err)
	}
	if paired, err := env.m.CompleteAdapterSetupPairing(ctx, rec.ID, "connect", viewerID); !paired || err != nil {
		t.Fatalf("after redemption: paired=%t err=%v", paired, err)
	}
	if blockers, err := env.m.SetupBlockers(ctx, rec.ID); err != nil || len(blockers) != 0 {
		t.Fatalf("after redemption: blockers=%v err=%v", blockers, err)
	}
}
