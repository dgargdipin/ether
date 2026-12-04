package veladist

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestManagedByEnvironmentDisablesMutatingActions(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	dir := t.TempDir()
	velaDir := filepath.Join(dir, "vela")
	if err := os.MkdirAll(velaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(velaDir, "index.html"), []byte("<html>vela</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(velaDir, ".ether-release.json"), []byte(`{"version":"0.4.2"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Make directory read-only to verify Status/Check/Install/Rollback never write.
	if err := os.Chmod(velaDir, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o755)
		_ = os.Chmod(velaDir, 0o755)
	})

	m := New(dir, "0.3.29", func() string { return srv.URL + "/stable.json" })
	m.SetManagedByEnvironment("ETHER_CLIENTS_DIR")

	st := m.Status()
	if !st.Installed || st.InstalledVersion != "0.4.2" {
		t.Fatalf("unexpected install status: %+v", st)
	}
	if !st.ManagedByEnvironment || st.EnvironmentVariable != "ETHER_CLIENTS_DIR" || st.RollbackAvailable || st.AvailableVersion != "" {
		t.Fatalf("unexpected managed status: %+v", st)
	}

	if err := m.Check(context.Background()); !errors.Is(err, ErrManagedByEnvironment) {
		t.Fatalf("Check err = %v, want ErrManagedByEnvironment", err)
	}
	if err := m.Install(context.Background()); !errors.Is(err, ErrManagedByEnvironment) {
		t.Fatalf("Install err = %v, want ErrManagedByEnvironment", err)
	}
	if err := m.Rollback(context.Background()); !errors.Is(err, ErrManagedByEnvironment) {
		t.Fatalf("Rollback err = %v, want ErrManagedByEnvironment", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("network was contacted %d times while managed by environment", hits.Load())
	}
}
