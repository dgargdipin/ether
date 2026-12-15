package main

import (
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Autostart manages "launch the tray at login":
//   - macOS:   ~/Library/LaunchAgents/io.github.braedonsaunders.ether-tray.plist
//   - Linux:   ~/.config/autostart/ether-tray.desktop
//   - Windows: HKCU\...\Run registry value "EtherTray" (via reg.exe)
type Autostart struct {
	GOOS     string
	HomeDir  string
	ExecPath string
	// Run executes a command (Windows registry path). Injectable for tests.
	Run func(name string, args ...string) error
	// QueryRunValue reports the Windows Run value contents, if any.
	QueryRunValue func() (string, bool)
}

// DefaultAutostart builds an Autostart for this process.
func DefaultAutostart() *Autostart {
	exe, _ := os.Executable()
	home, _ := os.UserHomeDir()
	return &Autostart{
		GOOS: runtime.GOOS, HomeDir: home, ExecPath: exe,
		Run: func(name string, args ...string) error { return exec.Command(name, args...).Run() },
		QueryRunValue: func() (string, bool) {
			out, err := exec.Command("reg", "query", windowsRunKey, "/v", "EtherTray").Output()
			if err != nil {
				return "", false
			}
			for _, line := range strings.Split(string(out), "\n") {
				name, command, found := strings.Cut(line, "REG_SZ")
				if found && strings.EqualFold(strings.TrimSpace(name), "EtherTray") {
					return strings.TrimSpace(command), true
				}
			}
			return "", false
		},
	}
}

const windowsRunKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`

// launchAgentPath / desktopPath are the per-user autostart files.
func (a *Autostart) launchAgentPath() string {
	return filepath.Join(a.HomeDir, "Library", "LaunchAgents", "io.github.braedonsaunders.ether-tray.plist")
}

func (a *Autostart) desktopPath() string {
	return filepath.Join(a.HomeDir, ".config", "autostart", "ether-tray.desktop")
}

// LaunchAgentPlist renders the macOS login-item plist for the tray.
func (a *Autostart) LaunchAgentPlist() string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>io.github.braedonsaunders.ether-tray</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<false/>
	<key>ProcessType</key>
	<string>Interactive</string>
</dict>
</plist>
`, xmlEscape(a.ExecPath))
}

// DesktopEntry renders the XDG autostart entry.
func (a *Autostart) DesktopEntry() string {
	return fmt.Sprintf("[Desktop Entry]\nType=Application\nName=Ether\nComment=Ether media server tray\nExec=%s\nIcon=ether\nTerminal=false\nX-GNOME-Autostart-enabled=true\n", desktopExecArg(a.ExecPath))
}

// desktopExecArg renders one argument of a desktop entry's Exec key per the
// XDG Desktop Entry spec: an argument holding a reserved character (a
// space, quote, backslash, ...) is double-quoted with ", `, $ and \
// backslash-escaped inside the quotes; the key file's own string escaping
// then doubles every backslash; a literal % becomes %%.
func desktopExecArg(s string) string {
	if strings.ContainsAny(s, " \t\n\"'\\><~|&;$*?#()`") {
		s = `"` + strings.NewReplacer(`"`, `\"`, "`", "\\`", `$`, `\$`, `\`, `\\`).Replace(s) + `"`
		s = strings.ReplaceAll(s, `\`, `\\`)
	}
	return strings.ReplaceAll(s, "%", "%%")
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	return r.Replace(s)
}

// Enabled reports whether the login entry points at this copy. An old
// entry is unchecked so turning the option on replaces it.
func (a *Autostart) Enabled() bool {
	if !a.stableExecutable() {
		return false
	}
	switch a.GOOS {
	case "darwin":
		return launchAgentExecutable(a.launchAgentPath()) == a.ExecPath
	case "linux":
		data, err := os.ReadFile(a.desktopPath())
		if err != nil {
			return false
		}
		want := "Exec=" + desktopExecArg(a.ExecPath)
		inEntry := false
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") {
				inEntry = line == "[Desktop Entry]"
			}
			if inEntry && strings.HasPrefix(line, "Exec=") {
				return line == want
			}
		}
	case "windows":
		if a.QueryRunValue != nil {
			command, ok := a.QueryRunValue()
			return ok && (strings.EqualFold(command, a.ExecPath) || strings.EqualFold(command, `"`+a.ExecPath+`"`))
		}
	}
	return false
}

func launchAgentExecutable(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	d := xml.NewDecoder(f)
	for {
		token, err := d.Token()
		if err != nil {
			return ""
		}
		key, ok := token.(xml.StartElement)
		if !ok || key.Name.Local != "key" {
			continue
		}
		var name string
		if err := d.DecodeElement(&name, &key); err != nil {
			return ""
		}
		if name != "ProgramArguments" {
			continue
		}
		var args struct {
			XMLName xml.Name `xml:"array"`
			Values  []string `xml:"string"`
		}
		if err := d.Decode(&args); err != nil || len(args.Values) == 0 {
			return ""
		}
		return args.Values[0]
	}
}

func (a *Autostart) stableExecutable() bool {
	return a.ExecPath != "" && (a.GOOS != "darwin" || !appTranslocated(a.ExecPath))
}

// Enable installs launch-at-login.
func (a *Autostart) Enable() error {
	if !a.stableExecutable() {
		return fmt.Errorf("autostart: open Ether from its installed location to launch it at login")
	}
	switch a.GOOS {
	case "darwin":
		return writeFile(a.launchAgentPath(), a.LaunchAgentPlist())
	case "linux":
		return writeFile(a.desktopPath(), a.DesktopEntry())
	case "windows":
		if a.Run == nil {
			return fmt.Errorf("autostart: no command runner")
		}
		return a.Run("reg", "add", windowsRunKey, "/v", "EtherTray", "/t", "REG_SZ",
			"/d", `"`+a.ExecPath+`"`, "/f")
	default:
		return fmt.Errorf("autostart: unsupported OS %q", a.GOOS)
	}
}

// Disable removes launch-at-login. Missing entries are not an error.
func (a *Autostart) Disable() error {
	switch a.GOOS {
	case "darwin":
		return removeIfExists(a.launchAgentPath())
	case "linux":
		return removeIfExists(a.desktopPath())
	case "windows":
		if a.Run == nil {
			return fmt.Errorf("autostart: no command runner")
		}
		return a.Run("reg", "delete", windowsRunKey, "/v", "EtherTray", "/f")
	default:
		return fmt.Errorf("autostart: unsupported OS %q", a.GOOS)
	}
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func removeIfExists(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// openCommand picks the platform browser-opener. Pure for tests.
func openCommand(goos, url string) (string, []string) {
	switch goos {
	case "darwin":
		return "open", []string{url}
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", url}
	default:
		return "xdg-open", []string{url}
	}
}

// OpenBrowser opens url in the default browser.
func OpenBrowser(url string) error {
	name, args := openCommand(runtime.GOOS, url)
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }() // reap: no zombie per click
	return nil
}
