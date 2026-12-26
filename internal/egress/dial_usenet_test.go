package egress_test

import (
	"context"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/usenet"
)

// Usenet imports egress, so this check lives in the external test package.
func TestUsenetTLSThroughSOCKSVerifiesProviderName(t *testing.T) {
	good, pool := egress.NNTPTLSForTest(t, "news.example")
	bad, _ := egress.NNTPTLSForTest(t, "other.example")
	ln := egress.SOCKSServerForTest(t, func(host string, port int) net.Conn {
		if host != "news.example" {
			t.Errorf("socks host %q", host)
			return nil
		}
		if port == 563 {
			return good
		}
		return bad
	})
	egress.WithUsenetProxyForTest(t, "socks5://"+ln.Addr().String())
	opts := usenet.DialOptions{
		Host: "news.example", TLS: true, Timeout: 2 * time.Second,
		DialContext: egress.Dial,
		TLSConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	c, err := usenet.Dial(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	opts.Port = 119
	if _, err := usenet.Dial(context.Background(), opts); err == nil {
		t.Fatal("certificate for another name was accepted")
	}
}
