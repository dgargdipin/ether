package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/netutil"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/nodecontrol"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	clusterPrivateCASealName    = "cluster_private_ca"
	clusterPrivateCALifetime    = 90 * 24 * time.Hour
	clusterPrivateCARenewBefore = 30 * 24 * time.Hour

	privateOffloadStateTopic = "private.offload_state"
	privateReachabilityTopic = "private.reachability"

	peerReachabilityTTL     = 2 * time.Minute
	peerReachabilityReprobe = 30 * time.Second
)

func init() {
	store.Register("cluster_private_ca", 1, `CREATE TABLE cluster_private_ca (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  cert_pem TEXT NOT NULL,
  sealed_key TEXT NOT NULL,
  created_at INTEGER NOT NULL
);`)
	store.Register("cluster_private_ca", 2, `ALTER TABLE cluster_private_ca ADD COLUMN key_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE cluster_private_ca ADD COLUMN prev_cert_pem TEXT NOT NULL DEFAULT '';`)
}

type clusterCASealer interface {
	Seal(name string, plain []byte) (string, error)
	Unseal(name, sealed string) ([]byte, error)
	KeyFingerprint() string
}

type clusterCARecord struct {
	certPEM        []byte
	rootsPEM       []byte
	key            ed25519.PrivateKey
	cert           *x509.Certificate
	keyFingerprint string
	createdAt      int64
}

func generateClusterCA(now time.Time) (certPEM []byte, keyPEM []byte, priv ed25519.PrivateKey, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cluster ca keygen: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cluster ca serial: %w", err)
	}
	serial.Add(serial, big.NewInt(1))

	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "ether-cluster-private-ca"},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(clusterPrivateCALifetime),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cluster ca cert: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cluster ca marshal key: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, priv, nil
}

// loadOrCreateClusterCA loads the cluster's sealed Ed25519 private CA from the
// shared database, creating, renewing, or rotating it atomically as needed so
// concurrent nodes converge on the exact same CA root and signing key.
func loadOrCreateClusterCA(ctx context.Context, db *sql.DB, sealer clusterCASealer) ([]byte, ed25519.PrivateKey, error) {
	rec, err := loadOrCreateClusterCARecord(ctx, db, sealer, time.Now())
	if err != nil {
		return nil, nil, err
	}
	return rec.certPEM, rec.key, nil
}

func loadOrCreateClusterCARecord(ctx context.Context, db *sql.DB, sealer clusterCASealer, now time.Time) (clusterCARecord, error) {
	if db == nil || sealer == nil {
		return clusterCARecord{}, nodewire.ErrInvalid
	}
	wantFP := sealer.KeyFingerprint()

	var certPEMStr, sealedKey, rowFP, prevCertPEMStr string
	var createdAt int64
	err := db.QueryRowContext(ctx,
		`SELECT cert_pem, sealed_key, created_at, key_fingerprint, prev_cert_pem FROM cluster_private_ca WHERE id = 1`,
	).Scan(&certPEMStr, &sealedKey, &createdAt, &rowFP, &prevCertPEMStr)
	if errors.Is(err, sql.ErrNoRows) {
		newCertPEM, newKeyPEM, _, genErr := generateClusterCA(now)
		if genErr != nil {
			return clusterCARecord{}, genErr
		}
		newSealed, sealErr := sealer.Seal(clusterPrivateCASealName, newKeyPEM)
		if sealErr != nil {
			return clusterCARecord{}, fmt.Errorf("cluster ca seal key: %w", sealErr)
		}
		if _, execErr := db.ExecContext(ctx,
			`INSERT INTO cluster_private_ca(id, cert_pem, sealed_key, created_at, key_fingerprint, prev_cert_pem) VALUES(1, ?, ?, ?, ?, '') ON CONFLICT(id) DO NOTHING`,
			string(newCertPEM), newSealed, now.Unix(), wantFP,
		); execErr != nil {
			return clusterCARecord{}, fmt.Errorf("cluster ca store: %w", execErr)
		}
		return readClusterCARecord(ctx, db, sealer, now)
	}
	if err != nil {
		return clusterCARecord{}, err
	}

	// If the cluster credential key rotated (tracked by fingerprint or
	// detected when unsealing fails), replace the CA immediately and drop
	// prev_cert_pem so any CA key exposed with the old credential key is
	// immediately untrusted.
	keyRotated := rowFP != "" && wantFP != "" && rowFP != wantFP
	var keyPEM []byte
	if !keyRotated {
		keyPEM, err = sealer.Unseal(clusterPrivateCASealName, sealedKey)
		if err != nil {
			keyRotated = true
		}
	}
	if keyRotated {
		newCertPEM, newKeyPEM, _, genErr := generateClusterCA(now)
		if genErr != nil {
			return clusterCARecord{}, genErr
		}
		newSealed, sealErr := sealer.Seal(clusterPrivateCASealName, newKeyPEM)
		if sealErr != nil {
			return clusterCARecord{}, fmt.Errorf("cluster ca seal rotated key: %w", sealErr)
		}
		if _, execErr := db.ExecContext(ctx,
			`UPDATE cluster_private_ca SET cert_pem = ?, sealed_key = ?, created_at = ?, key_fingerprint = ?, prev_cert_pem = '' WHERE id = 1 AND cert_pem = ? AND key_fingerprint = ?`,
			string(newCertPEM), newSealed, now.Unix(), wantFP, certPEMStr, rowFP,
		); execErr != nil {
			return clusterCARecord{}, fmt.Errorf("cluster ca rotate on key change: %w", execErr)
		}
		return readClusterCARecord(ctx, db, sealer, now)
	}

	// Backfill key_fingerprint on rows upgraded from schema v1.
	if rowFP == "" && wantFP != "" {
		_, _ = db.ExecContext(ctx,
			`UPDATE cluster_private_ca SET key_fingerprint = ? WHERE id = 1 AND key_fingerprint = ''`,
			wantFP,
		)
	}

	rec, err := parseClusterCARecord(certPEMStr, keyPEM, prevCertPEMStr, wantFP, createdAt, now)
	if err != nil {
		return clusterCARecord{}, err
	}

	// Routine renewal: rotate before expiry (within 30 days) or when replacing
	// a legacy longer-lived CA. Keep the outgoing non-expired CA in
	// prev_cert_pem so active 12 h leaves keep validating across the rollover.
	needsRenewal := !rec.cert.NotAfter.After(now.Add(clusterPrivateCARenewBefore)) ||
		rec.cert.NotAfter.Sub(rec.cert.NotBefore) > clusterPrivateCALifetime+24*time.Hour
	if needsRenewal {
		newCertPEM, newKeyPEM, _, genErr := generateClusterCA(now)
		if genErr != nil {
			return clusterCARecord{}, genErr
		}
		newSealed, sealErr := sealer.Seal(clusterPrivateCASealName, newKeyPEM)
		if sealErr != nil {
			return clusterCARecord{}, fmt.Errorf("cluster ca seal renewed key: %w", sealErr)
		}
		prevPEM := ""
		if rec.cert.NotAfter.After(now) {
			prevPEM = string(rec.certPEM)
		}
		if _, execErr := db.ExecContext(ctx,
			`UPDATE cluster_private_ca SET cert_pem = ?, sealed_key = ?, created_at = ?, key_fingerprint = ?, prev_cert_pem = ? WHERE id = 1 AND cert_pem = ? AND created_at = ?`,
			string(newCertPEM), newSealed, now.Unix(), wantFP, prevPEM, certPEMStr, createdAt,
		); execErr != nil {
			return clusterCARecord{}, fmt.Errorf("cluster ca renew: %w", execErr)
		}
		return readClusterCARecord(ctx, db, sealer, now)
	}
	return rec, nil
}

func readClusterCARecord(ctx context.Context, db *sql.DB, sealer clusterCASealer, now time.Time) (clusterCARecord, error) {
	var certPEMStr, sealedKey, rowFP, prevCertPEMStr string
	var createdAt int64
	if err := db.QueryRowContext(ctx,
		`SELECT cert_pem, sealed_key, created_at, key_fingerprint, prev_cert_pem FROM cluster_private_ca WHERE id = 1`,
	).Scan(&certPEMStr, &sealedKey, &createdAt, &rowFP, &prevCertPEMStr); err != nil {
		return clusterCARecord{}, err
	}
	keyPEM, err := sealer.Unseal(clusterPrivateCASealName, sealedKey)
	if err != nil {
		return clusterCARecord{}, fmt.Errorf("cluster ca unseal key: %w", err)
	}
	return parseClusterCARecord(certPEMStr, keyPEM, prevCertPEMStr, rowFP, createdAt, now)
}

func parseClusterCARecord(certPEMStr string, keyPEM []byte, prevCertPEMStr, keyFP string, createdAt int64, now time.Time) (clusterCARecord, error) {
	cb, _ := pem.Decode([]byte(certPEMStr))
	kb, _ := pem.Decode(keyPEM)
	if cb == nil || cb.Type != "CERTIFICATE" || kb == nil || kb.Type != "PRIVATE KEY" {
		return clusterCARecord{}, nodewire.ErrInvalid
	}
	caCert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil || !caCert.IsCA {
		return clusterCARecord{}, nodewire.ErrInvalid
	}
	parsed, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		return clusterCARecord{}, nodewire.ErrInvalid
	}
	signer, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return clusterCARecord{}, nodewire.ErrInvalid
	}
	pub, ok := caCert.PublicKey.(ed25519.PublicKey)
	if !ok || !pub.Equal(signer.Public()) {
		return clusterCARecord{}, nodewire.ErrInvalid
	}
	curPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw})
	rootsPEM := append([]byte(nil), curPEM...)
	if strings.TrimSpace(prevCertPEMStr) != "" {
		if pb, _ := pem.Decode([]byte(prevCertPEMStr)); pb != nil && pb.Type == "CERTIFICATE" {
			if prevCert, perr := x509.ParseCertificate(pb.Bytes); perr == nil && prevCert.IsCA && prevCert.NotAfter.After(now) && !bytes.Equal(prevCert.Raw, caCert.Raw) {
				prevClean := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: prevCert.Raw})
				rootsPEM = append(rootsPEM, prevClean...)
			}
		}
	}
	return clusterCARecord{
		certPEM:        curPEM,
		rootsPEM:       rootsPEM,
		key:            signer,
		cert:           caCert,
		keyFingerprint: keyFP,
		createdAt:      createdAt,
	}, nil
}

// issueAutoPrivateSnapshot issues a short-lived (12h) Ed25519 mTLS snapshot
// signed by the cluster-internal sealed CA stored in cluster_private_ca.
func issueAutoPrivateSnapshot(ctx context.Context, db *sql.DB, sealer clusterCASealer, self nodewire.Identity, hosts []string, clockSkew time.Duration) (*nodewire.Snapshot, error) {
	return issueAutoPrivateSnapshotAt(ctx, db, sealer, self, hosts, clockSkew, time.Now())
}

func issueAutoPrivateSnapshotAt(ctx context.Context, db *sql.DB, sealer clusterCASealer, self nodewire.Identity, hosts []string, clockSkew time.Duration, now time.Time) (*nodewire.Snapshot, error) {
	rec, err := loadOrCreateClusterCARecord(ctx, db, sealer, now)
	if err != nil {
		return nil, err
	}
	return issueLeafWithCA(rec.cert.Raw, rec.key, rec.rootsPEM, self, hosts, clockSkew)
}

// ---- private address selection & loopback guard -----------------------------

type autoPrivateTarget struct {
	bindIP          string
	advertiseHost   string
	port            int
	loopbackBlocked bool
}

func (t autoPrivateTarget) listenAddr() string {
	if t.bindIP == "" {
		return ""
	}
	return net.JoinHostPort(t.bindIP, strconv.Itoa(t.port))
}

func (t autoPrivateTarget) sanHosts() []string {
	var hosts []string
	for _, h := range []string{t.advertiseHost, t.bindIP} {
		h = strings.TrimSpace(h)
		if h != "" && !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

type netInterfaceInfo struct {
	name  string
	up    bool
	loop  bool
	addrs []net.Addr
}

func isLoopbackBindAddress(raw string) bool {
	host := strings.Trim(strings.TrimSpace(raw), "[]")
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func isWildcardBindAddress(raw string) bool {
	host := strings.Trim(strings.TrimSpace(raw), "[]")
	if host == "" || host == "*" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsUnspecified()
	}
	return false
}

func parseSpecificBindIP(raw string) string {
	host := strings.Trim(strings.TrimSpace(raw), "[]")
	if host == "" || isWildcardBindAddress(host) {
		return ""
	}
	if strings.EqualFold(host, "localhost") {
		return "127.0.0.1"
	}
	if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() {
		return ip.String()
	}
	return ""
}

func isVirtualInterfaceName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{
		"docker", "br-", "veth", "vmnet", "virbr", "vboxnet",
		"podman", "cni", "flannel", "kube-", "cali", "weave",
		"cilium", "lxcbr", "lxdbr", "incusbr", "bridge",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func localNetInterfaces() []netInterfaceInfo {
	ifaces, err := net.Interfaces()
	if err != nil {
		if addrs, aerr := net.InterfaceAddrs(); aerr == nil && len(addrs) > 0 {
			return []netInterfaceInfo{{name: "default", up: true, addrs: addrs}}
		}
		return nil
	}
	out := make([]netInterfaceInfo, 0, len(ifaces))
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		out = append(out, netInterfaceInfo{
			name:  iface.Name,
			up:    iface.Flags&net.FlagUp != 0,
			loop:  iface.Flags&net.FlagLoopback != 0,
			addrs: addrs,
		})
	}
	return out
}

func addrIP(a net.Addr) net.IP {
	switch v := a.(type) {
	case *net.IPNet:
		return v.IP
	case *net.IPAddr:
		return v.IP
	default:
		return nil
	}
}

func hasInterfaceIP(ifaces []netInterfaceInfo, target net.IP, nonVirtualOnly bool) bool {
	if target == nil {
		return false
	}
	for _, iface := range ifaces {
		if !iface.up {
			continue
		}
		if nonVirtualOnly && (iface.loop || isVirtualInterfaceName(iface.name)) {
			continue
		}
		for _, a := range iface.addrs {
			if ip := addrIP(a); ip != nil && ip.Equal(target) {
				return true
			}
		}
	}
	return false
}

func privateIPRank(ip net.IP) int {
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
		return 0
	}
	if v4 := ip.To4(); v4 != nil {
		return privateIPv4Rank(v4)
	}
	// IPv6 ULA (fc00::/7) preferred over global IPv6, both ranked below IPv4
	// unless explicitly selected.
	if len(ip) == net.IPv6len && ip[0]&0xfe == 0xfc {
		return 2
	}
	if ip.IsGlobalUnicast() {
		return 1
	}
	return 0
}

func isPrivateOrLANIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		return privateIPv4Rank(v4) >= 3
	}
	return len(ip) == net.IPv6len && ip[0]&0xfe == 0xfc
}

func selectBestPrivateInterfaceIP(ifaces []netInterfaceInfo) string {
	bestScore := 0
	bestIP := ""
	for _, iface := range ifaces {
		if !iface.up || iface.loop {
			continue
		}
		virtual := isVirtualInterfaceName(iface.name)
		for _, a := range iface.addrs {
			ip := addrIP(a)
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			v4 := ip.To4()
			var rank int
			var canonical string
			if v4 != nil {
				rank = privateIPv4Rank(v4) * 2
				canonical = v4.String()
			} else {
				rank = privateIPRank(ip)
				canonical = ip.String()
			}
			if rank == 0 {
				continue
			}
			if !virtual {
				rank += 20
			}
			if rank > bestScore {
				bestScore = rank
				bestIP = canonical
			}
		}
	}
	return bestIP
}

func extractAdvertisedIPs(advertisedAddrs []string) []net.IP {
	var out []net.IP
	seen := map[string]struct{}{}
	for _, raw := range advertisedAddrs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		host := s
		if strings.Contains(s, "://") {
			u, err := url.Parse(s)
			if err != nil {
				continue
			}
			host = u.Hostname()
		} else if h, _, err := net.SplitHostPort(s); err == nil {
			host = h
		}
		host = strings.Trim(strings.TrimSpace(host), "[]")
		if host == "" || strings.HasSuffix(strings.ToLower(host), ".plex.direct") {
			continue
		}
		ip := net.ParseIP(host)
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
			continue
		}
		canonical := ip.String()
		if _, ok := seen[canonical]; ok {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, ip)
	}
	return out
}

func resolveAutoPrivateTargetFrom(cfg config.Config, advertisedAddrs []string, ifaces []netInterfaceInfo) autoPrivateTarget {
	port := 0
	if cfg.Server.PrivatePort > 0 && cfg.Server.PrivatePort <= 65535 {
		port = cfg.Server.PrivatePort
	}

	if raw := strings.TrimSpace(cfg.Server.InternalAddress); raw != "" {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			host := u.Hostname()
			if pStr := u.Port(); pStr != "" {
				if p, perr := strconv.Atoi(pStr); perr == nil && p > 0 && p <= 65535 {
					port = p
				}
			}
			bindIP := ""
			if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() {
				if ip.IsLoopback() || hasInterfaceIP(ifaces, ip, false) {
					bindIP = ip.String()
				}
			}
			if bindIP == "" {
				bindIP = parseSpecificBindIP(cfg.Server.BindAddress)
			}
			if bindIP == "" {
				bindIP = selectBestPrivateInterfaceIP(ifaces)
			}
			if bindIP == "" {
				bindIP = "127.0.0.1"
			}
			return autoPrivateTarget{
				bindIP:        bindIP,
				advertiseHost: host,
				port:          port,
			}
		}
	}

	// No explicit server.internalAddress: if the operator bound the public
	// listener to loopback, refuse to bind a non-loopback private listener and
	// leave offload off until an explicit private address is configured.
	if isLoopbackBindAddress(cfg.Server.BindAddress) {
		return autoPrivateTarget{loopbackBlocked: true, port: port}
	}

	// Honor an explicit non-wildcard server.bindAddress.
	if specific := parseSpecificBindIP(cfg.Server.BindAddress); specific != "" {
		return autoPrivateTarget{
			bindIP:        specific,
			advertiseHost: specific,
			port:          port,
		}
	}

	// Prefer the address peers already reach this node on (its advertised
	// cluster address), avoiding virtual/Docker/VM bridges when a real LAN or
	// cluster address is available.
	advIPs := extractAdvertisedIPs(advertisedAddrs)
	bestAdvScore := 0
	var bestAdvIP net.IP
	bestAdvLocal := false
	for _, ip := range advIPs {
		isLocalNonVirt := hasInterfaceIP(ifaces, ip, true)
		isLocalAny := isLocalNonVirt || hasInterfaceIP(ifaces, ip, false)
		lan := isPrivateOrLANIP(ip)
		score := privateIPRank(ip)
		switch {
		case isLocalNonVirt && lan:
			score += 40
		case isLocalNonVirt:
			score += 30
		case isLocalAny && lan:
			score += 20
		case lan:
			// e.g. Docker container advertising its host LAN IP via published address
			score += 10
		default:
			// Unbound public WAN IP from plex.tv remote access: don't prefer over local LAN.
			continue
		}
		if score > bestAdvScore {
			bestAdvScore = score
			bestAdvIP = ip
			bestAdvLocal = isLocalAny
		}
	}
	if bestAdvIP != nil {
		advStr := bestAdvIP.String()
		bindIP := advStr
		if !bestAdvLocal {
			bindIP = selectBestPrivateInterfaceIP(ifaces)
			if bindIP == "" {
				bindIP = "127.0.0.1"
			}
		}
		return autoPrivateTarget{
			bindIP:        bindIP,
			advertiseHost: advStr,
			port:          port,
		}
	}

	ip := selectBestPrivateInterfaceIP(ifaces)
	if ip == "" {
		ip = "127.0.0.1"
	}
	return autoPrivateTarget{
		bindIP:        ip,
		advertiseHost: ip,
		port:          port,
	}
}

func (a *App) autoPrivateAdvertisedAddrs(ctx context.Context) []string {
	var out []string
	if a.registrar != nil {
		out = append(out, a.nodeAddrs(ctx)...)
	}
	if a.cluster != nil {
		out = append(out, a.cluster.Self().Addrs...)
	}
	if a.cfg != nil {
		if pub := strings.TrimSpace(a.cfg.Read().Plex.PublicHost); pub != "" {
			out = append(out, pub)
		}
	}
	return out
}

func (a *App) resolveAutoPrivateTarget(ctx context.Context, cfg config.Config) autoPrivateTarget {
	return resolveAutoPrivateTargetFrom(cfg, a.autoPrivateAdvertisedAddrs(ctx), localNetInterfaces())
}

// autoPrivateLoopbackBlocked reports whether this full server bound its public
// listener to loopback without configuring an explicit server.internalAddress.
func (a *App) autoPrivateLoopbackBlocked(cfg config.Config) bool {
	if a != nil && a.deployment != nil && !a.deployment.autoManaged {
		return false
	}
	if !cfg.Server.NodeRoles.FullServer() {
		return false
	}
	return strings.TrimSpace(cfg.Server.InternalAddress) == "" && isLoopbackBindAddress(cfg.Server.BindAddress)
}

// pickPrivateHost chooses the hostname or IP advertised for the auto-managed
// private mTLS listener. An explicit valid server.internalAddress host wins;
// otherwise a non-loopback private/LAN IPv4 address is selected, falling back
// to 127.0.0.1.
func pickPrivateHost(cfg config.Config) string {
	target := resolveAutoPrivateTargetFrom(cfg, nil, localNetInterfaces())
	if target.advertiseHost != "" {
		return target.advertiseHost
	}
	return "127.0.0.1"
}

func selectBestPrivateIPv4(addrs []net.Addr) string {
	bestRank := 0
	bestIP := ""
	for _, a := range addrs {
		ip := addrIP(a)
		v4 := ip.To4()
		if v4 == nil || v4.IsLoopback() || v4.IsUnspecified() || v4.IsMulticast() {
			continue
		}
		rank := privateIPv4Rank(v4)
		if rank > bestRank {
			bestRank = rank
			bestIP = v4.String()
		}
	}
	return bestIP
}

func privateIPv4Rank(v4 net.IP) int {
	// Prefer RFC1918 LAN addresses first, then Tailscale/CGNAT (100.64.0.0/10),
	// then link-local (169.254.0.0/16), then any other global unicast IPv4.
	switch {
	case v4[0] == 10,
		v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31,
		v4[0] == 192 && v4[1] == 168:
		return 4
	case v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127:
		return 3
	case v4[0] == 169 && v4[1] == 254:
		return 2
	case v4.IsGlobalUnicast():
		return 1
	default:
		return 0
	}
}

// ---- peer reachability probing ----------------------------------------------

type privateReachabilityReport struct {
	TargetNodeID string `json:"targetNodeId"`
	TargetBoot   string `json:"targetBoot"`
	Address      string `json:"address"`
	FromNodeID   string `json:"fromNodeId"`
	FromBoot     string `json:"fromBoot"`
	Reachable    bool   `json:"reachable"`
	AtUnix       int64  `json:"atUnix"`
}

type peerProbeEntry struct {
	boot      string
	address   string
	reachable bool
	at        time.Time
}

func (p *deploymentRuntime) resetPeerReachability() {
	if p == nil {
		return
	}
	p.probeMu.Lock()
	p.peerProbes = nil
	p.probeMu.Unlock()
}

func (p *deploymentRuntime) recordPeerReachability(selfID, selfBoot, boundAddr string, r privateReachabilityReport, now time.Time) bool {
	if p == nil || r.TargetNodeID == "" || r.TargetNodeID != selfID || r.TargetBoot != selfBoot || r.FromNodeID == "" || r.FromNodeID == selfID {
		return false
	}
	if boundAddr == "" || r.Address != boundAddr {
		return false
	}
	p.probeMu.Lock()
	defer p.probeMu.Unlock()
	wasUnreachable := p.privatePortUnreachableLocked(selfBoot, boundAddr, now)
	if p.peerProbes == nil {
		p.peerProbes = make(map[string]peerProbeEntry)
	}
	p.peerProbes[r.FromNodeID] = peerProbeEntry{
		boot:      r.TargetBoot,
		address:   r.Address,
		reachable: r.Reachable,
		at:        now,
	}
	return wasUnreachable != p.privatePortUnreachableLocked(selfBoot, boundAddr, now)
}

func (p *deploymentRuntime) privatePortUnreachable(selfBoot, boundAddr string, now time.Time) bool {
	if p == nil || selfBoot == "" || boundAddr == "" {
		return false
	}
	p.probeMu.Lock()
	defer p.probeMu.Unlock()
	return p.privatePortUnreachableLocked(selfBoot, boundAddr, now)
}

func (p *deploymentRuntime) privatePortUnreachableLocked(selfBoot, boundAddr string, now time.Time) bool {
	if boundAddr == "" || len(p.peerProbes) == 0 {
		return false
	}
	failed := 0
	for fromID, entry := range p.peerProbes {
		if entry.boot != selfBoot || entry.address != boundAddr || now.Sub(entry.at) > peerReachabilityTTL {
			delete(p.peerProbes, fromID)
			continue
		}
		if entry.reachable {
			return false
		}
		failed++
	}
	return failed > 0
}

func (a *App) autoPrivatePortUnreachable() bool {
	p := a.deployment
	if p == nil || !p.autoManaged || a.cluster == nil {
		return false
	}
	self := a.cluster.Self()
	return p.privatePortUnreachable(self.Incarnation, p.getBoundInternalAddr(), time.Now())
}

func (a *App) publishPrivateOffloadState() {
	if a.cluster != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = a.cluster.Publish(ctx, privateOffloadStateTopic, []byte("1"))
	}
}

func (a *App) probeAutoPrivatePeers(ctx context.Context, lastProbed map[string]time.Time) {
	if a.cluster == nil || a.cfg == nil {
		return
	}
	self := a.cluster.Self()
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return
	}
	clusterID := a.cfg.Read().Server.MachineIdentifier
	now := time.Now()
	var guard *nodewire.Guard
	if a.deployment != nil {
		guard = a.deployment.getGuard()
	}
	for _, n := range nodes {
		if ctx.Err() != nil {
			return
		}
		if n.ID == self.ID || !n.Live || n.Draining || n.InternalAddress == "" || n.ProtocolVersion < 1 {
			continue
		}
		key := n.ID + "|" + n.Incarnation + "|" + n.InternalAddress
		if prev, ok := lastProbed[key]; ok && now.Sub(prev) < peerReachabilityReprobe {
			continue
		}
		lastProbed[key] = now

		u, parseErr := url.Parse(n.InternalAddress)
		if parseErr != nil || u.Host == "" {
			continue
		}
		reachable := probePrivateTCP(ctx, u.Host, u.Hostname(), guard, nodewire.Identity{
			Cluster: clusterID,
			NodeID:  n.ID,
			Boot:    n.Incarnation,
		})
		payload, mErr := json.Marshal(privateReachabilityReport{
			TargetNodeID: n.ID,
			TargetBoot:   n.Incarnation,
			Address:      n.InternalAddress,
			FromNodeID:   self.ID,
			FromBoot:     self.Incarnation,
			Reachable:    reachable,
			AtUnix:       now.Unix(),
		})
		if mErr == nil {
			_ = a.cluster.Publish(ctx, privateReachabilityTopic, payload)
		}
	}
}

func probePrivateTCP(ctx context.Context, hostPort, hostName string, guard *nodewire.Guard, peerID nodewire.Identity) bool {
	dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "tcp", hostPort)
	if err != nil {
		return false
	}
	// If we have an active mTLS guard, complete a quick authenticated handshake
	// before closing so the target's TLS server does not log an unexpected EOF.
	// Reachability itself is determined by the TCP connect above.
	if guard != nil && hostName != "" {
		if tc, tcErr := guard.ClientTLS(peerID, hostName); tcErr == nil {
			hsCtx, hsCancel := context.WithTimeout(ctx, time.Second)
			tlsConn := tls.Client(conn, tc)
			_ = tlsConn.HandshakeContext(hsCtx)
			hsCancel()
			_ = tlsConn.Close()
			return true
		}
	}
	_ = conn.Close()
	return true
}

// ---- auto-managed runtime bootstrap & helpers -------------------------------

// prepareAutoPrivateRuntime registers a dormant auto-managed deploymentRuntime
// shell for standard PostgreSQL full-server cluster nodes (without
// ETHER_DEPLOYMENT_FILE). No CA, certificate, listener, advertised internal
// address, or placement clock bound is activated until at least one node in
// the cluster enables AcceptRemoteTranscodes.
func (a *App) prepareAutoPrivateRuntime(ctx context.Context) {
	if a.deployment != nil || !a.clustered() || a.cfg == nil || a.db == nil || a.cluster == nil {
		return
	}
	cfg := a.cfg.Read()
	if !cfg.Server.NodeRoles.FullServer() {
		return
	}
	if ctx.Err() != nil {
		if a.log != nil {
			a.log.Warn("auto private runtime skipped: startup context canceled", "err", ctx.Err())
		}
		return
	}
	a.deployment = &deploymentRuntime{
		autoManaged: true,
		settings: clusterconfig.Deployment{
			Roles:                     config.NodeRoles{config.RoleServer, config.RoleSource, config.RoleTranscode, config.RoleDelivery, config.RoleBackground},
			Capacity:                  64,
			LedgerCapacity:            1024,
			DrainSeconds:              5,
			ClockSkewMillis:           2000,
			ClockBoundKnown:           true,
			EncoderRPCDeadlineMillis:  3000,
			EncoderFailureGraceMillis: 3000,
			EncoderSegmentWaitMillis:  15000,
		},
		errors:         make(chan error, 3),
		reconcileWake:  make(chan struct{}, 1),
		supervisorWake: make(chan struct{}, 1),
	}

	// Subscribe once to local config updates so sharedRemoteEncoder tracks
	// live transcode settings and toggling AcceptRemoteTranscodes / PrivatePort /
	// BindAddress / InternalAddress wakes the supervisor immediately.
	var prevAccept atomic.Bool
	prevAccept.Store(cfg.Transcode.AcceptRemoteTranscodes)
	a.cfg.Subscribe(func(c config.Config) {
		if p := a.deployment; p != nil {
			if sh := p.getSharedEncoder(); sh != nil {
				sh.UpdateConfig(c)
			}
		}
		if prevAccept.Swap(c.Transcode.AcceptRemoteTranscodes) != c.Transcode.AcceptRemoteTranscodes {
			if pg, ok := a.cluster.(*cluster.Postgres); ok {
				pg.Beat()
			}
			a.publishPrivateOffloadState()
		}
		a.wakePrivateReconcile()
	})
}

// privateInternalAddress returns the live bound internal mTLS address for
// auto-managed private runtimes, or empty when nothing is bound so
// cluster.Local falls back to the immutable boot-time InternalAddress snapshot.
func (a *App) privateInternalAddress() string {
	if p := a.deployment; p != nil {
		if addr := p.getBoundInternalAddr(); addr != "" {
			return addr
		}
	}
	return ""
}

func (a *App) issueAutoSnapshot(ctx context.Context, target autoPrivateTarget) (*nodewire.Snapshot, error) {
	p := a.deployment
	if p == nil || a.cluster == nil || a.cfg == nil || a.db == nil {
		return nil, nodewire.ErrInvalid
	}
	n := a.cluster.Self()
	self := nodewire.Identity{
		Cluster: a.cfg.Get().Server.MachineIdentifier,
		NodeID:  n.ID,
		Boot:    n.Incarnation,
	}
	hosts := target.sanHosts()
	if len(hosts) == 0 {
		host := pickPrivateHost(a.cfg.Read())
		hosts = []string{host}
	}
	return issueAutoPrivateSnapshot(ctx, a.db, a.cfg, self, hosts, time.Duration(p.settings.ClockSkewMillis)*time.Millisecond)
}

func (a *App) notifyNodeControlChanged() {
	if a.cluster != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = a.cluster.Publish(ctx, nodecontrol.Topic, []byte("1"))
	}
}

// ---- auto-managed specialist runtime & cluster-wide private activation ------

// prepareAutoSpecialistRuntime registers an auto-managed deploymentRuntime for
// singleton specialist roles on a clustered PostgreSQL database without
// requiring ETHER_DEPLOYMENT_FILE. It runs before validateRuntimeSettings and
// buildCluster so specialists pass validation and enable the 2s placement clock
// bound automatically, while full servers remain dormant until offload or a
// specialist peer joins the cluster.
func (a *App) prepareAutoSpecialistRuntime(cfg config.Config, dbCfg config.Database) {
	if a.deployment != nil || !dbCfg.Clustered() || !specialistSingletonRole(cfg.Server.NodeRoles) {
		return
	}
	capacity := cfg.Transcode.MaxTranscodes
	switch {
	case capacity == config.AutomaticTranscodes:
		capacity = 2 // this runs before the node knows its own speed
	case capacity <= 0:
		capacity = 64
	}
	a.deployment = &deploymentRuntime{
		autoManaged: true,
		settings: clusterconfig.Deployment{
			Roles:                     slices.Clone(cfg.Server.NodeRoles),
			Capacity:                  capacity,
			LedgerCapacity:            1024,
			DrainSeconds:              5,
			ClockSkewMillis:           2000,
			ClockBoundKnown:           true,
			EncoderRPCDeadlineMillis:  3000,
			EncoderFailureGraceMillis: 3000,
			EncoderSegmentWaitMillis:  15000,
		},
		errors:         make(chan error, 3),
		reconcileWake:  make(chan struct{}, 1),
		supervisorWake: make(chan struct{}, 1),
	}
}

// buildAutoSpecialistPrivate eagerly constructs the mTLS guard, telemetry,
// placement ledger, and clusterplayback runtime for an auto-managed specialist
// node using the shared sealed cluster CA.
func (a *App) buildAutoSpecialistPrivate(ctx context.Context, cfg config.Config) error {
	p := a.deployment
	if p == nil || !p.autoManaged || p.settings.Roles.FullServer() {
		return nil
	}
	if p.getPlayback() != nil {
		return nil
	}
	target := a.resolveAutoPrivateTarget(ctx, cfg)
	if target.loopbackBlocked || target.bindIP == "" {
		return errors.New("auto private runtime: specialist node requires a non-loopback bind address or explicit server.internalAddress")
	}
	snapCtx, snapCancel := context.WithTimeout(ctx, 10*time.Second)
	snapshot, err := a.issueAutoSnapshot(snapCtx, target)
	snapCancel()
	if err != nil {
		return fmt.Errorf("auto private credentials: %w", err)
	}
	guard, err := nodewire.NewGuard(snapshot, func(ctx context.Context, id nodewire.Identity, _ *x509.Certificate) error {
		_, err := a.privateMember(ctx, id)
		return err
	}, time.Now)
	if err != nil {
		return fmt.Errorf("auto private guard: %w", err)
	}
	telemetry, err := a.newPrivateTelemetry(p.settings.CgroupV2Path)
	if err != nil {
		return fmt.Errorf("auto private telemetry: %w", err)
	}
	runtime, ledger, shared, sourceAdmin, err := a.buildAutoClusterPlayback(ctx, p, guard)
	if err != nil {
		return fmt.Errorf("auto private playback: %w", err)
	}
	a.closers = append(a.closers, func() { _ = runtime.Close() })
	p.setAutoActive(guard, runtime, shared, ledger, sourceAdmin, telemetry)
	return nil
}

// clusterWantsAutoPrivate reports whether this node's auto-managed private mTLS
// runtime should be active: always true for specialist nodes, and true for full
// servers whenever this node accepts remote transcodes, any live non-draining
// full-server peer accepts remote transcodes, or any live non-draining
// specialist peer is present in the cluster. Full servers with no offload and
// no specialist peers stay completely dormant (0 CA rows, no listener).
func (a *App) clusterWantsAutoPrivate(ctx context.Context) (active bool, known bool) {
	if a.cfg == nil || a.cluster == nil {
		return false, true
	}
	cfg := a.cfg.Read()
	if !cfg.Server.NodeRoles.FullServer() {
		return true, true
	}
	if a.autoPrivateLoopbackBlocked(cfg) {
		return false, true
	}
	if cfg.Transcode.AcceptRemoteTranscodes || cfg.LiveTV.NodeID != "" {
		return true, true
	}
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return false, false
	}
	selfID := a.cluster.Self().ID
	for _, n := range nodes {
		if n.ID == selfID || !n.Live || n.Draining {
			continue
		}
		if !n.Caps.Roles.FullServer() || (n.Caps.Roles.FullServer() && n.Caps.AcceptRemoteTranscodes) {
			return true, true
		}
	}
	return false, true
}

// specialistPrivateErrors returns the fatal private listener error channel for
// explicit deployments and auto-managed specialist nodes, returning nil for
// auto-managed full servers which degrade gracefully to local playback.
func (a *App) specialistPrivateErrors() <-chan error {
	if a.deployment == nil {
		return nil
	}
	if a.deployment.autoManaged && a.deployment.settings.Roles.FullServer() {
		return nil
	}
	return a.deployment.errors
}

// startPrivateRuntime starts the appropriate private mTLS lifecycle:
// explicit ETHER_DEPLOYMENT_FILE runtimes delegate to startPrivate, auto-managed
// specialists bind eagerly with auto-CA leaf rotation, and auto-managed full
// servers run the lazy supervisor driven by clusterWantsAutoPrivate.
func (a *App) startPrivateRuntime(ctx context.Context) (func(), error) {
	p := a.deployment
	if p == nil || !p.autoManaged {
		return a.startPrivate(ctx)
	}
	if !p.settings.Roles.FullServer() {
		return a.startAutoSpecialistPrivate(ctx)
	}
	return a.startAutoFullServerPrivateSupervisor(ctx), nil
}

func (a *App) startAutoSpecialistPrivate(ctx context.Context) (func(), error) {
	p := a.deployment
	if p == nil {
		return func() {}, nil
	}
	playback := p.getPlayback()
	guard := p.getGuard()
	telemetry := p.getTelemetry()
	sourceAdmin := p.getSourceAdmin()
	ledger := p.getPlacement()
	if playback == nil || !playback.Ready() || guard == nil {
		a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessRuntime})
		return nil, errors.New("auto private runtime: compatible private playback services are not ready")
	}

	target := a.resolveAutoPrivateTarget(ctx, a.cfg.Read())
	if target.loopbackBlocked || target.bindIP == "" {
		return nil, errors.New("auto private runtime: specialist node requires a non-loopback bind address or explicit server.internalAddress")
	}

	// Refresh the leaf certificate once cluster membership/addresses are known
	// so SANs match the final advertised private address.
	snapCtx, snapCancel := context.WithTimeout(ctx, 10*time.Second)
	snap, err := a.issueAutoSnapshot(snapCtx, target)
	snapCancel()
	if err != nil {
		return nil, fmt.Errorf("auto private credentials refresh: %w", err)
	}
	if err := guard.Replace(snap); err != nil {
		return nil, fmt.Errorf("auto private guard refresh: %w", err)
	}

	if pg, ok := a.cluster.(*cluster.Postgres); ok {
		clockCtx, clockCancel := context.WithTimeout(ctx, 4*time.Second)
		pg.SetClockBound(clockCtx, time.Duration(p.settings.ClockSkewMillis)*time.Millisecond, p.settings.ClockBoundKnown)
		clockCancel()
	}

	// Bind ONLY to the chosen single private IP (never wildcard :0).
	ln, err := net.Listen("tcp", target.listenAddr())
	if err != nil {
		return nil, fmt.Errorf("auto private listener: %w", err)
	}
	boundAddr := ""
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		host := target.advertiseHost
		if host == "" {
			host = target.bindIP
		}
		boundAddr = "https://" + net.JoinHostPort(host, strconv.Itoa(tcpAddr.Port))
	}

	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := guard.Request(r)
		if err != nil {
			http.Error(w, "denied", 403)
			return
		}
		if strings.HasPrefix(r.URL.Path, liveTVWorkerPath) {
			a.receiveLiveTVWorker(w, r, peer)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/vela/v0/download/pd-") {
			a.receiveVelaDownload(w, r, peer)
			return
		}
		if p.vaultHandler != nil && strings.HasPrefix(r.URL.Path, "/private/vault/") {
			p.vaultHandler.ServeHTTP(w, r)
			return
		}
		if sourceAdmin != nil && r.URL.Path == "/cluster/runtime/source-admin" {
			sourceAdmin.ServeHTTP(w, r)
			return
		}
		playback.Handler().ServeHTTP(w, r)
	})
	srv := &http.Server{
		Handler:           mux,
		TLSConfig:         guard.ServerTLS(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	p.setBoundInternalAddr(boundAddr)
	p.resetPeerReachability()

	var unsubReach func()
	if a.cluster != nil {
		unsubReach = a.cluster.Subscribe(privateReachabilityTopic, func(payload []byte) {
			var report privateReachabilityReport
			if json.Unmarshal(payload, &report) != nil {
				return
			}
			self := a.cluster.Self()
			if p.recordPeerReachability(self.ID, self.Incarnation, p.getBoundInternalAddr(), report, time.Now()) {
				a.notifyNodeControlChanged()
			}
		})
	}

	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	a.closers = append(a.closers, cancel)
	var workers sync.WaitGroup
	launch := func(f func()) {
		workers.Add(1)
		go func() { defer workers.Done(); f() }()
	}

	launch(func() {
		err := srv.Serve(tls.NewListener(netutil.LimitListener(ln, 256), srv.TLSConfig))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.ready.Store(false)
			p.protocol.Store(0)
			a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessListener, errorClass: privateReadinessError(err)})
			select {
			case p.errors <- err:
			default:
			}
		}
	})
	if telemetry != nil {
		launch(func() { _ = telemetry.Run(runCtx) })
	}
	if coordinator, ok := any(playback).(interface{ MaintainCoordination(context.Context) error }); ok {
		launch(func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					op, c := context.WithTimeout(runCtx, time.Second)
					_ = coordinator.MaintainCoordination(op)
					c()
				}
			}
		})
	}
	launch(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				op, c := context.WithTimeout(runCtx, 3*time.Second)
				_ = playback.Tick(op)
				c()
			}
		}
	})
	launch(func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		var readiness privateReadinessWindow
		rotation := time.NewTicker(time.Hour)
		defer rotation.Stop()
		reconcile := func() {
			op, c := context.WithTimeout(runCtx, 3*time.Second)
			_ = a.refreshPrivateQuota(op)
			var observation privateReadinessSnapshot
			err := a.reconcilePrivatePlacement(op, &observation)
			c()
			if p.ready.Load() && readiness.failedAt.IsZero() {
				readiness.established = true
			}
			var serviceObservation privateReadinessSnapshot
			services := a.privateServicesReadyObserved(&serviceObservation)
			if !services {
				observation = serviceObservation
			} else if err == nil {
				observation = privateReadinessSnapshot{}
			}
			a.setPrivateReady(readiness.ready(time.Now(), err == nil, services, observation.reason), &observation)
			a.recordPrivateReadiness(observation)
		}
		for {
			select {
			case <-runCtx.Done():
				return
			case <-tick.C:
				reconcile()
			case <-p.reconcileWake:
				reconcile()
			case <-rotation.C:
				rotCtx, rotCancel := context.WithTimeout(runCtx, 5*time.Second)
				snap, err := a.issueAutoSnapshot(rotCtx, target)
				rotCancel()
				if err == nil {
					err = guard.Replace(snap)
				}
				if err != nil {
					if a.log != nil {
						a.log.Warn("auto private credential rotation failed", "err", err)
					}
					a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessRotation, errorClass: privateReadinessError(err)})
				}
			}
		}
	})
	launch(func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-tick.C:
				playback.Cleanup()
			}
		}
	})
	launch(func() {
		lastProbed := map[string]time.Time{}
		probeOnce := func() {
			op, c := context.WithTimeout(runCtx, 5*time.Second)
			a.probeAutoPrivatePeers(op, lastProbed)
			c()
		}
		probeOnce()
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-tick.C:
				probeOnce()
			}
		}
	})

	initial, done := context.WithTimeout(runCtx, 3*time.Second)
	var observation privateReadinessSnapshot
	err = a.refreshPrivateQuota(initial)
	if err != nil {
		observation = privateReadinessSnapshot{reason: readinessQuota, at: time.Now(), errorClass: privateReadinessError(err)}
		observation.deadline, _ = initial.Deadline()
	}
	if err == nil {
		err = a.reconcilePrivatePlacement(initial, &observation)
	}
	done()
	if err != nil {
		a.setPrivateReady(false, &observation)
		a.recordPrivateReadiness(observation)
		if a.log != nil {
			a.log.Debug("auto specialist private initial placement reconcile deferred; background reconcile will retry", "err", err)
		}
	} else {
		a.setPrivateReady(a.privateServicesReadyObserved(&observation), &observation)
		a.recordPrivateReadiness(observation)
	}
	if beat, ok := a.cluster.(interface{ Beat() }); ok {
		beat.Beat()
	}
	if a.log != nil {
		a.log.Info("auto specialist private runtime activated", "roles", p.settings.Roles, "bind", target.listenAddr(), "address", boundAddr)
	}

	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			if unsubReach != nil {
				unsubReach()
			}
			a.drainPrivate()
			p.ready.Store(false)
			p.protocol.Store(0)
			p.setBoundInternalAddr("")
			p.resetPeerReachability()
			if ledger != nil && a.cluster != nil {
				self := a.cluster.Self()
				clearCtx, clearCancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = ledger.SetTarget(clearCtx, placement.Target{NodeID: self.ID, Boot: self.Incarnation}, nil, nil)
				clearCancel()
			}
			_ = playback.Close()
			a.recordPrivateReadiness(privateReadinessSnapshot{reason: readinessClosed})
			cancel()
			_ = srv.Close()
			workers.Wait()
			if beat, ok := a.cluster.(interface{ Beat() }); ok {
				beat.Beat()
			}
		})
	}, nil
}

func (a *App) startAutoFullServerPrivateSupervisor(ctx context.Context) func() {
	p := a.deployment
	if p.supervisorWake == nil {
		p.supervisorWake = make(chan struct{}, 1)
	}
	wake := func() {
		select {
		case p.supervisorWake <- struct{}{}:
		default:
		}
	}

	supCtx, supCancel := context.WithCancel(context.WithoutCancel(ctx))
	a.closers = append(a.closers, supCancel)

	var unsubs []func()
	if a.cluster != nil {
		unsubs = append(unsubs, a.cluster.Subscribe(cluster.TopicMembers, func([]byte) { wake() }))
		unsubs = append(unsubs, a.cluster.Subscribe(privateOffloadStateTopic, func([]byte) { wake() }))
		unsubs = append(unsubs, a.cluster.Subscribe(privateReachabilityTopic, func(payload []byte) {
			var report privateReachabilityReport
			if json.Unmarshal(payload, &report) != nil {
				return
			}
			self := a.cluster.Self()
			if p.recordPeerReachability(self.ID, self.Incarnation, p.getBoundInternalAddr(), report, time.Now()) {
				a.notifyNodeControlChanged()
			}
		}))
	}

	done := make(chan struct{})
	go func() {
		var inst *autoPrivateInstance
		defer close(done)
		defer func() {
			for _, u := range unsubs {
				u()
			}
			if inst != nil {
				a.drainPrivate()
				a.deactivateAutoPrivateRuntime(p, inst)
				inst = nil
			}
		}()

		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		reconcileSupervisor := func() {
			op, c := context.WithTimeout(supCtx, 5*time.Second)
			defer c()
			want, known := a.clusterWantsAutoPrivate(op)
			if !known {
				return
			}
			if !want {
				if inst != nil && !a.autoPrivateActiveWork(op, inst) {
					a.deactivateAutoPrivateRuntime(p, inst)
					inst = nil
				}
				return
			}
			if inst == nil {
				activated, err := a.activateAutoPrivateRuntime(op, p)
				if err != nil {
					if a.log != nil {
						a.log.Warn("auto private runtime activation failed; will retry", "err", err)
					}
					return
				}
				inst = activated
				return
			}
			wantTarget := a.resolveAutoPrivateTarget(op, a.cfg.Read())
			targetChanged := wantTarget.loopbackBlocked ||
				wantTarget.bindIP != inst.target.bindIP ||
				wantTarget.advertiseHost != inst.target.advertiseHost ||
				wantTarget.port != inst.target.port
			if (inst.listenerFailed.Load() || targetChanged) && !a.autoPrivateActiveWork(op, inst) {
				a.deactivateAutoPrivateRuntime(p, inst)
				inst = nil
				if !wantTarget.loopbackBlocked {
					activated, err := a.activateAutoPrivateRuntime(op, p)
					if err != nil {
						if a.log != nil {
							a.log.Warn("auto private runtime rebind failed; will retry", "err", err)
						}
						return
					}
					inst = activated
				}
			}
		}

		// Optional remote capacity comes up independently of public serving.
		reconcileSupervisor()
		for {
			select {
			case <-supCtx.Done():
				return
			case <-tick.C:
				reconcileSupervisor()
			case <-p.supervisorWake:
				reconcileSupervisor()
			}
		}
	}()

	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			supCancel()
			<-done
		})
	}
}

func (a *App) runAutoSpecialist(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.bindRestart(ctx, cancel)
	// A specialist has no public listener to wait for.
	a.nowListening()
	defer a.stopCluster()
	var background backgroundGroup
	defer a.stopStep("background jobs", startup.StopWork{Kind: "jobs"}, background.Wait)
	defer cancel()
	if a.load != nil {
		background.start(func() { a.load.Run(ctx) })
	}
	if err := a.startCluster(ctx); err != nil {
		return err
	}
	stopPlacement := a.startLiveTVPlacement(ctx)
	defer a.stopStep("live TV placement", startup.StopWork{Kind: "live_tv"}, stopPlacement)
	if a.stats != nil {
		background.start(func() { a.stats.Run(ctx) })
	}
	background.start(func() { lane.Run(ctx, a.log.With("component", "lane")) })
	background.start(func() { a.runNodeControl(ctx) })
	if a.fetcher != nil {
		background.start(func() { a.runBudgets(ctx) })
		background.start(func() { a.runEgress(ctx) })
	}
	stop, err := a.startPrivateRuntime(ctx)
	if err != nil {
		return err
	}
	defer a.stopStep("private services", startup.StopWork{Kind: "services"}, stop)
	if front := a.opts.front; front != nil && front.bound() {
		a.front.Store(front)
		h := a.specialistProbeHandler()
		front.open(h, h)
		defer a.drainHTTP(front, 5*time.Second)
	}
	if a.cache != nil {
		background.start(func() { a.cache.RunAccounting(ctx) })
	}
	if a.mediaFiles != nil && !a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV) {
		background.start(func() { a.importLegacyMediaFiles(ctx) })
	}

	select {
	case <-ctx.Done():
		a.stopStep("shutdown marker", startup.StopWork{Kind: "services"}, a.problemsService().StopRequested)
		return a.runResult()
	case err := <-a.clusterFatal:
		return err
	case err := <-a.specialistPrivateErrors():
		return err
	}
}

// serveSpecialistProbe handles liveness (/ether/api/health) and readiness
// (/ether/api/ready) probes for specialist nodes that do not mount the full
// admin handler on their public front door.
func (a *App) serveSpecialistProbe(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case "/ether/api/health":
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "version": a.opts.Version})
		}
		return true
	case "/ether/api/ready":
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		ready, reason := a.readyCheck(r.Context())
		if !ready {
			body := map[string]any{"ok": false, "version": a.opts.Version}
			if reason != "" {
				body["reason"] = reason
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			if r.Method != http.MethodHead {
				_ = json.NewEncoder(w).Encode(body)
			}
			return true
		}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "version": a.opts.Version})
		}
		return true
	default:
		return false
	}
}

func (a *App) specialistProbeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.serveSpecialistProbe(w, r) {
			return
		}
		http.NotFound(w, r)
	})
}
