// Package webclient provides the official Jellyfin Web build that the native
// Jellyfin apps (Android, iOS/iPadOS, Desktop, webOS, Xbox) load from
// <server>/web/. Nothing is bundled: the pinned .deb is downloaded from
// repo.jellyfin.org when Jellyfin is turned on and cached under the data directory.
package webclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Pinned artifact. One place, so an upgrade is a single edit. The URL is the
// stable Debian pool path; repo.jellyfin.org redirects it to a mirror, so the
// downloader must follow redirects (HTTPS only).
const (
	Version = "12.4"
	URL     = "https://repo.jellyfin.org/files/server/debian/stable/v12.4/amd64/jellyfin-web_12.4%2Bdeb13_all.deb"
	SHA256  = "30561fda7e4ec2f48cfc86119b7bdf7f9fe319ebdc22069a5096ba4999198b64"
	Size    = 32062514
)

// ErrManagedMissing is returned when ReadOnly is true and the verified
// Jellyfin Web build is not present in Dir.
var ErrManagedMissing = errors.New("Jellyfin Web is not present in the read-only clients directory")

// Extraction limits guard the disk against a hostile or corrupt archive.
const (
	maxExtractedBytes = 200 << 20 // 200 MiB
	maxExtractedFiles = 20000
)

// backoffDelay is how long a failed download is remembered before a viewer may
// trigger another attempt. Without it a broken mirror would be retried on
// every request to /web.
const backoffDelay = 10 * time.Minute

// webPrefix is the only tree extracted from the data archive.
const webPrefix = "./usr/share/jellyfin/web/"

// Installer fetches, verifies and caches the pinned Jellyfin Web build.
// The zero value is unusable; construct with New.
type Installer struct {
	// Dir is the install root: Dir/Version holds the extracted files, and a
	// version marker beside it records the verified version and sha.
	Dir string
	// ReadOnly disables runtime downloads and disk writes (used when
	// ETHER_CLIENTS_DIR points to a read-only pre-seeded directory).
	ReadOnly bool
	// HTTP downloads the artifact. It should go through Ether's egress when a
	// client is available to the caller; nil falls back to a plain client.
	HTTP *http.Client

	// Overridable in tests; they default to the pinned constants.
	URL    string
	SHA256 string
	Size   int64

	mu     sync.Mutex
	flight *flight
	failed error
	failAt time.Time
	now    func() time.Time
}

type flight struct {
	done     chan struct{}
	dir      string
	err      error
	canceled bool
}

// New constructs an Installer for dir.
func New(dir string, httpClient *http.Client) *Installer {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Minute}
	}
	return &Installer{
		Dir:    dir,
		HTTP:   httpClient,
		URL:    URL,
		SHA256: SHA256,
		Size:   Size,
		now:    time.Now,
	}
}

// Ready reports whether dir contains a verified Jellyfin Web install for the
// pinned Version and SHA256 without writing to disk or starting a download.
func Ready(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	_, ok := New(dir, nil).verifyMarker()
	return ok
}

// Status is the observable state of the local install.
type Status int

const (
	// StatusReady means a verified install is present.
	StatusReady Status = iota
	// StatusDownloading means the first download is in progress.
	StatusDownloading
	// StatusFailed means the last download or extraction failed.
	StatusFailed
)

// State reports the current status without starting any work. Err is non-nil
// only for StatusFailed and carries owner-facing text.
func (in *Installer) State() (Status, error) {
	if in == nil || in.Dir == "" {
		return StatusFailed, errors.New("web client is not configured")
	}
	if _, ok := in.verifyMarker(); ok {
		return StatusReady, nil
	}
	if in.ReadOnly {
		return StatusFailed, ErrManagedMissing
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.flight != nil {
		return StatusDownloading, nil
	}
	if in.failed != nil {
		return StatusFailed, in.failed
	}
	return StatusDownloading, nil
}

// Begin starts the first install in the background if none is present or
// running, and reports the current state. It never blocks on the download, so
// a request handler can answer a "preparing" page while it runs. Concurrent
// calls share one download.
func (in *Installer) Begin() (Status, error) {
	if in == nil || in.Dir == "" {
		return StatusFailed, errors.New("web client is not configured")
	}
	if _, ok := in.verifyMarker(); ok {
		return StatusReady, nil
	}
	if in.ReadOnly {
		return StatusFailed, ErrManagedMissing
	}
	in.mu.Lock()
	running := in.flight != nil
	failing := in.failed != nil && in.now().Before(in.failAt)
	err := in.failed
	in.mu.Unlock()
	if failing {
		return StatusFailed, err
	}
	if !running {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
			defer cancel()
			_, _ = in.Ensure(ctx)
		}()
	}
	return StatusDownloading, nil
}

// Ensure returns the directory holding the extracted build, installing it on
// first use. Concurrent callers share a single download. After a failure the
// error is remembered for backoffDelay; callers within that window receive the
// same error without another attempt.
func (in *Installer) Ensure(ctx context.Context) (string, error) {
	if in == nil || in.Dir == "" {
		return "", errors.New("web client is not configured")
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if dir, ok := in.verifyMarker(); ok {
			return dir, nil
		}
		if in.ReadOnly {
			return "", ErrManagedMissing
		}

		in.mu.Lock()
		if in.failed != nil && in.now().Before(in.failAt) {
			err := in.failed
			in.mu.Unlock()
			return "", err
		}
		if f := in.flight; f != nil {
			in.mu.Unlock()
			select {
			case <-f.done:
				if f.canceled {
					continue
				}
				return f.dir, f.err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		f := &flight{done: make(chan struct{})}
		in.flight = f
		in.mu.Unlock()

		dir, err := in.install(ctx)
		cancelErr := ctx.Err()

		in.mu.Lock()
		in.flight = nil
		switch {
		case err == nil:
			in.failed = nil
		case cancelErr != nil:
			err = cancelErr
			f.canceled = true
		default:
			in.failed = err
			in.failAt = in.now().Add(backoffDelay)
		}
		f.dir, f.err = dir, err
		close(f.done)
		in.mu.Unlock()
		return dir, err
	}
}

// Installers share a publication lock for the same versioned destination.
// Downloads and extraction can proceed independently.
type publicationLock struct {
	sync.Mutex
	users int
}

var (
	publicationMu sync.Mutex
	publications  = make(map[string]*publicationLock)
)

func lockPublication(dest string) func() {
	publicationMu.Lock()
	lock := publications[dest]
	if lock == nil {
		lock = &publicationLock{}
		publications[dest] = lock
	}
	lock.users++
	publicationMu.Unlock()

	lock.Lock()
	return func() {
		lock.Unlock()
		publicationMu.Lock()
		lock.users--
		if lock.users == 0 {
			delete(publications, dest)
		}
		publicationMu.Unlock()
	}
}

// install downloads and extracts into a temp dir, then atomically renames the
// finished tree into place and writes the marker.
func (in *Installer) install(ctx context.Context) (string, error) {
	if dir, ok := in.verifyMarker(); ok {
		return dir, nil
	}
	if err := os.MkdirAll(in.Dir, 0o700); err != nil {
		return "", fmt.Errorf("create client dir: %w", err)
	}
	abs, err := filepath.Abs(in.Dir)
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	parent := filepath.Join(root, Version)
	tmp, err := os.MkdirTemp(root, ".install-*")
	if err != nil {
		return "", fmt.Errorf("temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)

	staged := filepath.Join(tmp, "web")
	if err := os.Mkdir(staged, 0o700); err != nil {
		return "", err
	}
	archive := filepath.Join(tmp, "jellyfin-web.deb")
	if err := in.download(ctx, archive); err != nil {
		return "", err
	}
	f, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	err = Extract(f, staged)
	// Close before the rename: Windows refuses to rename a directory that
	// holds an open file.
	f.Close()
	if err != nil {
		return "", err
	}
	if err := validateStagedLaunch(staged); err != nil {
		return "", err
	}
	stagedMarker := filepath.Join(tmp, "verified")
	marker := fmt.Sprintf("%s %s %d\n", Version, in.SHA256, in.Size)
	if err := os.WriteFile(stagedMarker, []byte(marker), 0o600); err != nil {
		return "", err
	}

	unlock := lockPublication(parent)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if dir, ok := in.verifyMarker(); ok {
		return dir, nil
	}
	// Invalidate any previous marker before changing the tree. Publish the
	// replacement marker only once the verified files are in place.
	if err := os.Remove(in.markerPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.RemoveAll(parent); err != nil {
		return "", err
	}
	if err := os.Rename(staged, parent); err != nil {
		return "", fmt.Errorf("publish install: %w", err)
	}
	if err := os.Rename(stagedMarker, in.markerPath()); err != nil {
		return "", fmt.Errorf("publish install marker: %w", err)
	}
	return filepath.Join(in.Dir, Version), nil
}

func launchFileReady(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, "index.html"))
	return err == nil && usableLaunchFile(info)
}

func usableLaunchFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Size() > 0
}

func validateStagedLaunch(dir string) error {
	if !launchFileReady(dir) {
		return errors.New("Jellyfin Web package needs a nonempty index.html")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "index.html"))
	if err != nil {
		return fmt.Errorf("read Jellyfin Web index.html: %w", err)
	}
	if _, err := Adapt("index.html", raw); err != nil {
		return fmt.Errorf("Jellyfin Web package needs an index.html with the expected player scripts: %w", err)
	}
	return nil
}

func (in *Installer) download(ctx context.Context, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
	if err != nil {
		return err
	}
	resp, err := in.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("download jellyfin web: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download jellyfin web: unexpected status %d", resp.StatusCode)
	}

	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	h := sha256.New()
	// Read one byte past the declared size so an oversized body is refused
	// rather than silently truncated.
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, in.Size+1))
	closeErr := f.Close()
	if err != nil {
		return fmt.Errorf("download jellyfin web: %w", err)
	}
	if closeErr != nil {
		return closeErr
	}
	if n != in.Size {
		return fmt.Errorf("download jellyfin web: got %d bytes, want %d", n, in.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, in.SHA256) {
		return fmt.Errorf("download jellyfin web: sha256 mismatch (got %s)", got)
	}
	return nil
}

func (in *Installer) markerPath() string {
	return filepath.Join(in.Dir, "version-"+Version+".sha256")
}

// verifyMarker returns the install directory only when the marker exists,
// records the expected version and sha, and the launch file is usable.
func (in *Installer) verifyMarker() (string, bool) {
	b, err := os.ReadFile(in.markerPath())
	if err != nil {
		return "", false
	}
	fields := strings.Fields(string(b))
	if len(fields) != 3 || fields[0] != Version || !strings.EqualFold(fields[1], in.SHA256) {
		return "", false
	}
	if _, err := strconv.ParseInt(fields[2], 10, 64); err != nil {
		return "", false
	}
	dir := filepath.Join(in.Dir, Version)
	if !launchFileReady(dir) {
		return "", false
	}
	return dir, true
}
