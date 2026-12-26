package admin_test

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
)

func TestRedactAndUnredactCacheNASPassword(t *testing.T) {
	stored := config.Defaults(t.TempDir())
	p := stored.Cache
	p.Storage = "shared"
	p.NASShare = "smb://nas.local/media/cache"
	p.Username = "ether"
	p.Password = "super-secret"
	stored.SetCachePolicy(p)

	redacted := admin.RedactConfig(stored)
	if redacted.SharedCache == nil || redacted.SharedCache.Password != admin.RedactedSecret {
		t.Fatalf("SharedCache.Password = %+v, want redacted", redacted.SharedCache)
	}

	// Same share restores stored secret without placeholder errors.
	restored, errs := admin.UnredactConfig(redacted, stored)
	if len(errs) != 0 {
		t.Fatalf("unexpected unredact errors: %+v", errs)
	}
	if restored.SharedCache == nil || restored.SharedCache.Password != "super-secret" {
		t.Fatalf("restored SharedCache.Password = %+v", restored.SharedCache)
	}

	// Changing NAS share while keeping the redacted placeholder rejects instead of leaking to a new host.
	moved := redacted
	movedShared := *redacted.SharedCache
	movedShared.NASShare = "smb://other-nas.local/media/cache"
	moved.SharedCache = &movedShared
	unredactedMoved, moveErrs := admin.UnredactConfig(moved, stored)
	if unredactedMoved.SharedCache.Password != "" {
		t.Fatalf("changed NAS share leaked old password: %q", unredactedMoved.SharedCache.Password)
	}
	if len(moveErrs) == 0 || moveErrs[0].Field != "cache.password" {
		t.Fatalf("expected cache.password placeholder error, got %+v", moveErrs)
	}
}

func TestValidateConfigAllowsNASShareWithoutDir(t *testing.T) {
	cfg := config.Defaults(t.TempDir())
	p := cfg.Cache
	p.Storage = "shared"
	p.Dir = ""
	p.NASShare = "smb://nas.local/media/cache"
	cfg.SetCachePolicy(p)

	if errs := admin.ValidateConfig(cfg); len(errs) != 0 {
		t.Fatalf("unexpected validation errors when nasShare is set without dir: %+v", errs)
	}

	// Env/config-only NAS setup where Cache.Dir is blank and SharedCache is unset.
	envOnly := config.Defaults(t.TempDir())
	envOnly.Cache.Storage = "shared"
	envOnly.Cache.Dir = ""
	envOnly.Cache.NASShare = "smb://nas.local/media/cache"
	envOnly.SharedCache = nil
	if errs := admin.ValidateConfig(envOnly); len(errs) != 0 {
		t.Fatalf("unexpected validation errors for env/config-only NAS setup: %+v", errs)
	}

	// Without a NAS share, an empty cache dir must still be rejected.
	noNAS := config.Defaults(t.TempDir())
	noNAS.Cache.Storage = "local"
	noNAS.Cache.Dir = ""
	var sawDirErr bool
	for _, e := range admin.ValidateConfig(noNAS) {
		if e.Field == "cache.dir" {
			sawDirErr = true
		}
	}
	if !sawDirErr {
		t.Fatal("expected cache.dir validation error when dir and nasShare are both empty")
	}
}
