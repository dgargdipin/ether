package plugins

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestDeliveryProtectedDataCollectsSourceURLAndSecrets(t *testing.T) {
	ctx := t.Context()
	env := newTestEnv(t)
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env.m.store.sealer = sealer

	rec := env.installHello(t, "1.0.0")
	sourceURL := "https://addon.example/cfg=addon-install-secret/manifest.json"
	if _, err := env.m.store.db.ExecContext(ctx, `UPDATE plugins_installed SET source_url=? WHERE id=?`, sourceURL, rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.m.Configure(ctx, rec.ID, map[string]any{"api_token": "plugin-secret-value"}); err != nil {
		t.Fatalf("Configure: %v", err)
	}

	urls, secrets, err := env.m.DeliveryProtectedData(ctx)
	if err != nil {
		t.Fatalf("DeliveryProtectedData: %v", err)
	}
	if !slices.Contains(urls, sourceURL) {
		t.Fatalf("urls = %v, want %q", urls, sourceURL)
	}
	if !slices.Contains(secrets, "plugin-secret-value") {
		t.Fatalf("secrets = %v, want %q", secrets, "plugin-secret-value")
	}

	// Failing to decrypt a sealed secret must fail closed.
	otherSealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env.m.store.sealer = otherSealer
	if _, _, err := env.m.DeliveryProtectedData(ctx); err == nil {
		t.Fatal("DeliveryProtectedData succeeded with wrong sealer, want error")
	}
}
