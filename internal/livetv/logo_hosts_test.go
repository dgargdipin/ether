package livetv

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/braedonsaunders/ether/internal/safefetch"
)

// A channel logo on a LAN host loads only when the owner lists that host in
// liveTV.logoHosts; other private hosts stay refused.
func TestChannelLogoContextTrustsOwnerLogoHosts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("png"))
	}))
	defer srv.Close()
	guard := &safefetch.Guard{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("192.168.1.70")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	client := guard.Client(&http.Client{})
	fetch := func(s *Service, rawURL string) error {
		ctx := s.ChannelLogoContext(context.Background(), Channel{ID: "c1"}, rawURL, false)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	const logo = "http://forge.lan:3000/logos/c1.png"

	none := testService(t, Options{})
	if err := fetch(none, logo); !errors.Is(err, safefetch.ErrBlocked) {
		t.Fatalf("without logoHosts err = %v, want ErrBlocked", err)
	}
	listed := testService(t, Options{LogoHosts: func() []string { return []string{"forge.lan:3000"} }})
	if err := fetch(listed, logo); err != nil {
		t.Fatalf("listed logo host: %v", err)
	}
	// Programme pictures may not use the permission.
	programme, err := http.NewRequestWithContext(listed.ProgrammeArtworkContext(context.Background(), Programme{}, logo), http.MethodGet, logo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(programme); !errors.Is(err, safefetch.ErrBlocked) {
		t.Fatalf("programme picture err = %v, want ErrBlocked", err)
	}
	if err := fetch(listed, "http://forge.lan:8080/logos/c1.png"); !errors.Is(err, safefetch.ErrBlocked) {
		t.Fatalf("other port err = %v, want ErrBlocked", err)
	}
	if err := fetch(listed, "http://nas.lan:3000/logos/c1.png"); !errors.Is(err, safefetch.ErrBlocked) {
		t.Fatalf("other host err = %v, want ErrBlocked", err)
	}
}
