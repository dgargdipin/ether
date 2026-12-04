package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestOutboundProblems(t *testing.T) {
	ok := Outbound{Enabled: true, Preset: "gluetun", URL: "http://gluetun:8888", Username: "ether", Password: "secret word", Indexers: true}
	if p := ok.Problems(); len(p) != 0 {
		t.Fatalf("valid proxy: %+v", p)
	}
	cases := []struct {
		name  string
		o     Outbound
		field string
	}{
		{"missing", Outbound{Enabled: true}, "outbound.url"},
		{"no port", Outbound{Enabled: true, URL: "http://gluetun"}, "outbound.url"},
		{"userinfo", Outbound{Enabled: true, URL: "http://user:pass@gluetun:8888"}, "outbound.url"},
		{"query", Outbound{Enabled: true, URL: "socks5://gluetun:1080?x=1"}, "outbound.url"},
		{"path", Outbound{Enabled: true, URL: "http://gluetun:8888/proxy"}, "outbound.url"},
		{"scheme", Outbound{Enabled: true, URL: "ftp://gluetun:21"}, "outbound.url"},
		{"preset", Outbound{Enabled: true, Preset: "wireguard", URL: "http://gluetun:8888"}, "outbound.preset"},
		{"user space", Outbound{Enabled: true, URL: "http://gluetun:8888", Username: "bad name"}, "outbound.username"},
		{"bypass", Outbound{URL: "http://gluetun:8888", Bypass: []string{"not a host"}}, "outbound.bypass"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probs := tc.o.Problems()
			if len(probs) == 0 || probs[0].Field != tc.field {
				t.Fatalf("problems %+v, want field %s", probs, tc.field)
			}
			for _, p := range probs {
				if strings.Contains(p.Message, "gluetun") || strings.Contains(p.Message, "secret") || strings.Contains(p.Message, "user:pass") {
					t.Fatalf("message leaked input: %q", p.Message)
				}
			}
		})
	}
	off := Outbound{}
	if p := off.Problems(); len(p) != 0 {
		t.Fatalf("disabled blank proxy: %+v", p)
	}
}

func TestEnvOutboundLocks(t *testing.T) {
	for _, name := range []string{OutboundProxyEnv, OutboundProxyFileEnv, OutboundProxyRoutesEnv} {
		t.Setenv(name, "")
	}
	if got, err := EnvOutboundLocks(); err != nil || got != nil {
		t.Fatalf("unset = %#v, %v", got, err)
	}

	t.Setenv(OutboundProxyEnv, "socks5://warp:secret@127.0.0.1:1080")
	t.Setenv(OutboundProxyRoutesEnv, "plextv, metadata,")
	got, err := EnvOutboundLocks()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"outbound.enabled": true, "outbound.preset": "custom", "outbound.url": "socks5://127.0.0.1:1080",
		"outbound.username": "warp", "outbound.password": "secret", "outbound.plextv": true,
		"outbound.metadata": true, "outbound.indexers": false, "outbound.stremio": false,
		"outbound.liveTV": false, "outbound.debrid": false, "outbound.usenet": false, "outbound.extras": false,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("locks = %#v, want %#v", got, want)
	}

	t.Setenv(OutboundProxyEnv, "")
	secretFile := filepath.Join(t.TempDir(), "proxy")
	if err := os.WriteFile(secretFile, []byte("http://file-user:file-pass@proxy.example:3128\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(OutboundProxyFileEnv, secretFile)
	got, err = EnvOutboundLocks()
	if err != nil || got["outbound.url"] != "http://proxy.example:3128" || got["outbound.username"] != "file-user" || got["outbound.password"] != "file-pass" {
		t.Fatalf("file locks = %#v, %v", got, err)
	}
	t.Setenv(OutboundProxyEnv, "http://direct.example:8080")
	got, err = EnvOutboundLocks()
	if err != nil || got["outbound.url"] != "http://direct.example:8080" || got["outbound.username"] != "" {
		t.Fatalf("direct precedence = %#v, %v", got, err)
	}
}

func TestEnvOutboundLocksNamesInvalidFile(t *testing.T) {
	t.Setenv(OutboundProxyEnv, "")
	t.Setenv(OutboundProxyRoutesEnv, "")
	secretFile := filepath.Join(t.TempDir(), "proxy")
	if err := os.WriteFile(secretFile, []byte("not a proxy"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(OutboundProxyFileEnv, secretFile)
	_, err := EnvOutboundLocks()
	if err == nil || !strings.Contains(err.Error(), OutboundProxyFileEnv) {
		t.Fatalf("error = %v, want %s", err, OutboundProxyFileEnv)
	}
}

func TestEnvOutboundLocksRejectInvalid(t *testing.T) {
	for _, tc := range []struct{ proxy, routes string }{
		{proxy: "https://proxy.example"},
		{proxy: "ftp://proxy.example:21"},
		{proxy: "http://proxy.example:3128/path"},
		{proxy: "http://proxy.example:3128", routes: "plextv,unknown"},
	} {
		t.Run(tc.proxy+tc.routes, func(t *testing.T) {
			t.Setenv(OutboundProxyEnv, tc.proxy)
			t.Setenv(OutboundProxyFileEnv, "")
			t.Setenv(OutboundProxyRoutesEnv, tc.routes)
			if _, err := EnvOutboundLocks(); err == nil {
				t.Fatal("invalid environment accepted")
			}
		})
	}
}

func TestOutboundProxyURLStripsUserinfo(t *testing.T) {
	u, err := (Outbound{URL: "https://proxy.example:8443/"}).ProxyURL()
	if err != nil {
		t.Fatal(err)
	}
	if u.String() != "https://proxy.example:8443" {
		t.Fatalf("url %s", u)
	}
}

func TestOutboundRuleEnvironment(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rules")
	if err := os.WriteFile(file, []byte(".example.com=socks5://file-user:file-password@broker:1080\nlocal.test=direct,other.test=https://proxy:443\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(OutboundProxyRulesFileEnv, file)
	t.Setenv(OutboundProxyRulesEnv, "")
	locks, err := EnvOutboundLocks()
	if err != nil || locks["outbound.rules..example.com"] != "socks5://file-user:file-password@broker:1080" ||
		locks["outbound.rules.local.test"] != "direct" || locks["outbound.rules.other.test"] != "https://proxy:443" {
		t.Fatalf("file rules not loaded: %v", err)
	}
	t.Setenv(OutboundProxyRulesEnv, "EXAMPLE.COM.=direct")
	locks, err = EnvOutboundLocks()
	if err != nil || len(locks) != 1 || locks["outbound.rules.example.com"] != "direct" {
		t.Fatalf("direct environment rules did not supersede file: %v", err)
	}

	for _, entry := range []string{
		"example.com=http://secret-user:secret-password@bad",
		"http://secret-user:secret-password@bad",
		"*.example.com=http://secret-user:secret-password@broker:8888",
		"example.com=http://secret-user:secret-password@broker:8888/path",
		"example.com:80=direct",
		"example.com=direct,EXAMPLE.COM=direct",
	} {
		t.Setenv(OutboundProxyRulesEnv, entry)
		if err := ValidateOperatorPolicy(); err == nil || strings.Contains(err.Error(), "secret-") ||
			!strings.Contains(err.Error(), OutboundProxyRulesEnv+" entry ") {
			t.Fatalf("invalid entry error = %v", err)
		}
	}
}
