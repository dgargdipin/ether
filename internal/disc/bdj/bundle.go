package bdj

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/disc"
)

//go:embed manifest.json
var bundledManifest []byte

type Artifact struct {
	URL          string `json:"url"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	UnpackedSize int64  `json:"unpackedSize"`
}

type Manifest struct {
	Version   string              `json:"version"`
	Artifacts map[string]Artifact `json:"artifacts"`
}

func ParseManifest(raw []byte) (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return m, fmt.Errorf("BD-J manifest: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return m, errors.New("BD-J manifest contains trailing data")
	}
	return m, validateManifest(m)
}

func validateManifest(m Manifest) error {
	if m.Version == "" || m.Version == "." || m.Version == ".." || strings.IndexFunc(m.Version, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r))
	}) >= 0 {
		return errors.New("BD-J manifest has invalid version")
	}
	for platform, a := range m.Artifacts {
		if platform == "" || a.URL == "" || len(a.SHA256) != 64 || a.Size <= 0 || a.UnpackedSize <= 0 {
			return fmt.Errorf("BD-J manifest has invalid artifact %q", platform)
		}
		if _, err := hex.DecodeString(a.SHA256); err != nil {
			return fmt.Errorf("BD-J manifest artifact %q: invalid SHA-256", platform)
		}
	}
	return nil
}

func BundledManifest() (Manifest, error) { return ParseManifest(bundledManifest) }

func Platform() string { return runtime.GOOS + "-" + runtime.GOARCH }

type Status struct {
	State        string `json:"state"`
	Enabled      bool   `json:"enabled"`
	Locked       bool   `json:"locked"`
	HostProvided bool   `json:"hostProvided,omitempty"`
	LockReason   string `json:"lockReason,omitempty"`
	Version      string `json:"version,omitempty"`
	Size         int64  `json:"size,omitempty"`
	Downloaded   int64  `json:"downloaded,omitempty"`
	DownloadSize int64  `json:"downloadSize,omitempty"`
	Error        string `json:"error,omitempty"`
	CanRemove    bool   `json:"canRemove,omitempty"`
	Platform     string `json:"platform"`
}

type BundleOptions struct {
	DataDir       string
	Enabled       func() bool
	SetEnabled    func(bool) error
	PolicyAllowed func() bool
	HTTPClient    *http.Client
	Environment   func(string) (string, bool)
	// Executable resolves the running Ether binary. A valid bdj directory
	// beside it is a host-managed runtime, just like ETHER_BDJ_BUNDLE.
	Executable func() (string, error)
	Manifest   Manifest
}

// BundleManager owns the optional downloaded runtime. Installation directories
// are immutable; rename publishes a fully verified tree in one operation.
type BundleManager struct {
	opMu       sync.Mutex
	mu         sync.Mutex
	opts       BundleOptions
	status     Status
	cancel     context.CancelFunc
	generation uint64
	manifest   Manifest
	active     map[*managedEngine]struct{}
	hostBundle string
}

func NewBundleManager(opts BundleOptions) (*BundleManager, error) {
	if opts.Environment == nil {
		opts.Environment = os.LookupEnv
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = http.DefaultClient
	}
	if opts.Executable == nil {
		opts.Executable = os.Executable
	}
	m := opts.Manifest
	if m.Version == "" && m.Artifacts == nil {
		var err error
		m, err = BundledManifest()
		if err != nil {
			return nil, err
		}
	} else if err := validateManifest(m); err != nil {
		return nil, err
	}
	b := &BundleManager{opts: opts, manifest: m, active: make(map[*managedEngine]struct{})}
	b.refreshLocked()
	if b.status.Enabled && !b.status.Locked && !b.status.HostProvided && b.status.State != "installed" && b.status.State != "unavailable" {
		b.startLocked()
	}
	return b, nil
}

func (b *BundleManager) root() string { return filepath.Join(b.opts.DataDir, "bdj") }
func (b *BundleManager) versionDir() string {
	return filepath.Join(b.root(), "versions", b.manifest.Version)
}

func requiredBundleFiles(platform string) []string {
	if platform == "windows-amd64" {
		return []string{
			"ether-bdj-sidecar.exe",
			"libbluray-2.dll",
			"jre/bin/java.exe",
			"jre/bin/server/jvm.dll",
			"jars/libbluray-j2se-1.3.4.jar",
			"jars/libbluray-awt-j2se-1.3.4.jar",
		}
	}
	return []string{"ether-bdj-sidecar", "jre/bin/java", "jars/libbluray-j2se-1.3.4.jar"}
}

func validBundle(path string) bool {
	for _, member := range requiredBundleFiles(Platform()) {
		info, err := os.Stat(filepath.Join(path, member))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return false
		}
	}
	return true
}

func dirSize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, e := d.Info(); e == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func installedRuntimesSize(root string) int64 {
	entries, _ := os.ReadDir(filepath.Join(root, "versions"))
	var total int64
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			total += dirSize(filepath.Join(root, "versions", entry.Name()))
		}
	}
	return total
}

func (b *BundleManager) refreshLocked() {
	allowed := b.opts.PolicyAllowed == nil || b.opts.PolicyAllowed()
	enabled := b.opts.Enabled != nil && b.opts.Enabled()
	b.hostBundle = ""
	b.status = Status{State: "off", Enabled: enabled, Platform: Platform()}
	if !allowed {
		b.status.Locked, b.status.LockReason, b.status.Enabled = true, "operator-policy", false
		return
	}
	if path, ok := b.opts.Environment("ETHER_BDJ_BUNDLE"); ok {
		b.status.HostProvided = true
		if validBundle(path) {
			b.hostBundle = path
			b.status.State, b.status.Size = "installed", dirSize(path)
		} else {
			b.status.State, b.status.Error = "failed", "The runtime provided by the host is incomplete."
		}
		return
	}
	if executable, err := b.opts.Executable(); err == nil {
		path := filepath.Join(filepath.Dir(executable), "bdj")
		if validBundle(path) {
			b.hostBundle = path
			b.status.HostProvided = true
			b.status.State, b.status.Size = "installed", dirSize(path)
			return
		}
	}
	a, ok := b.manifest.Artifacts[Platform()]
	if !ok {
		b.status.State, b.status.Locked, b.status.LockReason, b.status.Enabled = "unavailable", true, "platform", false
		return
	}
	b.status.DownloadSize = a.Size
	if validBundle(b.versionDir()) {
		b.status.State, b.status.Version, b.status.Size, b.status.CanRemove = "installed", b.manifest.Version, dirSize(b.versionDir()), true
	} else if size := installedRuntimesSize(b.root()); size > 0 {
		b.status.Size, b.status.CanRemove = size, true
	}
}

func (b *BundleManager) Status() Status { b.mu.Lock(); defer b.mu.Unlock(); return b.status }

func (b *BundleManager) Bundle() (string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.status.State != "installed" || !b.status.Enabled {
		return "", fallbackMessage(b.status)
	}
	if b.hostBundle != "" {
		return b.hostBundle, ""
	}
	return b.versionDir(), ""
}

func fallbackMessage(s Status) string {
	switch s.LockReason {
	case "operator-policy":
		return "Java menus are disabled by this server's operator"
	case "platform":
		return "Java menus are not available on this platform"
	}
	if s.Enabled {
		return "Java menus are not installed on this server"
	}
	return "Java menus are off on this server"
}

func (b *BundleManager) SetEnabled(on bool) error {
	b.opMu.Lock()
	defer b.opMu.Unlock()
	b.mu.Lock()
	if b.status.Locked {
		b.mu.Unlock()
		return errors.New("BD-J setting is locked")
	}
	if b.opts.SetEnabled == nil {
		b.mu.Unlock()
		return errors.New("BD-J setting cannot be saved")
	}
	setEnabled := b.opts.SetEnabled
	b.mu.Unlock()
	if err := setEnabled(on); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status.Enabled = on
	if b.status.HostProvided {
		if !on {
			b.stopSessionsLocked()
		}
		return nil
	}
	if !on {
		b.generation++
		if b.cancel != nil {
			b.cancel()
			b.cancel = nil
		}
		b.stopSessionsLocked()
		if b.status.State != "installed" {
			b.status.State, b.status.Error, b.status.Downloaded = "off", "", 0
		}
		if size := installedRuntimesSize(b.root()); size > 0 {
			b.status.Size, b.status.CanRemove = size, true
		}
		return nil
	}
	if b.status.State != "installed" {
		b.startLocked()
	}
	return nil
}

func (b *BundleManager) Retry() error {
	b.opMu.Lock()
	defer b.opMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.status.Locked || b.status.HostProvided || !b.status.Enabled {
		return errors.New("BD-J download is unavailable")
	}
	b.startLocked()
	return nil
}

func (b *BundleManager) startLocked() {
	if b.cancel != nil {
		b.cancel()
	}
	a, ok := b.manifest.Artifacts[Platform()]
	if !ok {
		b.status.State = "unavailable"
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.generation++
	generation := b.generation
	b.cancel = cancel
	b.status.State, b.status.Error, b.status.Downloaded, b.status.DownloadSize = "downloading", "", 0, a.Size
	go b.download(ctx, generation, a)
}

func (b *BundleManager) download(ctx context.Context, generation uint64, a Artifact) {
	err := b.install(ctx, generation, a)
	b.mu.Lock()
	defer b.mu.Unlock()
	if generation != b.generation {
		return
	}
	b.cancel = nil
	if err != nil {
		if errors.Is(err, context.Canceled) && !b.status.Enabled {
			return
		}
		b.status.State, b.status.Error = "failed", err.Error()
		return
	}
	b.status.State, b.status.Version, b.status.Size, b.status.CanRemove = "installed", b.manifest.Version, dirSize(b.versionDir()), true
}

type progressWriter struct {
	b          *BundleManager
	generation uint64
	n          int64
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func (w *progressWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	w.b.mu.Lock()
	if w.generation == w.b.generation {
		w.b.status.Downloaded = w.n
	}
	w.b.mu.Unlock()
	return len(p), nil
}

func (b *BundleManager) install(ctx context.Context, generation uint64, a Artifact) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return err
	}
	res, err := b.opts.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("download failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed: HTTP %d", res.StatusCode)
	}
	if err := os.MkdirAll(filepath.Join(b.root(), "versions"), 0755); err != nil {
		return err
	}
	archive, err := os.CreateTemp(filepath.Join(b.root(), "versions"), ".download-*.tar.gz")
	if err != nil {
		return err
	}
	archivePath := archive.Name()
	defer os.Remove(archivePath)
	h := sha256.New()
	p := &progressWriter{b: b, generation: generation}
	n, copyErr := io.Copy(io.MultiWriter(archive, h, p), io.LimitReader(res.Body, a.Size+1))
	closeErr := archive.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return fmt.Errorf("download failed: %w", err)
	}
	if n != a.Size {
		return fmt.Errorf("download size mismatch: got %d, want %d", n, a.Size)
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), a.SHA256) {
		return errors.New("download SHA-256 mismatch")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	archive, err = os.Open(archivePath)
	if err != nil {
		return err
	}
	defer archive.Close()
	gz, err := gzip.NewReader(archive)
	if err != nil {
		return fmt.Errorf("invalid archive: %w", err)
	}
	tmp, err := os.MkdirTemp(filepath.Join(b.root(), "versions"), ".install-")
	if err != nil {
		_ = gz.Close()
		return err
	}
	defer os.RemoveAll(tmp)
	var unpacked int64
	tr := tar.NewReader(gz)
	for {
		if err := ctx.Err(); err != nil {
			_ = gz.Close()
			return err
		}
		hdr, e := tr.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			_ = gz.Close()
			return fmt.Errorf("invalid archive: %w", e)
		}
		name := filepath.Clean(filepath.FromSlash(hdr.Name))
		if name == "." {
			continue
		}
		if !filepath.IsLocal(name) {
			_ = gz.Close()
			return errors.New("archive contains an unsafe path")
		}
		dst := filepath.Join(tmp, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(dst, 0755)
		case tar.TypeReg:
			if hdr.Size < 0 || hdr.Size > a.UnpackedSize-unpacked {
				_ = gz.Close()
				return errors.New("archive exceeds unpacked size")
			}
			unpacked += hdr.Size
			if err = os.MkdirAll(filepath.Dir(dst), 0755); err == nil {
				var f *os.File
				f, err = os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, os.FileMode(hdr.Mode)&0755)
				if err == nil {
					_, err = io.CopyN(f, contextReader{ctx: ctx, r: tr}, hdr.Size)
					err = errors.Join(err, f.Close())
				}
			}
		default:
			err = errors.New("archive contains unsupported entries")
		}
		if err != nil {
			_ = gz.Close()
			return err
		}
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("truncated archive: %w", err)
	}
	if unpacked != a.UnpackedSize {
		return fmt.Errorf("unpacked size mismatch: got %d, want %d", unpacked, a.UnpackedSize)
	}
	if !validBundle(tmp) {
		return errors.New("downloaded runtime is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if generation != b.generation || !b.status.Enabled {
		return context.Canceled
	}
	target := b.versionDir()
	if validBundle(target) {
		return nil
	}
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		if validBundle(target) {
			return nil
		}
		return err
	}
	return nil
}

func (b *BundleManager) Remove() error {
	b.opMu.Lock()
	defer b.opMu.Unlock()
	b.mu.Lock()
	if b.status.Locked || b.status.HostProvided {
		b.mu.Unlock()
		return errors.New("BD-J files are managed by the host")
	}
	setEnabled := b.opts.SetEnabled
	b.mu.Unlock()
	if setEnabled != nil {
		if err := setEnabled(false); err != nil {
			return err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status.Enabled = false
	b.generation++
	if b.cancel != nil {
		b.cancel()
		b.cancel = nil
	}
	b.stopSessionsLocked()
	if err := os.RemoveAll(b.root()); err != nil {
		return err
	}
	b.status = Status{State: "off", Enabled: false, Platform: Platform(), DownloadSize: b.status.DownloadSize}
	return nil
}

func (b *BundleManager) Close() {
	b.mu.Lock()
	b.generation++
	if b.cancel != nil {
		b.cancel()
	}
	b.stopSessionsLocked()
	b.mu.Unlock()
}

// Manage registers one live BD-J engine so disabling the optional runtime
// immediately tears down its sidecar and playback session.
func (b *BundleManager) Manage(engine disc.Engine) disc.Engine {
	m := &managedEngine{owner: b, engine: engine}
	b.mu.Lock()
	if !b.status.Enabled || b.status.State != "installed" {
		_ = engine.Close()
		m.engine = nil
		b.mu.Unlock()
		return m
	}
	b.active[m] = struct{}{}
	b.mu.Unlock()
	return m
}

func (b *BundleManager) stopSessionsLocked() {
	for engine := range b.active {
		engine.close()
	}
}

type managedEngine struct {
	owner  *BundleManager
	mu     sync.Mutex
	engine disc.Engine
}

func (m *managedEngine) Start(ctx context.Context, d disc.Disc) (disc.DiscState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.engine == nil {
		return disc.DiscState{Mode: disc.Ended, Reason: "play-main-feature", Message: "Java menus are off on this server"}, nil
	}
	return m.engine.Start(ctx, d)
}

func (m *managedEngine) Input(ctx context.Context, in disc.DiscInput) (disc.DiscState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.engine == nil {
		return disc.DiscState{Mode: disc.Ended, Reason: "play-main-feature", Message: "Java menus are off on this server"}, nil
	}
	return m.engine.Input(ctx, in)
}

func (m *managedEngine) Advance(ctx context.Context) (disc.DiscState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if engine, ok := m.engine.(disc.Advancer); ok {
		return engine.Advance(ctx)
	}
	return disc.DiscState{}, nil
}

func (m *managedEngine) Close() error {
	m.owner.mu.Lock()
	defer m.owner.mu.Unlock()
	return m.close()
}

func (m *managedEngine) close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.owner.active, m)
	if m.engine == nil {
		return nil
	}
	err := m.engine.Close()
	m.engine = nil
	return err
}
