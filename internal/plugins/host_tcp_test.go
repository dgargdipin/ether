package plugins

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

func TestTCPDestinationApproval(t *testing.T) {
	if operatorTCPApproved([]string{"directory.example.com"}, "directory.example.com:636") {
		t.Fatal("a host without a port must not grant TCP")
	}
	if operatorTCPApproved([]string{"directory.example.com:389"}, "directory.example.com:636") {
		t.Fatal("a grant covered a different port")
	}

	access := tcpAccess{operatorHosts: []string{"192.168.1.20:636", "127.0.0.1:636", "[fd00:ec2::254]:636"}}
	cases := []struct {
		address, resolved string
		allowed           bool
	}{
		{"directory.example.com:636", "192.168.1.20", true},
		{"directory.example.com:389", "192.168.1.20", false},
		{"directory.example.com:636", "127.0.0.1", false},
		{"directory.home.arpa:636", "169.254.169.254", false},
		{"directory.home.arpa:636", "fd00:ec2::254", false},
		{"169.254.169.254:636", "169.254.169.254", false},
		{"[fd00:ec2::254]:636", "fd00:ec2::254", true},
		{"127.0.0.1:636", "127.0.0.1", true},
		{"127.0.0.1:389", "127.0.0.1", false},
	}
	for _, tc := range cases {
		if got := access.allowsIP(tc.address, netip.MustParseAddr(tc.resolved)); got != tc.allowed {
			t.Errorf("allowsIP(%q, %q) = %t, want %t", tc.address, tc.resolved, got, tc.allowed)
		}
	}
}

func TestTCPPermissionRequiresConsentAndExplicitInsecureSetting(t *testing.T) {
	old := &TCPPermission{Destinations: []string{"directory.example.com:389"}}
	new := &TCPPermission{Destinations: []string{"directory.example.com:636"}, InsecureSetting: "insecure"}
	if !tcpPermissionIncreased(old, new) {
		t.Fatal("new destination and TLS setting did not require consent")
	}
	defaultOn := json.RawMessage(`{"fields":[{"key":"insecure","kind":"bool","default":true}]}`)
	if validateTCPSettings(new, defaultOn) == nil {
		t.Fatal("a default-on insecure setting was accepted")
	}
	defaultOff := json.RawMessage(`{"fields":[{"key":"insecure","kind":"bool","default":false}]}`)
	if err := validateTCPSettings(new, defaultOff); err != nil {
		t.Fatalf("a default-off insecure setting was rejected: %v", err)
	}
}

func TestTCPManifestRequiresPublicServerNames(t *testing.T) {
	for _, address := range []string{
		"directory:636", "directory.local:636", "directory.lan:636",
		"directory.home.arpa:636", "directory.tailnet.ts.net:636",
		"10.0.0.1:636", "100.64.0.1:636", "[fd00::1]:636", "8.8.8.8:636",
	} {
		p := Permissions{TCP: &TCPPermission{Destinations: []string{address}}}
		var fields []string
		validatePermissions(p, func(field, _ string) { fields = append(fields, field) })
		if !slices.Contains(fields, "ether.permissions.tcp.destinations") {
			t.Errorf("accepted a destination that needs owner entry: %s", address)
		}
	}
	for _, address := range []string{"directory.example.com:636", OperatorNetworkEntry} {
		p := Permissions{TCP: &TCPPermission{Destinations: []string{address}}}
		validatePermissions(p, func(field, message string) {
			t.Errorf("%s was rejected: %s %s", address, field, message)
		})
	}
}

func TestTCPNonPublicResolutionRequiresExactOwnerGrant(t *testing.T) {
	for _, raw := range []string{"10.0.0.2", "100.64.0.2", "fd00::2"} {
		ip := netip.MustParseAddr(raw)
		address := net.JoinHostPort(raw, "636")
		access := tcpAccess{operatorHosts: []string{"directory.home.arpa:636", net.JoinHostPort(raw, "389")}}
		if access.allowsIP("directory.home.arpa:636", ip) || access.allowsIP(address, ip) {
			t.Errorf("%s was allowed without the matching IP and port", address)
		}
		access.operatorHosts = append(access.operatorHosts, address)
		if !access.allowsIP("directory.home.arpa:636", ip) || !access.allowsIP(address, ip) {
			t.Errorf("matching owner grant did not cover %s", address)
		}
	}
	if !(tcpAccess{}).allowsIP("directory.example.com:636", netip.MustParseAddr("8.8.8.8")) {
		t.Fatal("public resolution should not require an IP grant")
	}
}

func TestTCPNonPublicDialSkipsProxySelection(t *testing.T) {
	t.Setenv("ETHER_OPERATOR_PROXY", "invalid")
	ctx, cancel := context.WithCancel(egress.WithOperatorCredential(context.Background()))
	cancel()
	for _, raw := range []string{"10.0.0.2", "100.64.0.2", "fd00::2", "169.254.169.254", "168.63.129.16"} {
		ip := netip.MustParseAddr(raw)
		_, err := dialPinnedTCP(ctx, "directory.example.com:636", ip)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("direct dial for %s returned %v, want canceled dial", raw, err)
		}
	}
	_, err := dialPinnedTCP(ctx, "directory.example.com:636", netip.MustParseAddr("8.8.8.8"))
	if err == nil || err.Error() != "invalid ETHER_OPERATOR_PROXY" {
		t.Errorf("public target skipped proxy selection: %v", err)
	}
}

func TestTCPTrustRebindingRequiresConsentAndClearsValues(t *testing.T) {
	old, next := baseManifest(), baseManifest()
	old.Ether.Permissions.TCP = &TCPPermission{
		Destinations: []string{OperatorNetworkEntry}, CASetting: "oldCA", InsecureSetting: "oldToggle",
	}
	next.Ether.Permissions.TCP = &TCPPermission{
		Destinations: []string{OperatorNetworkEntry}, CASetting: "newCA", InsecureSetting: "newToggle",
	}
	lines, _, _ := PermissionSheet(next)
	for _, want := range []string{
		"May reach your network when you enter a server IP address and port",
		"Can use a certificate you provide in newCA",
		"Can skip checking a server’s identity if you turn on newToggle",
	} {
		if !slices.Contains(lines, want) || !slices.Contains(PermissionDiff(old, next), want) {
			t.Errorf("consent did not disclose %q", want)
		}
	}
	row := settingsRow{
		Settings: map[string]any{"newCA": "previous value", "newToggle": true, "keep": true},
		Secrets:  map[string]string{"newCA": "previous secret", "keep": "saved secret"},
	}
	resetReboundTCPSettings(row, old, next)
	if len(row.Settings) != 1 || row.Settings["keep"] != true || len(row.Secrets) != 1 || row.Secrets["keep"] != "saved secret" {
		t.Fatalf("rebinding retained stale trust settings or lost unrelated settings: %+v", row)
	}
	row.Settings["newToggle"] = true
	resetReboundTCPSettings(row, next, next)
	if row.Settings["newToggle"] != true {
		t.Fatal("unchanged binding lost the owner's setting")
	}

	for _, schema := range []string{
		`{"fields":[{"key":"ca","kind":"textarea","default":"certificate"}]}`,
		`{"fields":[{"key":"ca","kind":"textarea","default":"certificate"}],"properties":{"ca":{"type":"string"}}}`,
	} {
		if validateTCPSettings(&TCPPermission{CASetting: "ca"}, json.RawMessage(schema)) == nil {
			t.Fatal("CA with a schema default was accepted")
		}
	}
	if err := validateTCPSettings(&TCPPermission{CASetting: "ca"}, json.RawMessage(`{"fields":[{"key":"ca","kind":"textarea"}]}`)); err != nil {
		t.Fatalf("owner-entered certificate setting was rejected: %v", err)
	}
}

func TestTCPFailedStartTLSDropsHandle(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	rec := env.installHello(t, "1.0.0")
	rec.Manifest.Ether.Permissions.TCP = &TCPPermission{Destinations: []string{"directory.example.com:636"}}
	raw, err := json.Marshal(rec.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	rec.ManifestRaw = raw
	if err := env.m.store.upsert(ctx, rec); err != nil {
		t.Fatal(err)
	}

	conn, peer := net.Pipe()
	_ = peer.Close()
	defer conn.Close()
	callCtx, cancel := context.WithCancel(ctx)
	scope := &tcpScope{ctx: callCtx, cancel: cancel, sockets: map[int]*tcpSocket{1: {
		conn: conn, close: func() { _ = conn.Close() }, tlsConfig: &tls.Config{ServerName: "directory.example.com"},
		address: "directory.example.com:636", ip: netip.MustParseAddr("8.8.8.8"),
	}}}
	defer scope.closeAll()
	h := &host{m: env.m, plugin: rec.ID}
	_, err = h.callTCP(callCtx, scope, "tcp.startTLS", []json.RawMessage{json.RawMessage("1")})
	if !errors.Is(err, errTCPConnection) || len(scope.sockets) != 0 {
		t.Fatalf("failed TLS handshake left a usable handle: err=%v handles=%d", err, len(scope.sockets))
	}
}

func TestHostedRuntimeCloseDrainsTCPScopes(t *testing.T) {
	r := newHostedRuntime(&wasm.Plugin{}, true)
	ctx, cancel := context.WithCancel(context.Background())
	closed := false
	scope := &tcpScope{ctx: ctx, cancel: cancel, sockets: map[int]*tcpSocket{
		1: {close: func() { closed = true }},
	}}
	r.scopes = map[*tcpScope]struct{}{scope: {}}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if !closed || len(scope.sockets) != 0 || ctx.Err() == nil {
		t.Fatal("runtime closed before canceling the scope and draining its sockets")
	}
}

func TestTCPPluginBudgetsShareLimitsAcrossCalls(t *testing.T) {
	m := &Manager{}
	h := &host{m: m, plugin: "first"}
	ctx := context.Background()
	for i := 0; i < maxPluginTCPDials; i++ {
		release, ok := h.reserveTCPSocket(ctx)
		if !ok {
			t.Fatalf("dial %d rejected before the rolling limit", i)
		}
		release()
	}
	if release, ok := h.reserveTCPSocket(ctx); ok {
		release()
		t.Fatal("closing sockets should not reset the dial limit")
	}
	_, settle := h.reserveTCPBytes(ctx, maxPluginTCPBytes, maxPluginTCPBytes)
	if settle == nil {
		t.Fatal("initial byte reservation was denied")
	}
	if _, extra := h.reserveTCPBytes(ctx, 1, 1); extra != nil {
		extra(0)
		t.Fatal("in-flight capacity was not included in the limit")
	}
	settle(maxPluginTCPBytes - 1)
	if size, last := h.reserveTCPBytes(ctx, maxTCPChunk, 1); last == nil || size != 1 {
		t.Fatalf("read reservation was not clamped to the remaining byte: %d", size)
	} else {
		last(1)
	}
	other := &host{m: m, plugin: "second"}
	if release, ok := other.reserveTCPSocket(ctx); !ok {
		t.Fatal("dial limit leaked across plugins")
	} else {
		release()
	}
	if _, available := other.reserveTCPBytes(ctx, 1, 1); available == nil {
		t.Fatal("byte limit leaked across plugins")
	} else {
		available(1)
	}

	b := &tcpBudget{}
	b.bucket(20).bytes = 1024
	b.bucket(20).dials = 3
	if dials, bytes := b.usage(80); dials != 3 || bytes != 1024 {
		t.Fatalf("usage expired before its entire second left the window: %d dials, %d bytes", dials, bytes)
	}
	if dials, bytes := b.usage(81); dials != 0 || bytes != 0 {
		t.Fatalf("usage did not roll off: %d dials, %d bytes", dials, bytes)
	}
}

func TestTCPStateChangesCloseActiveScopes(t *testing.T) {
	for _, action := range []string{"disable", "revoke", "shadow", "reconcile shadow", "remove"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			env := newTestEnv(t)
			rec := env.installHello(t, "1.0.0")
			r := newHostedRuntime(&wasm.Plugin{}, true)
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			closed := false
			r.scopes = map[*tcpScope]struct{}{{
				ctx: callCtx, cancel: cancel,
				sockets: map[int]*tcpSocket{1: {close: func() { closed = true }}},
			}: {}}
			env.m.mu.Lock()
			env.m.runtimes[rec.ID] = r
			env.m.tcpBudgetLocked(rec.ID)
			env.m.mu.Unlock()

			var err error
			switch action {
			case "disable":
				err = env.m.SetEnabled(ctx, rec.ID, false)
			case "revoke":
				_, err = env.m.Revoke(ctx, rec.ID, "revoked")
			case "shadow":
				err = env.m.SetShadow(ctx, rec.ID, true)
			case "reconcile shadow":
				rec.Shadow = true
				env.m.applyInstalledOwner(ctx, rec, false, nil)
			case "remove":
				env.m.removeInstalledOwner(ctx, rec.ID)
				env.m.mu.Lock()
				_, hasBudget := env.m.tcpBudgets[rec.ID]
				env.m.mu.Unlock()
				if hasBudget {
					t.Fatal("removed plugin retained its TCP budget")
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if !closed || callCtx.Err() == nil {
				t.Fatal("state change returned before closing active TCP sockets")
			}
		})
	}
}
