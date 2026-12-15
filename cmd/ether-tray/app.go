// Command ether-tray is Ether's tray / menu-bar companion: it shows
// server status, opens the web UI, starts/stops the service, checks the
// signed update feed (notify only: the server installs updates itself)
// and can launch at login. The GUI lives in tray.go
// (requires CGO on macOS); everything testable lives here and in
// status.go / autostart.go so `go test` covers it headlessly.
package main

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/service"
	"github.com/braedonsaunders/ether/internal/updater"
)

// Tray icons (regenerate: go run scripts/generate-tray-icons.go cmd/ether-tray/assets).
//
//go:embed assets/icon-template.png
var iconTemplate []byte

//go:embed assets/icon.png
var iconPNG []byte

//go:embed assets/icon-off.png
var iconOffPNG []byte

//go:embed assets/icon.ico
var iconICO []byte

const (
	defaultBaseURL = "http://127.0.0.1:32400"
	plexWebURL     = "https://app.plex.tv/desktop"
)

// ServiceController is the slice of *service.Service the tray needs.
type ServiceController interface {
	Start() error
	Stop() error
	Restart() error
	Status() (service.Status, error)
}

type app struct {
	overrideStatus *StatusClient
	baseURL        string
	resolveLocal   func(context.Context) service.LocalEndpoints
	status         *StatusClient
	svc            ServiceController // nil when the service manager is unavailable
	updates        UpdateChecker     // nil when no release key is compiled in (dev builds)
	installer      InstallerLauncher // macOS installer releases; nil like updates
	goos           string            // empty: runtime.GOOS (tests override)
	cfg            config.Updates
	dataDir        string
	autostart      *Autostart
	openURL        func(string) error
	log            *slog.Logger
	version        string // empty: updater.Version (tests override)
	// staleChecked is set once the restart-after-upgrade decision has been
	// made for this tray start (see restartStaleServer).
	staleChecked atomic.Bool

	// serverExe overrides the bundle lookup in tests.
	serverExe string
	// launchdDisabled, enableLaunchd and launchDirectFn are test seams.
	// Nil uses the macOS launchctl helpers.
	launchdDisabled func(label string) bool
	enableLaunchd   func(label string) error
	launchDirectFn  func() error
	notify          func(title, body string)

	noticeMu sync.Mutex
	notice   startNotice
}

func newApp(log *slog.Logger) *app {
	override := strings.TrimRight(os.Getenv("ETHER_URL"), "/")
	dataDir := config.DefaultDataDir()
	localHTTP := &http.Client{
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	cfg := config.Updates{Channel: "stable"}
	if c, err := openServerConfig(dataDir); err == nil {
		cfg = c.Updates
	} else {
		// Expected on Windows: the service's %ProgramData%\Ether is locked
		// to SYSTEM and Administrators, so the tray (a normal user) uses
		// published non-secret endpoint and default update settings.
		log.Debug("tray: server config not readable; using default update settings", "dir", dataDir, "err", err)
	}
	a := &app{
		resolveLocal: func(ctx context.Context) service.LocalEndpoints {
			if endpoints, err := service.ReadLocalEndpoints(dataDir); err == nil {
				return endpoints
			}
			return discoverLocalEndpoints(ctx, dataDir, localHTTP, service.ReadLocalURL)
		},
		status:    NewStatusClient("", localHTTP),
		cfg:       cfg,
		dataDir:   dataDir,
		autostart: DefaultAutostart(),
		log:       log,
	}
	if override != "" {
		a.overrideStatus = NewStatusClient(override, &http.Client{Timeout: localHTTP.Timeout})
	}
	a.openURL = func(u string) error { return OpenBrowser(u) }

	// Control-only service handle (no RunFunc): install/start/stop/status.
	opts := service.DefaultOptions()
	opts.DataDir = dataDir
	if exe := serverExecutable(); exe != "" {
		opts.Executable = exe
		if svc, err := service.New(nil, opts); err == nil {
			a.svc = svc
		} else {
			log.Warn("tray: service control unavailable", "err", err)
		}
	} else {
		log.Warn("tray: server executable not found; service control unavailable")
	}
	if uc, err := newUpdateClient(cfg, log); err == nil {
		a.updates, a.installer = uc, uc
	} else {
		log.Debug("tray: update checks disabled", "err", err)
	}
	return a
}

// Discover older installations through their published console URL or config.
func discoverLocalEndpoints(ctx context.Context, dataDir string, hc *http.Client, published func(string) (string, error)) service.LocalEndpoints {
	cfg, err := openServerConfig(dataDir)
	if err != nil {
		if base, err := published(dataDir); err == nil && base != "" {
			return service.LocalEndpoints{MainURL: base, ConsoleURL: base}
		}
		return service.LocalEndpoints{MainURL: defaultBaseURL, ConsoleURL: defaultBaseURL}
	}
	main := serverBaseURL(cfg.Server)
	if base, err := published(dataDir); err == nil && base != "" {
		return service.LocalEndpoints{MainURL: main, ConsoleURL: base}
	}
	local := service.LocalEndpoints{MainURL: main, ConsoleURL: main}
	if cfg.Server.ConsolePort > 0 {
		dedicated := cfg.Server
		dedicated.Port = dedicated.ConsolePort
		base := serverBaseURL(dedicated)
		if base != main {
			// If the main console was disabled in config but answers anyway,
			// the older server fell back after failing to bind the dedicated port.
			if cfg.Server.DisableConsoleOnMainPort && consoleReachable(ctx, main, hc) {
				return local
			}
			if consoleReachable(ctx, base, hc) {
				local.ConsoleURL = base
			}
		}
	}
	return local
}

func consoleReachable(ctx context.Context, base string, hc *http.Client) bool {
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	_, err := NewStatusClient(base, hc).bootstrap(ctx)
	return err == nil
}

func (a *app) currentBaseURL() string {
	if a.overrideStatus != nil {
		return a.overrideStatus.baseURL
	}
	if a.resolveLocal != nil {
		return a.resolveLocal(context.Background()).ConsoleURL
	}
	return a.baseURL
}

func (a *app) pollStatus(ctx context.Context) (Status, error) {
	if a.overrideStatus != nil {
		return a.overrideStatus.Poll(ctx)
	}
	return a.pollLocalStatus(ctx)
}

func (a *app) pollLocalStatus(ctx context.Context) (Status, error) {
	if a.resolveLocal == nil {
		return a.status.Poll(ctx)
	}
	endpoints := a.resolveLocal(ctx)
	client := NewStatusClient(endpoints.ConsoleURL, a.status.http)
	client.mainURL = endpoints.MainURL
	return client.Poll(ctx)
}

// serverBaseURL is where the local server listens: its configured port on
// loopback, or on the bind address when the server is bound to one
// specific address (it is then unreachable over 127.0.0.1).
func serverBaseURL(srv config.Server) string {
	port := srv.Port
	if port == 0 {
		port = 32400
	}
	host := strings.Trim(strings.TrimSpace(srv.BindAddress), "[]")
	if ip := net.ParseIP(host); host == "" || host == "localhost" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// openServerConfig reads the server's config without writing anything.
// config.Open creates the directory, config.json and the credential key
// when they are missing, and rewrites an unsealed config.json, which the
// tray must never do: it would leave user-owned files in the service's
// data directory, and a rewrite racing the server's own save would put
// stale settings back.
func openServerConfig(dataDir string) (config.Config, error) {
	return config.Read(dataDir)
}

// serverExecutable locates the ether server binary relative to the tray:
// next to it (Windows/Linux install dir) or in Contents/Resources /
// ../MacOS on macOS. Falls back to "" (service package uses os.Executable,
// which is wrong for the tray — callers should prefer an explicit hit).
func serverExecutable() string {
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	name := "ether"
	if runtime.GOOS == "windows" {
		name = "ether.exe"
	}
	dir := filepath.Dir(self)
	for _, cand := range []string{
		filepath.Join(dir, name),
		filepath.Join(dir, "..", "Resources", name), // Ether.app/Contents/MacOS -> Resources
		filepath.Join(dir, "..", "MacOS", name),
	} {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			if abs, err := filepath.Abs(cand); err == nil {
				return abs
			}
			return cand
		}
	}
	if p := os.Getenv("ETHER_SERVER_BIN"); p != "" {
		return p
	}
	return ""
}

func (a *app) webUIURL() string { return a.currentBaseURL() + "/ether/" }

// openUI opens the web UI at the server's configured port and returns the
// process exit code (`ether-tray --open`, used by installer shortcuts so
// they follow the port the server actually chose).
func (a *app) openUI() int {
	if err := a.openURL(a.webUIURL()); err != nil {
		a.log.Error("ether-tray: open web UI", "url", a.webUIURL(), "err", err)
		return 1
	}
	return 0
}

func (a *app) openEther() {
	if err := a.openURL(a.webUIURL()); err != nil {
		a.log.Warn("tray: open Ether UI", "err", err)
	}
}

func (a *app) openPlex() {
	if err := a.openURL(plexWebURL); err != nil {
		a.log.Warn("tray: open Plex Web", "err", err)
	}
}

// pollOnce fetches status, tolerating an absent server (Running=false).
// The first status that names the server's release also settles whether
// the server must be restarted onto the binary this install ships.
func (a *app) pollOnce(ctx context.Context) Status {
	st, _ := a.pollStatus(ctx)
	localStatus := st
	if a.overrideStatus != nil {
		if a.resolveLocal == nil || a.svc == nil || a.staleChecked.Load() {
			return st
		}
		if _, err := updater.ParseVersion(a.trayVersion()); err != nil {
			return st
		}
		localStatus, _ = a.pollLocalStatus(ctx)
	}
	if restarted, err := a.restartStaleServer(localStatus); err != nil && a.log != nil {
		a.log.Warn("tray: restart server after upgrade", "err", err)
	} else if restarted && a.overrideStatus == nil {
		st, _ = a.pollLocalStatus(ctx)
	}
	return st
}

func (a *app) serviceAction(action string) error {
	if a.svc == nil {
		return fmt.Errorf("service control unavailable on this system")
	}
	switch action {
	case "start":
		err := a.svc.Start()
		if err != nil {
			a.recordStartFailure(err)
			return err
		}
		a.clearStartNotice()
		return nil
	case "stop":
		return a.svc.Stop()
	case "restart":
		err := a.svc.Restart()
		if err != nil {
			a.recordStartFailure(err)
			return err
		}
		a.clearStartNotice()
		return nil
	default:
		return fmt.Errorf("unknown service action %q", action)
	}
}

// statusLine renders the one-line tray status.
func statusLine(st Status) string {
	if !st.Running {
		return "Ether: not running"
	}
	line := "Ether: running"
	if st.FriendlyName != "" && st.FriendlyName != "Ether" {
		line += " (" + st.FriendlyName + ")"
	}
	if st.Version != "" && !st.VersionIsPMS {
		line += " · v" + st.Version
	}
	if st.SetupComplete != nil && !*st.SetupComplete {
		line += " · setup needed"
	}
	return line
}

// runHeadless is the no-GUI fallback (CGO-less builds): poll + log status,
// periodically check for updates. It keeps behaviour observable in CI and
// over SSH, and it's what `go run ./cmd/ether-tray` does without CGO.
func (a *app) runHeadless(ctx context.Context) error {
	a.log.Info("ether-tray running headless (no GUI in this build)", "server", a.currentBaseURL())
	st := a.pollOnce(ctx)
	a.log.Info(statusLine(st))
	if a.updates != nil {
		uctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		upd, err := a.checkUpdates(uctx)
		cancel()
		switch {
		case err != nil:
			a.log.Debug("tray: update check", "err", err)
		case upd != nil:
			a.log.Info("update available; install it from the Ether web UI", "version", upd.Version(), "url", a.updatePageURL())
		}
	}
	tk := time.NewTicker(15 * time.Second)
	defer tk.Stop()
	last := statusLine(st)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tk.C:
			st := a.pollOnce(ctx)
			if line := statusLine(st); line != last {
				a.log.Info(line)
				last = line
			}
		}
	}
}
