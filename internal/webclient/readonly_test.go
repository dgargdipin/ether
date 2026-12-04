package webclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func seedJellyfinWebDir(t *testing.T, root string) {
	t.Helper()
	verDir := filepath.Join(root, Version)
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verDir, "index.html"), []byte("<html>preseeded-jellyfin</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("%s %s %d\n", Version, SHA256, Size)
	if err := os.WriteFile(filepath.Join(root, "version-"+Version+".sha256"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadOnlyInstallerServesPreseededWithoutWritesOrNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	root := t.TempDir()
	seedJellyfinWebDir(t, root)
	if err := os.Chmod(filepath.Join(root, Version), 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(root, 0o755)
		_ = os.Chmod(filepath.Join(root, Version), 0o755)
	})

	if !Ready(root) {
		t.Fatal("Ready(root) = false, want true")
	}

	in := New(root, srv.Client())
	in.URL = srv.URL
	in.ReadOnly = true

	if st, err := in.State(); st != StatusReady || err != nil {
		t.Fatalf("State() = (%v, %v), want Ready", st, err)
	}
	if st, err := in.Begin(); st != StatusReady || err != nil {
		t.Fatalf("Begin() = (%v, %v), want Ready", st, err)
	}
	dir, err := in.Ensure(context.Background())
	if err != nil || dir != filepath.Join(root, Version) {
		t.Fatalf("Ensure() = (%q, %v)", dir, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP hits = %d, want 0", hits.Load())
	}
}

func TestReadOnlyInstallerMissingClientNeverDownloads(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	root := t.TempDir()
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })

	if Ready(root) {
		t.Fatal("Ready(empty) = true, want false")
	}

	in := New(root, srv.Client())
	in.URL = srv.URL
	in.ReadOnly = true

	if st, err := in.State(); st != StatusFailed || !errors.Is(err, ErrManagedMissing) {
		t.Fatalf("State() = (%v, %v), want (Failed, ErrManagedMissing)", st, err)
	}
	if st, err := in.Begin(); st != StatusFailed || !errors.Is(err, ErrManagedMissing) {
		t.Fatalf("Begin() = (%v, %v), want (Failed, ErrManagedMissing)", st, err)
	}
	if _, err := in.Ensure(context.Background()); !errors.Is(err, ErrManagedMissing) {
		t.Fatalf("Ensure() err = %v, want ErrManagedMissing", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP hits = %d, want 0", hits.Load())
	}
}
