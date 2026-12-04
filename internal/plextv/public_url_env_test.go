package plextv

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestReclaimWithHTTPSPublicURLUsesExchangedServerToken(t *testing.T) {
	t.Setenv(config.PublicURLEnv, "https://ether.example.test")
	const oldToken, ownerToken, newToken = "old-server-token", "account-token", "server-token-42"
	f := newFakePlexTV(t, testMachineID)
	f.addUser(oldToken, owner())
	f.addUser(ownerToken, owner())
	f.deviceOwner = 42
	f.accessXML = `<tokens><token token="client-token" userID="42" owned="1" /></tokens>`
	f.usersXML = `<MediaContainer/>`

	// Record the credential and identity on each request that removes,
	// claims, publishes, or reads this server.
	type request struct {
		endpoint, headerToken, queryToken string
	}
	want := []request{
		{"GET /devices.xml", oldToken, ""},
		{"DELETE /devices/1822812611.xml", oldToken, ""},
		{"GET /api/claim/token.json", ownerToken, ""},
		{"POST /api/claim/exchange", "", ""},
		{"PUT /devices/" + testMachineID, newToken, ""},
		{"POST /servers.xml", "", newToken},
		{"GET /api/v2/resources", newToken, ""},
		{"GET /api/v2/server/access_tokens", newToken, newToken},
	}
	cfg := testConfig()
	cfg.Plex.Claimed, cfg.Plex.Token, cfg.Plex.OwnerPlexID = true, oldToken, 42
	identity := ServerIdentity(cfg, "")
	var mu sync.Mutex
	var got []request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		endpoint := req.Method + " " + req.URL.Path
		for _, expected := range want {
			if endpoint != expected.endpoint {
				continue
			}
			for header, value := range map[string]string{
				"X-Plex-Client-Identifier": identity.ClientIdentifier,
				"X-Plex-Product":           ServerProduct,
				"X-Plex-Version":           identity.Version,
				"X-Plex-Provides":          "server",
				"X-Plex-Device-Name":       identity.DeviceName,
			} {
				if actual := req.Header.Get(header); actual != value {
					t.Errorf("%s %s = %q, want %q", endpoint, header, actual, value)
				}
			}
			mu.Lock()
			got = append(got, request{endpoint, req.Header.Get("X-Plex-Token"), req.URL.Query().Get("auth_token")})
			mu.Unlock()
			break
		}
		f.handle(w, req)
	}))
	t.Cleanup(srv.Close)
	client, err := New(Options{BaseURL: srv.URL, Identity: identity, RetryBackoff: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	store := &memConfig{cfg: cfg}
	r, err := NewRegistrar(RegistrarOptions{Config: store, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := r.Unclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Claim(ctx, ownerToken); err != nil {
		t.Fatal(err)
	}
	if err := r.PublishNow(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.SyncFriendsNow(ctx); err != nil {
		t.Fatal(err)
	}
	if st := r.Status(); !st.Listed || st.RegisterError != "" || !slices.Equal(st.PublishedURIs, []string{"https://ether.example.test"}) {
		t.Fatalf("unexpected registration: listed=%t registration error=%q URIs=%v", st.Listed, st.RegisterError, st.PublishedURIs)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("registration sequence:\n got %+v\nwant %+v", got, want)
	}
}

type countingWAN struct {
	mu      sync.Mutex
	detects int
}

func (w *countingWAN) Detect(ctx context.Context) (net.IP, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.detects++
	return net.ParseIP("203.0.113.7"), nil
}

func (w *countingWAN) calls() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.detects
}

// With ETHER_PUBLIC_URL set to an https proxy address, the registrar
// publishes only that URL: no LAN/pod enumeration, no WAN probing, no
// UPnP mapping and no plex.direct certificate request, whatever the
// saved Plex address settings say.
func TestRegistrarEnvPublicURLPublishesOnlyProxyAddress(t *testing.T) {
	t.Setenv(config.PublicURLEnv, "https://alice.example.com:443")
	f := newFakePlexTV(t, testMachineID)
	f.addUser("server-token-42", owner())
	f.addUser("account-token", owner())
	cfg := testConfig()
	cfg.Plex.Token = "server-token-42"
	cfg.Plex.Claimed = true
	cfg.Plex.RemoteAccess = true
	cfg.Plex.UseUPnP = true
	cfg.Plex.PublicHost = "home.example.com"
	cfg.Plex.PublicPort = 32401
	cfg.Plex.CustomURLs = []string{"https://saved.example.com:8443"}
	cfg.Plex.SecureConnections = "disabled"
	store := &memConfig{cfg: cfg}

	wan := &countingWAN{}
	mapper := &fakeMapper{}
	var lanMu sync.Mutex
	lanCalls := 0
	certs, err := NewCertManager(CertManagerOptions{
		Dir:     t.TempDir(),
		Client:  newServerClient(t, f),
		Request: CertRequest{PollInterval: time.Millisecond, Timeout: time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(certs.Close)
	r, err := NewRegistrar(RegistrarOptions{
		Config: store,
		Client: newServerClient(t, f),
		WAN:    wan,
		Mapper: mapper,
		Certs:  certs,
		LAN: func() ([]net.IP, error) {
			lanMu.Lock()
			defer lanMu.Unlock()
			lanCalls++
			return []net.IP{net.ParseIP("192.168.1.5"), net.ParseIP("10.42.0.17")}, nil
		},
		PeerURIs: func() []string { return []string{"http://192.168.1.9:32400"} },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r.runDue(ctx)
	if _, err := r.Claim(ctx, "account-token"); err != nil {
		t.Fatal(err)
	}
	r.runDue(ctx)
	if err := r.RenewCertificate(ctx, true); err != nil {
		t.Fatal(err)
	}

	st := r.Status()
	if got := strings.Join(st.PublishedURIs, ","); got != "https://alice.example.com:443" {
		t.Fatalf("published URIs = %q, want only the public URL", got)
	}
	if len(st.Connections) != 1 || st.Connections[0].URI != "https://alice.example.com:443" || !st.Connections[0].Custom {
		t.Fatalf("connections = %+v", st.Connections)
	}
	if st.RemoteAccess {
		t.Fatal("status should report remote access off (effective)")
	}
	lanMu.Lock()
	if lanCalls != 0 {
		t.Fatalf("LAN enumeration ran %d times", lanCalls)
	}
	lanMu.Unlock()
	if wan.calls() != 0 {
		t.Fatalf("WAN probing ran %d times", wan.calls())
	}
	if mapper.ensures != 0 {
		t.Fatalf("port mapping attempted %d times", mapper.ensures)
	}
	if len(st.LANAddresses) != 0 || st.PublicIP != "" {
		t.Fatalf("addresses leaked into status: lan=%v wan=%q", st.LANAddresses, st.PublicIP)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.csrUploads != 0 {
		t.Fatalf("certificate CSR uploads = %d", f.csrUploads)
	}
	for _, req := range f.requests {
		if strings.Contains(req, "certificate") {
			t.Fatalf("certificate request made: %s", req)
		}
	}
	if f.connectivity != 0 {
		t.Fatalf("connectivity reports = %d", f.connectivity)
	}
	if got := strings.Join(f.published, ","); !strings.Contains(got, "alice.example.com") || strings.Contains(got, "192.168") || strings.Contains(got, "10.42") || strings.Contains(got, "saved.example.com") {
		t.Fatalf("plex.tv published payload = %q", got)
	}
	if len(f.registered) == 0 {
		t.Fatal("servers.xml registration not sent")
	}
	body := f.registered[len(f.registered)-1]
	if strings.Contains(body, "192.168") || strings.Contains(body, "10.42") || strings.Contains(body, "203.0.113") {
		t.Fatalf("servers.xml carries a LAN/WAN address: %s", body)
	}
	if !strings.Contains(body, `port="443"`) {
		t.Fatalf("servers.xml should carry the public URL port 443: %s", body)
	}
}

// An http public URL publishes only itself too, but does not skip the
// plex.direct certificate (only https does).
func TestRegistrarEnvPublicURLHTTPOnly(t *testing.T) {
	t.Setenv(config.PublicURLEnv, "http://alice.example.com:8080")
	f := newFakePlexTV(t, testMachineID)
	f.addUser("server-token-42", owner())
	cfg := testConfig()
	cfg.Plex.Token = "server-token-42"
	cfg.Plex.Claimed = true
	cfg.Plex.RemoteAccess = true
	cfg.Plex.UseUPnP = true
	r, err := NewRegistrar(RegistrarOptions{
		Config: &memConfig{cfg: cfg},
		Client: newServerClient(t, f),
		WAN:    &countingWAN{},
		Mapper: &fakeMapper{},
		LAN:    func() ([]net.IP, error) { return []net.IP{net.ParseIP("192.168.1.5")}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.PublishNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.Status().PublishedURIs, ","); got != "http://alice.example.com:8080" {
		t.Fatalf("published URIs = %q", got)
	}
	if cfg.Plex.SkipPlexDirectCert() {
		t.Fatal("http public URL must not skip the plex.direct certificate")
	}
}

// A set-but-invalid ETHER_PUBLIC_URL publishes nothing instead of
// falling back to the saved LAN/WAN addresses.
func TestRegistrarEnvPublicURLInvalidPublishesNothing(t *testing.T) {
	t.Setenv(config.PublicURLEnv, "not a url")
	f := newFakePlexTV(t, testMachineID)
	f.addUser("server-token-42", owner())
	cfg := testConfig()
	cfg.Plex.Token = "server-token-42"
	cfg.Plex.Claimed = true
	cfg.Plex.RemoteAccess = true
	r, err := NewRegistrar(RegistrarOptions{
		Config: &memConfig{cfg: cfg},
		Client: newServerClient(t, f),
		WAN:    &countingWAN{},
		Mapper: &fakeMapper{},
		LAN:    func() ([]net.IP, error) { return []net.IP{net.ParseIP("192.168.1.5")}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.PublishNow(context.Background()); err == nil {
		t.Fatal("publish should fail with no addresses")
	}
	if puts := f.count("PUT /devices/"); puts != 0 {
		t.Fatalf("device publishes = %d, want 0", puts)
	}
}

func TestRegistrarStatusSkipsPlexDirectCertificateForHTTPSPublicURL(t *testing.T) {
	f := newFakePlexTV(t, testMachineID)
	r, err := NewRegistrar(RegistrarOptions{
		Config: &memConfig{cfg: testConfig()},
		Client: newServerClient(t, f),
		Mapper: &fakeMapper{},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.st.Cert = CertInfo{Present: true, ReissueRequired: true}
	r.st.CertError = "stale check error"
	t.Setenv(config.PublicURLEnv, "https://alice.example.com")
	if st := r.Status(); !st.PlexDirectCertNotNeeded || st.Cert.Present || st.CertError != "" {
		t.Fatalf("HTTPS public URL exposes stale certificate status: %+v", st)
	}
	t.Setenv(config.PublicURLEnv, "http://alice.example.com")
	if st := r.Status(); st.PlexDirectCertNotNeeded || !st.Cert.ReissueRequired || st.CertError == "" {
		t.Fatalf("HTTP public URL lost certificate status: %+v", st)
	}
}
