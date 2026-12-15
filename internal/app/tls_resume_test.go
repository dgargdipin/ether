package app

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/plextv"
)

// writeRSACert stores a self-signed RSA-2048 pair (the key type of a
// plex.direct certificate) where a CertManager in dir loads it.
func writeRSACert(t testing.TB, dir string) *x509.CertPool {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "*.0123456789abcdef.plex.direct"},
		DNSNames:     []string{"*.0123456789abcdef.plex.direct", "localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plexdirect.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plexdirect.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), 0o600); err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return pool
}

// TestFrontDoorTLSResumesSessions checks that a client returning on a new
// connection resumes its TLS session instead of repeating the full handshake
// (certificate and RSA signature). The front door asks for the TLS config on
// every accepted connection, so each config must share the session ticket keys.
func TestFrontDoorTLSResumesSessions(t *testing.T) {
	for _, version := range []uint16{tls.VersionTLS13, tls.VersionTLS12} {
		t.Run(tls.VersionName(version), func(t *testing.T) {
			dir := t.TempDir()
			roots := writeRSACert(t, dir)
			certs, err := plextv.NewCertManager(plextv.CertManagerOptions{Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(certs.Close)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			// As frontDoor.serve and setTLS wire it: the listener calls the
			// config function for each connection.
			dl := newDualListener(ln, certs.TLSConfig)
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "ok")
			})}
			go func() { _ = srv.Serve(dl) }()
			t.Cleanup(func() { _ = srv.Close() })

			cache := tls.NewLRUClientSessionCache(8)
			get := func() *tls.ConnectionState {
				client := &http.Client{Transport: &http.Transport{
					DisableKeepAlives: true,
					TLSClientConfig: &tls.Config{
						RootCAs: roots, ServerName: "localhost", ClientSessionCache: cache,
						MinVersion: version, MaxVersion: version,
					},
				}}
				defer client.CloseIdleConnections()
				resp, err := client.Get("https://" + ln.Addr().String() + "/")
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if b, _ := io.ReadAll(resp.Body); string(b) != "ok" {
					t.Fatalf("body %q", b)
				}
				return resp.TLS
			}
			if first := get(); first.DidResume {
				t.Fatal("first connection resumed")
			}
			for i := range 3 {
				if st := get(); !st.DidResume {
					t.Fatalf("connection %d did not resume its TLS session", i+2)
				}
			}
		})
	}
}
