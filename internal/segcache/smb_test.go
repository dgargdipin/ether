package segcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestParseSMB(t *testing.T) {
	cases := []struct {
		in     string
		host   string
		share  string
		folder string
		port   int
		bad    bool
	}{
		{in: "smb://nas/media/ether-cache", host: "nas", share: "media", folder: "ether-cache"},
		{in: "smb://nas.local:4445/media/a/b", host: "nas.local", share: "media", folder: `a\b`, port: 4445},
		{in: `\\nas\media\ether`, host: "nas", share: "media", folder: "ether"},
		{in: "//10.0.0.5/cache", host: "10.0.0.5", share: "cache", folder: ""},
		{in: "http://nas/media", bad: true},
		{in: "smb://user:pass@nas/media", bad: true},
		{in: "smb://nas", bad: true},
		{in: "smb://nas/media/../other", bad: true},
		{in: "smb://nas/media?x=1", bad: true},
		{in: "smb://nas:70000/media", bad: true},
	}
	for _, tc := range cases {
		got, err := parseSMB(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("parseSMB(%q) succeeded: %+v", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseSMB(%q): %v", tc.in, err)
			continue
		}
		if got.host != tc.host || got.share != tc.share || got.folder != tc.folder || got.port != tc.port {
			t.Errorf("parseSMB(%q) = %+v, want {%q %q %q %d}", tc.in, got, tc.host, tc.share, tc.folder, tc.port)
		}
	}
}

func TestSMBFilesPath(t *testing.T) {
	withFolder := &smbFiles{address: smbAddress{host: "nas", share: "media", folder: `ether\cache`}}
	if got := withFolder.path("."); got != `ether\cache` {
		t.Fatalf("path(.) = %q", got)
	}
	if got := withFolder.path("ab/cd/seg.bin"); got != `ether\cache\ab\cd\seg.bin` {
		t.Fatalf("path(nested) = %q", got)
	}
	root := &smbFiles{address: smbAddress{host: "nas", share: "media"}}
	if got := root.path("pool.id"); got != "pool.id" {
		t.Fatalf("root path = %q", got)
	}
}

func TestDecodeSegmentCopiesPayload(t *testing.T) {
	var buf bytes.Buffer
	head := []byte("hello-")
	body := []byte("segment-payload")
	payload := append(append([]byte{}, head...), body...)
	if err := writeSegmentParts(&buf, head, body); err != nil {
		t.Fatalf("writeSegmentParts: %v", err)
	}
	raw := buf.Bytes()
	got, err := decodeSegment(raw, int64(len(payload)))
	if err != nil {
		t.Fatalf("decodeSegment: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload = %q, want %q", got, payload)
	}
	if cap(got) != len(payload) {
		t.Fatalf("cap(got) = %d, want %d (must not retain header backing array)", cap(got), len(payload))
	}
	raw[len(raw)-1] ^= 0xff
	if !bytes.Equal(got, payload) {
		t.Fatal("decoded payload aliased input buffer")
	}
	if _, err := decodeSegment([]byte("short"), 5); err == nil {
		t.Fatal("expected error for truncated segment")
	}
}

func TestValidateSharedFilesIntentAndMarker(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	dir := t.TempDir()
	files := localFiles{}

	// Empty directory is accepted for a fresh pool.
	if err := validateSharedFiles(dir, files, db); err != nil {
		t.Fatalf("empty dir rejected: %v", err)
	}

	// Non-empty directory without marker or intent is rejected.
	if err := os.WriteFile(filepath.Join(dir, "existing.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateSharedFiles(dir, files, db); err == nil || !strings.Contains(err.Error(), "empty folder") {
		t.Fatalf("non-empty dir error = %v, want empty folder error", err)
	}

	// Matching pool intent allows resuming an interrupted first mount.
	intentToken := "11111111-2222-3333-4444-555555555555"
	markerPath := filepath.Join(dir, sharedMarker)
	if err := os.WriteFile(markerPath, []byte(intentToken), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO segcache_pool_intents(token) VALUES(?)`, intentToken); err != nil {
		t.Fatalf("insert intent: %v", err)
	}
	if err := validateSharedFiles(dir, files, db); err != nil {
		t.Fatalf("matching intent rejected: %v", err)
	}

	// Once the pool row exists, matching marker passes and mismatched marker fails.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO segcache_pool(id,token) VALUES(1,?)`, intentToken); err != nil {
		t.Fatalf("insert pool: %v", err)
	}
	if err := validateSharedFiles(dir, files, db); err != nil {
		t.Fatalf("matching pool marker rejected: %v", err)
	}
	if err := os.WriteFile(markerPath, []byte("other-pool-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateSharedFiles(dir, files, db); err == nil || !strings.Contains(err.Error(), "pool marker") {
		t.Fatalf("mismatched marker error = %v, want pool marker error", err)
	}
}

func TestOpenNASOfflineFallback(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	// Bind and immediately close a local listener to get a guaranteed refused port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	localDir := filepath.Join(t.TempDir(), "nas-local")
	nas := NAS{Share: fmt.Sprintf("smb://127.0.0.1:%d/media/ether", port), Username: "ether", Password: "secret"}
	c, issue, err := OpenNAS(localDir, nas, 16<<20, db, "node-a", nil)
	if err != nil {
		t.Fatalf("OpenNAS fatal error: %v", err)
	}
	if issue == nil {
		t.Fatal("expected offline startup issue when connecting to closed local port")
	}
	if c == nil {
		t.Fatal("expected fallback cache instance on offline NAS startup")
	}
	defer func() { _ = c.Close() }()

	if !c.Shared() {
		t.Fatal("expected Shared() == true for NAS cache")
	}
	if !c.HasDiskBackend() {
		t.Fatal("expected HasDiskBackend() == true when local fallback is active")
	}
	if c.NASDiskUsage() == nil {
		t.Fatal("expected NASDiskUsage() != nil for SMB NAS cache")
	}
	wantSum := sha256.Sum256([]byte("local:" + localDir))
	wantPoolID := hex.EncodeToString(wantSum[:])
	if got := c.MediaPoolID(); got != wantPoolID {
		t.Fatalf("MediaPoolID() = %q, want %q", got, wantPoolID)
	}
}
