package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSupportSecretsRedactAIEnvKey(t *testing.T) {
	t.Setenv(config.AIAPIKeyEnv, "env-ai-secret-key")
	t.Setenv(config.AIAPIKeyFileEnv, "")
	if !slices.Contains(supportSecrets(config.Config{}), "env-ai-secret-key") {
		t.Fatal("support bundles would not redact ETHER_AI_API_KEY")
	}

	keyPath := filepath.Join(t.TempDir(), "ai-key")
	if err := os.WriteFile(keyPath, []byte("file-ai-secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.AIAPIKeyEnv, "")
	t.Setenv(config.AIAPIKeyFileEnv, keyPath)
	if !slices.Contains(supportSecrets(config.Config{}), "file-ai-secret-key") {
		t.Fatal("support bundles would not redact ETHER_AI_API_KEY_FILE")
	}
}

func TestDefaultAIProviderBackupRestoreDoesNotReapply(t *testing.T) {
	t.Setenv(config.AIBaseURLEnv, "http://ai-gateway.internal/v1")
	t.Setenv(config.AIAPIKeyEnv, "sk-env-secret")
	t.Setenv(config.AIAPIKeyFileEnv, "")
	t.Setenv(config.AIModelEnv, "default-model")

	ctx := context.Background()
	srcDir := t.TempDir()
	cfg, err := config.Open(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Get().LLM.UsingBuiltIn() {
		t.Fatal("expected initial built-in AI on fresh instance")
	}
	client := llm.NewClient(llm.ClientOptions{Config: cfg.Get().LLM})
	if !client.Enabled() {
		t.Fatal("expected llm.Client enabled from built-in env default")
	}

	// Owner turns AI off.
	if err := cfg.Update(func(c *config.Config) error {
		c.LLM.Enabled = false
		c.LLM.OwnerConfigured = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	client.UpdateConfig(cfg.Get().LLM)
	if client.Enabled() {
		t.Fatal("expected llm.Client disabled after owner turned AI off")
	}

	db, err := store.Open(ctx, srcDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Create a backup after owner turned AI off.
	backupDir := filepath.Join(srcDir, "backups")
	svc := backup.New(db, cfg.Path(), backupDir, 7)
	snap, err := svc.Create(ctx)
	if err != nil {
		t.Fatalf("backup.Create: %v", err)
	}

	// Restore that backup into a fresh data directory (no prior config or marker
	// files) while ETHER_AI_* is still set.
	destDir := t.TempDir()
	destDB, err := store.Open(ctx, destDir)
	if err != nil {
		t.Fatal(err)
	}
	destDB.Close()
	if _, err := config.Open(destDir); err != nil {
		t.Fatal(err)
	}
	destBackupDir := filepath.Join(destDir, "backups")
	if err := os.MkdirAll(destBackupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rawSnap, err := os.ReadFile(filepath.Join(backupDir, snap.Name))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destBackupDir, snap.Name), rawSnap, 0o600); err != nil {
		t.Fatal(err)
	}
	staged, err := backup.StageLocal(ctx, destDir, snap.Name)
	if err != nil {
		t.Fatalf("StageLocal: %v", err)
	}
	if err := backup.RequestRestore(destDir, backup.Pending{
		Staged: staged.ID,
		Kind:   "snapshot",
		Source: snap.Name,
	}); err != nil {
		t.Fatalf("RequestRestore: %v", err)
	}
	rep, err := backup.ApplyPending(destDir, time.Now)
	if err != nil || rep == nil || rep.Status != "applied" {
		t.Fatalf("ApplyPending: rep=%+v err=%v", rep, err)
	}

	restoredCfg, err := config.OpenAfterRestore(destDir)
	if err != nil {
		t.Fatalf("OpenAfterRestore: %v", err)
	}
	if restoredCfg.Get().LLM.UsingBuiltIn() || restoredCfg.Get().LLM.Effective().Enabled {
		t.Fatalf("restore re-applied default AI: %+v", restoredCfg.Get().LLM)
	}
	if llm.NewClient(llm.ClientOptions{Config: restoredCfg.Get().LLM}).Enabled() {
		t.Fatal("llm.Client enabled after restoring backup with AI disabled")
	}

	// Subsequent ordinary restart must also keep AI disabled.
	restarted, err := config.Open(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.Get().LLM.UsingBuiltIn() || restarted.Get().LLM.Effective().Enabled {
		t.Fatalf("restart after restore re-applied default AI: %+v", restarted.Get().LLM)
	}
}
