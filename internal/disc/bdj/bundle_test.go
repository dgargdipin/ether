package bdj

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

type closeTrackingEngine struct{ closed bool }

func (*closeTrackingEngine) Start(context.Context, disc.Disc) (disc.DiscState, error) {
	return disc.DiscState{}, nil
}
func (*closeTrackingEngine) Input(context.Context, disc.DiscInput) (disc.DiscState, error) {
	return disc.DiscState{}, nil
}
func (e *closeTrackingEngine) Close() error { e.closed = true; return nil }

type advancingEngine struct{ closeTrackingEngine }

func (*advancingEngine) Advance(context.Context) (disc.DiscState, error) {
	return disc.DiscState{Mode: disc.Play}, nil
}

func TestManagedEngineForwardsAdvance(t *testing.T) {
	manager := &BundleManager{active: make(map[*managedEngine]struct{})}
	manager.status.Enabled = true
	manager.status.State = "installed"
	wrapped := manager.Manage(&advancingEngine{})
	advancer, ok := wrapped.(disc.Advancer)
	if !ok {
		t.Fatal("managed engine does not expose Advance")
	}
	state, err := advancer.Advance(t.Context())
	if err != nil || state.Mode != disc.Play {
		t.Fatalf("Advance = %q, %v", state.Mode, err)
	}
	if err := wrapped.Close(); err != nil {
		t.Fatal(err)
	}
	state, err = advancer.Advance(t.Context())
	if err != nil || state.Mode != "" {
		t.Fatalf("Advance after close = %q, %v", state.Mode, err)
	}
}

type bundleFeatureEngine struct{ manager *BundleManager }

func (*bundleFeatureEngine) Start(context.Context, disc.Disc) (disc.DiscState, error) {
	return disc.DiscState{}, nil
}
func (*bundleFeatureEngine) Input(context.Context, disc.DiscInput) (disc.DiscState, error) {
	return disc.DiscState{}, nil
}
func (*bundleFeatureEngine) Close() error { return nil }
func (e *bundleFeatureEngine) DiscMenuAvailable() bool {
	bundle, _ := e.manager.Bundle()
	return validBundle(bundle)
}

func testArchive(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, name := range requiredBundleFiles(Platform()) {
		data := "x"
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func writeTestBundle(t *testing.T, dir string) {
	t.Helper()
	for _, name := range requiredBundleFiles(Platform()) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0755); err != nil {
			t.Fatal(err)
		}
	}
}

func testManager(t *testing.T, payload []byte, edit func(*Artifact), enabled *bool) (*BundleManager, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(payload) }))
	sum := sha256.Sum256(payload)
	a := Artifact{URL: srv.URL, SHA256: fmt.Sprintf("%x", sum), Size: int64(len(payload)), UnpackedSize: int64(len(requiredBundleFiles(Platform())))}
	if edit != nil {
		edit(&a)
	}
	m, err := NewBundleManager(BundleOptions{
		DataDir: t.TempDir(), Enabled: func() bool { return *enabled }, SetEnabled: func(v bool) error { *enabled = v; return nil },
		PolicyAllowed: func() bool { return true }, HTTPClient: srv.Client(), Environment: func(string) (string, bool) { return "", false },
		Manifest: Manifest{Version: "test.1", Artifacts: map[string]Artifact{Platform(): a}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, func() { m.Close(); srv.Close() }
}

func waitStatus(t *testing.T, m *BundleManager, state string) Status {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s := m.Status(); s.State == state {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("state = %q, want %q", m.Status().State, state)
	return Status{}
}

func TestBundleInstallEnableDisableRemove(t *testing.T) {
	enabled := false
	m, close := testManager(t, testArchive(t), nil, &enabled)
	defer close()
	if s := m.Status(); s.State != "off" || s.Enabled {
		t.Fatalf("default status = %+v", s)
	}
	if bundle, message := m.Bundle(); bundle != "" || message != "Java menus are off on this server" {
		t.Fatalf("default runtime = %q, %q", bundle, message)
	}
	if err := m.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, m, "installed")
	if !enabled || s.Version != "test.1" || s.Size == 0 {
		t.Fatalf("installed status = %+v", s)
	}
	for _, member := range requiredBundleFiles(Platform()) {
		if _, err := os.Stat(filepath.Join(m.versionDir(), member)); err != nil {
			t.Fatal(err)
		}
	}
	engine := &closeTrackingEngine{}
	managed := m.Manage(engine)
	if err := m.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if !engine.closed {
		t.Fatal("disabling the runtime did not stop its active session")
	}
	state, err := managed.Input(t.Context(), disc.DiscInput{})
	if err != nil || state.Reason != "play-main-feature" || state.Message != "Java menus are off on this server" {
		t.Fatalf("disabled session fallback = %+v, %v", state, err)
	}
	if s = m.Status(); s.Enabled || s.State != "installed" || !s.CanRemove {
		t.Fatalf("disabled status = %+v", s)
	}
	if err := m.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.root()); !os.IsNotExist(err) {
		t.Fatalf("runtime files remain: %v", err)
	}
}

func TestBundleInstallIsPublishedAtomically(t *testing.T) {
	payload := testArchive(t)
	release := make(chan struct{})
	requestStarted := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requestStarted)
		<-release
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	sum := sha256.Sum256(payload)
	enabled := true
	m, err := NewBundleManager(BundleOptions{
		DataDir: t.TempDir(), Enabled: func() bool { return enabled }, SetEnabled: func(v bool) error { enabled = v; return nil },
		PolicyAllowed: func() bool { return true }, HTTPClient: srv.Client(), Environment: func(string) (string, bool) { return "", false },
		Manifest: Manifest{Version: "atomic.1", Artifacts: map[string]Artifact{Platform(): {URL: srv.URL, SHA256: fmt.Sprintf("%x", sum), Size: int64(len(payload)), UnpackedSize: int64(len(requiredBundleFiles(Platform())))}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	<-requestStarted
	if _, err := os.Stat(m.versionDir()); !os.IsNotExist(err) {
		t.Fatalf("published directory exists before verification: %v", err)
	}
	close(release)
	if s := waitStatus(t, m, "installed"); s.Version != "atomic.1" {
		t.Fatalf("installed status = %+v", s)
	}
}

func TestBundleRejectsBadHashAndTruncatedDownload(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Artifact)
	}{
		{"hash", func(a *Artifact) { a.SHA256 = strings.Repeat("0", 64) }},
		{"truncated", func(a *Artifact) { a.Size += 10 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enabled := true
			m, close := testManager(t, testArchive(t), tc.edit, &enabled)
			defer close()
			s := waitStatus(t, m, "failed")
			if s.Error == "" {
				t.Fatal("missing failure reason")
			}
			if validBundle(m.versionDir()) {
				t.Fatal("invalid bundle was published")
			}
		})
	}
}

func TestBundleWrongArchitectureUnavailable(t *testing.T) {
	m, err := NewBundleManager(BundleOptions{DataDir: t.TempDir(), Enabled: func() bool { return true }, PolicyAllowed: func() bool { return true }, Environment: func(string) (string, bool) { return "", false }, Manifest: Manifest{Version: "test.1", Artifacts: map[string]Artifact{"other-arch": {URL: "https://example.invalid/x", SHA256: strings.Repeat("0", 64), Size: 1, UnpackedSize: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if s := m.Status(); s.State != "unavailable" || !s.Locked || s.Enabled || s.LockReason != "platform" {
		t.Fatalf("status = %+v", s)
	}
}

func TestBundlePolicyAndHostRuntime(t *testing.T) {
	t.Run("policy", func(t *testing.T) {
		m, err := NewBundleManager(BundleOptions{DataDir: t.TempDir(), Enabled: func() bool { return true }, PolicyAllowed: func() bool { return false }, Environment: func(string) (string, bool) { return "", false }, Manifest: Manifest{Version: "test.1"}})
		if err != nil {
			t.Fatal(err)
		}
		if s := m.Status(); !s.Locked || s.Enabled || s.LockReason != "operator-policy" {
			t.Fatalf("status = %+v", s)
		}
	})
	t.Run("environment", func(t *testing.T) {
		dir := t.TempDir()
		writeTestBundle(t, dir)
		m, err := NewBundleManager(BundleOptions{DataDir: t.TempDir(), Enabled: func() bool { return false }, SetEnabled: func(bool) error { return nil }, PolicyAllowed: func() bool { return true }, Environment: func(k string) (string, bool) { return dir, k == "ETHER_BDJ_BUNDLE" }, Manifest: Manifest{Version: "test.1"}})
		if err != nil {
			t.Fatal(err)
		}
		if s := m.Status(); s.Locked || s.Enabled || s.State != "installed" || !s.HostProvided {
			t.Fatalf("status = %+v", s)
		}
		if bundle, _ := m.Bundle(); bundle != "" {
			t.Fatalf("runtime while off = %q", bundle)
		}
		if err := m.SetEnabled(true); err != nil {
			t.Fatal(err)
		}
		if bundle, message := m.Bundle(); bundle != dir || message != "" {
			t.Fatalf("runtime after turning on = %q, %q", bundle, message)
		}
		if err := m.SetEnabled(false); err != nil {
			t.Fatal(err)
		}
		if bundle, _ := m.Bundle(); bundle != "" {
			t.Fatalf("runtime after turning off = %q", bundle)
		}
	})
	t.Run("beside executable", func(t *testing.T) {
		host := t.TempDir()
		dir := filepath.Join(host, "bdj")
		writeTestBundle(t, dir)
		m, err := NewBundleManager(BundleOptions{
			DataDir: t.TempDir(), Enabled: func() bool { return true }, PolicyAllowed: func() bool { return true },
			Environment: func(string) (string, bool) { return "", false },
			Executable:  func() (string, error) { return filepath.Join(host, "ether"), nil },
			Manifest:    Manifest{Version: "test.1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if s := m.Status(); s.Locked || !s.Enabled || s.State != "installed" || !s.HostProvided {
			t.Fatalf("status = %+v", s)
		}
		if bundle, message := m.Bundle(); bundle != dir || message != "" {
			t.Fatalf("runtime = %q, %q", bundle, message)
		}
		service := disc.NewService(t.Context(), disc.ServiceOptions{Factories: map[disc.DiscFormat]disc.Factory{
			disc.BDJ: func() disc.Engine { return &bundleFeatureEngine{manager: m} },
		}})
		t.Cleanup(service.Close)
		feature := service.Feature()
		if !feature.Available || len(feature.Formats) != 1 || feature.Formats[0] != disc.BDJ {
			t.Fatalf("disc feature = %+v", feature)
		}
	})
}
