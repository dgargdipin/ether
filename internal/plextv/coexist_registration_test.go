package plextv

import (
	"context"
	"encoding/xml"
	"net"
	"testing"
)

// With remote access off, servers.xml has no address, so plex.tv pairs the
// port with the request's source IP. An Ether behind the same public IP as a
// real PMS on the same account must register its configured public port,
// not the listener port, or it claims the other server's address and port.
func TestRegistrarRegistersPublicPortWithoutRemoteAccess(t *testing.T) {
	for _, tc := range []struct {
		name       string
		publicPort int
		want       int
	}{
		{name: "configured public port", publicPort: 32450, want: 32450},
		{name: "listener port without one", publicPort: 0, want: 32400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakePlexTV(t, testMachineID)
			f.addUser("server-token-42", owner())
			cfg := testConfig()
			cfg.Plex.Token, cfg.Plex.Claimed = "server-token-42", true
			cfg.Server.Port = 32400
			cfg.Plex.RemoteAccess, cfg.Plex.UseUPnP = false, false
			cfg.Plex.PublicPort = tc.publicPort
			r, err := NewRegistrar(RegistrarOptions{
				Config: &memConfig{cfg: cfg}, Client: newServerClient(t, f),
				Mapper: &fakeMapper{}, WAN: &fakeWAN{ip: "203.0.113.9"},
				LAN: func() ([]net.IP, error) { return []net.IP{net.ParseIP("10.42.1.251")}, nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := r.PublishNow(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(f.registered) != 1 {
				t.Fatalf("registrations = %d, want 1", len(f.registered))
			}
			var body struct {
				Server struct {
					Address string `xml:"address,attr"`
					Port    int    `xml:"port,attr"`
				} `xml:"Server"`
			}
			if err := xml.Unmarshal([]byte(f.registered[0]), &body); err != nil {
				t.Fatal(err)
			}
			if body.Server.Port != tc.want || body.Server.Address != "" {
				t.Fatalf("registered address=%q port=%d, want no address and port %d", body.Server.Address, body.Server.Port, tc.want)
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
