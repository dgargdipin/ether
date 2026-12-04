package operatorpolicy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNoPolicyFileAllowsDiscMenus(t *testing.T) {
	old, had := os.LookupEnv(FileEnv)
	if err := os.Unsetenv(FileEnv); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(FileEnv, old)
		} else {
			_ = os.Unsetenv(FileEnv)
		}
	})
	t.Setenv(DisableEnv, "")
	p, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !p.Allows(DiscMenus) || !p.Allows(DiscMenusJava) {
		t.Fatal("missing policy file disabled disc menus")
	}
}

func TestOperatorPolicyCombinesFileAndEnvironment(t *testing.T) {
	file := filepath.Join(t.TempDir(), "policy.json")
	raw := `{"require":["console.require-proxy-key"],"disable":["updates"],"setup":{"presets":["torrentio"]},"debridKinds":["torbox","premiumize"]}`
	if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(FileEnv, file)
	t.Setenv(DisableEnv, " downloads , frontend:xtream")
	t.Setenv(DebridKindsEnv, "premiumize, realdebrid")
	t.Setenv(SetupPresetsEnv, "")
	p, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !p.ConsoleProxyKeyRequired() || !p.Capabilities()[ConsoleRequireProxyKey] {
		t.Fatal("file requirement did not take effect")
	}
	if p.Allows(Updates) || p.Allows(Downloads) || p.Allows("frontend:xtream") || !p.Allows(Marketplace) {
		t.Fatal("file and environment disables did not combine")
	}
	if p.AllowsDebridKind("torbox") || p.AllowsDebridKind("realdebrid") || !p.AllowsDebridKind("premiumize") || p.AllowsSetupPreset("torrentio") {
		t.Fatal("file and environment allowlists did not intersect")
	}
	t.Setenv(DisableEnv, "video-encode,plugins.code,livetv,disc-menus,disc-menus.java")
	p, _, err = Load()
	if err != nil || p.Allows(VideoEncode) || p.Allows(PluginCode) || p.Allows(LiveTV) || p.Allows(DiscMenus) || p.Allows(DiscMenusJava) {
		t.Fatalf("deep capabilities not enforced: %v, %v", p.Capabilities(), err)
	}
}

func TestOperatorPolicyDisablesM3UIndependently(t *testing.T) {
	t.Setenv(DisableEnv, "frontend:m3u")
	p, _, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if p.Allows("frontend:m3u") || !p.Allows("frontend:xtream") || !p.Allows(LiveTV) {
		t.Fatalf("unexpected frontend policy: %v", p.Capabilities())
	}
}
