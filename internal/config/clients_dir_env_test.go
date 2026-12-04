package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveClientsDirDefaultWritableAndReadOnly(t *testing.T) {
	dataDir := t.TempDir()

	// Default when ETHER_CLIENTS_DIR is unset.
	t.Setenv(ClientsDirEnv, "")
	def := ResolveClientsDir(dataDir)
	if def.Dir != filepath.Join(dataDir, "clients") || def.FromEnvironment || def.ReadOnly {
		t.Fatalf("default = %+v", def)
	}

	// Writable ETHER_CLIENTS_DIR (existing directory).
	writable := t.TempDir()
	t.Setenv(ClientsDirEnv, writable)
	gotW := ResolveClientsDir(dataDir)
	if gotW.Dir != writable || !gotW.FromEnvironment || gotW.ReadOnly {
		t.Fatalf("writable = %+v", gotW)
	}

	// Writable ETHER_CLIENTS_DIR (non-existent subdirectory under writable parent).
	sub := filepath.Join(t.TempDir(), "preseeded")
	t.Setenv(ClientsDirEnv, sub)
	gotSub := ResolveClientsDir(dataDir)
	if gotSub.Dir != sub || !gotSub.FromEnvironment || gotSub.ReadOnly {
		t.Fatalf("writable subdir = %+v", gotSub)
	}

	// Read-only ETHER_CLIENTS_DIR (0555 directory).
	ro := t.TempDir()
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	t.Setenv(ClientsDirEnv, ro)
	gotRO := ResolveClientsDir(dataDir)
	if gotRO.Dir != ro || !gotRO.FromEnvironment || !gotRO.ReadOnly {
		t.Fatalf("read-only = %+v", gotRO)
	}

	// Non-existent path inside a read-only parent is also read-only and does not fall back to dataDir.
	roMissing := filepath.Join(ro, "clients")
	t.Setenv(ClientsDirEnv, roMissing)
	gotROMissing := ResolveClientsDir(dataDir)
	if gotROMissing.Dir != roMissing || !gotROMissing.FromEnvironment || !gotROMissing.ReadOnly {
		t.Fatalf("read-only missing = %+v", gotROMissing)
	}
}
