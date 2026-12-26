package plextv

import (
	"context"
	"encoding/xml"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// For configured public routes with Remote Access off, plex.tv pairs the
// registration port with the source IP. The configured port keeps Ether
// distinct from a PMS on the same public IP (#993).
func TestRegistrarRegistersPublicPortWithoutRemoteAccess(t *testing.T) {
	for _, tc := range []struct {
		name       string
		publicPort int
		customURL  string
		envURL     string
		lanIP      string
		wantPort   string
		wantAddr   string
	}{
		{name: "configured public port", publicPort: 32450, wantPort: "32450"},
		{name: "private LAN only", wantPort: "32400", wantAddr: "10.42.1.251"},
		{name: "private IPv6 only", lanIP: "fd00::5", wantPort: "32400", wantAddr: "fd00::5"},
		{name: "no private address", lanIP: "203.0.113.9"},
		{name: "custom URL", customURL: "https://plex.example.test:8443", wantPort: "32400"},
		{name: "environment public URL", envURL: "https://plex.example.test:8443", wantPort: "8443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.PublicURLEnv, tc.envURL)
			f := newFakePlexTV(t, testMachineID)
			f.addUser("server-token-42", owner())
			cfg := testConfig()
			cfg.Plex.Token, cfg.Plex.Claimed = "server-token-42", true
			cfg.Server.Port = 32400
			cfg.Plex.RemoteAccess, cfg.Plex.UseUPnP = false, false
			cfg.Plex.PublicPort = tc.publicPort
			if tc.customURL != "" {
				cfg.Plex.CustomURLs = []string{tc.customURL}
			}
			lanIP := tc.lanIP
			if lanIP == "" {
				lanIP = "10.42.1.251"
			}
			r, err := NewRegistrar(RegistrarOptions{
				Config: &memConfig{cfg: cfg}, Client: newServerClient(t, f),
				Mapper: &fakeMapper{}, WAN: &fakeWAN{ip: "203.0.113.9"},
				LAN: func() ([]net.IP, error) { return []net.IP{net.ParseIP(lanIP)}, nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := r.CheckPlexReachability(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(f.registered) != 1 {
				t.Fatalf("registrations = %d, want 1", len(f.registered))
			}
			var body struct {
				Server struct {
					Address string `xml:"address,attr"`
					Port    string `xml:"port,attr"`
				} `xml:"Server"`
			}
			if err := xml.Unmarshal([]byte(f.registered[0]), &body); err != nil {
				t.Fatal(err)
			}
			if body.Server.Port != tc.wantPort || body.Server.Address != tc.wantAddr {
				t.Fatalf("registered address=%q port=%q, want address=%q port=%q", body.Server.Address, body.Server.Port, tc.wantAddr, tc.wantPort)
			}
			if err := r.Status().RegisterError; err != "" {
				t.Fatalf("unexpected registration error: %s", err)
			}
			if n := f.count("PUT /api/servers/"); n != 0 {
				t.Fatalf("connectivity check requested %d times with remote access off", n)
			}
			if n := f.count("DELETE "); n != 0 {
				t.Fatalf("publishing deleted %d device records", n)
			}
		})
	}
}

func TestRegistrarSendsLibraryAndPeerMetadataWithPrivateAddress(t *testing.T) {
	t.Setenv(config.PublicURLEnv, "")
	f := newFakePlexTV(t, testMachineID)
	f.addUser("server-token-42", owner())
	cfg := testConfig()
	cfg.Plex.Token, cfg.Plex.Claimed = "server-token-42", true
	cfg.Plex.RemoteAccess, cfg.Plex.UseUPnP, cfg.Plex.PublicPort = false, false, 0
	const peerURI = "http://192.168.1.9:32400"
	r, err := NewRegistrar(RegistrarOptions{
		Config: &memConfig{cfg: cfg}, Client: newServerClient(t, f),
		Mapper: &fakeMapper{}, WAN: &fakeWAN{},
		LAN:      func() ([]net.IP, error) { return []net.IP{net.ParseIP("192.168.1.5")}, nil },
		PeerURIs: func() []string { return []string{peerURI} },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.SetLibrarySections([]LibrarySection{{Key: 1, Title: "Movies", Type: "movie", UUID: "movies-uuid"}})

	if err := r.CheckPlexReachability(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := r.Status(); st.RegisterError != "" || !st.Listed || !slices.Contains(st.PublishedURIs, peerURI) {
		t.Fatalf("unexpected publication status: %+v", st)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.registered) != 1 || !strings.Contains(f.registered[0], `address="192.168.1.5"`) ||
		!strings.Contains(f.registered[0], `port="32400"`) ||
		!strings.Contains(f.registered[0], `localAddresses="192.168.1.5,192.168.1.9"`) ||
		!strings.Contains(f.registered[0], `<Directory key="1"`) {
		t.Fatalf("unexpected registration body: %v", f.registered)
	}
	if !slices.Contains(f.published, peerURI) || f.connectivity != 0 {
		t.Fatalf("unexpected device URIs %v or connectivity reports %d", f.published, f.connectivity)
	}
}
