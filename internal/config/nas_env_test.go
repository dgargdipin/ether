package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCacheNASEnvironmentLocks(t *testing.T) {
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "nas-password")
	if err := os.WriteFile(pwFile, []byte("from-file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ETHER_CACHE_NAS_SHARE", "smb://nas.local/media/ether")
	t.Setenv("ETHER_CACHE_NAS_USERNAME", "ether-user")
	t.Setenv("ETHER_CACHE_NAS_PASSWORD_FILE", pwFile)

	if !IntegrationEnvironmentSet("cache.password") {
		t.Fatal("expected IntegrationEnvironmentSet(cache.password) == true for _FILE")
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got := st.Get().EffectiveCache()
	if got.Storage != "shared" || got.NASShare != "smb://nas.local/media/ether" || got.Username != "ether-user" || got.Password != "from-file-secret" {
		t.Fatalf("EffectiveCache() = %+v", got)
	}
	if st.EnvironmentLock("cache.storage") != "ETHER_CACHE_NAS_SHARE" {
		t.Fatalf("cache.storage lock = %q", st.EnvironmentLock("cache.storage"))
	}
	if st.EnvironmentLock("cache.nasShare") != "ETHER_CACHE_NAS_SHARE" {
		t.Fatalf("cache.nasShare lock = %q", st.EnvironmentLock("cache.nasShare"))
	}
	if st.EnvironmentLock("cache.username") != "ETHER_CACHE_NAS_USERNAME" {
		t.Fatalf("cache.username lock = %q", st.EnvironmentLock("cache.username"))
	}
	if st.EnvironmentLock("cache.password") != "ETHER_CACHE_NAS_PASSWORD_FILE" {
		t.Fatalf("cache.password lock = %q", st.EnvironmentLock("cache.password"))
	}
}

func TestSetCachePolicySharedNASAndProtectedValues(t *testing.T) {
	cfg := Defaults(t.TempDir())
	p := cfg.Cache
	p.Storage = "shared"
	p.NASShare = "smb://nas.local/media/cache"
	p.Username = "ether"
	p.Password = "nas-secret-password"
	cfg.SetCachePolicy(p)

	if cfg.Cache.NASShare != "" || cfg.Cache.Username != "" || cfg.Cache.Password != "" {
		t.Fatalf("local Cache retained NAS credentials: %+v", cfg.Cache)
	}
	if cfg.SharedCache == nil || cfg.SharedCache.NASShare != "smb://nas.local/media/cache" || cfg.SharedCache.Password != "nas-secret-password" {
		t.Fatalf("SharedCache = %+v", cfg.SharedCache)
	}
	eff := cfg.EffectiveCache()
	if eff.Storage != "shared" || eff.NASShare != "smb://nas.local/media/cache" || eff.Username != "ether" || eff.Password != "nas-secret-password" {
		t.Fatalf("EffectiveCache() = %+v", eff)
	}
	if !slices.Contains(ProtectedValues(cfg), "nas-secret-password") {
		t.Fatal("SharedCache.Password missing from ProtectedValues")
	}
}
