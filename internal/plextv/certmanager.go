package plextv

import (
	"bytes"
	"context"

	"crypto/tls"
	"crypto/x509"
	"encoding/json"

	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/atomicfile"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// CertInfo describes the certificate Ether serves.
type CertInfo struct {
	chainGeneration uint64
	Present         bool          `json:"present"`
	SelfSigned      bool          `json:"selfSigned"`
	Custom          bool          `json:"custom"` // owner-supplied files, never replaced
	Hash            string        `json:"hash,omitempty"`
	Subject         string        `json:"subject,omitempty"`
	DNSNames        []string      `json:"dnsNames,omitempty"`
	NotBefore       time.Time     `json:"notBefore,omitempty"`
	NotAfter        time.Time     `json:"notAfter,omitempty"`
	Fingerprint     string        `json:"fingerprint,omitempty"`
	CertFile        string        `json:"certFile,omitempty"`
	KeyFile         string        `json:"keyFile,omitempty"`
	LastAttempt     time.Time     `json:"lastAttempt,omitempty"` // last plex.tv request
	NextAttempt     time.Time     `json:"nextAttempt,omitempty"`
	RetryAfter      time.Duration `json:"retryAfter,omitempty"`
	ReissueRequired bool          `json:"reissueRequired,omitempty"`
	LastError       string        `json:"lastError,omitempty"`
	// Verified is the last scheduled trust check, not a per-poll result.
	Verified bool `json:"verified"`
	// VerifyReason is chain, identity, handshake, or dates when Verified is false.
	VerifyReason string `json:"verifyReason,omitempty"`

	rateLimitFailures int
}

// CertManagerOptions configures a CertManager.
type CertManagerOptions struct {
	// Dir holds plexdirect.crt, plexdirect.key and cert-state.json.
	Dir string
	// Client must carry the server identity.
	Client *Client
	// CustomCertFile/CustomKeyFile, when set to files outside Dir, are an
	// owner-supplied certificate: loaded and reported, never replaced.
	CustomCertFile string
	CustomKeyFile  string
	// RenewBefore triggers renewal this long before expiry (default: a third
	// of the certificate's lifetime, at least 7 days).
	RenewBefore time.Duration
	// RetryAfter is the minimum gap between plex.tv certificate requests
	// after a failure (default 24h). plex.tv rate-limits CSR uploads per
	// device; PMS servers that retried daily ended up locked out for days.
	RetryAfter time.Duration
	// ClientErrorRetryAfter controls retries after non-429 4xx responses,
	// which usually indicate a malformed request. Default: 5 minutes.
	ClientErrorRetryAfter time.Duration
	// SelfSignedValidity for the fallback certificate (default 1 year).
	SelfSignedValidity time.Duration
	// Request overrides the download timing (tests).
	Request CertRequest
	// Shared, on a cluster node, holds the certificate for every node
	// (see certshared.go). Nil: a standalone server keeps it in Dir only.
	Shared SharedCertStore
	Logger *slog.Logger
	Now    func() time.Time
	// TrustRoots, when set, replaces the system roots for VerifyTrust.
	TrustRoots *x509.CertPool
	// OnChange is notified when certificate or verification state changes.
	OnChange func()
	// OnRenewed is notified when a non-self-signed TLS certificate is renewed or installed.
	OnRenewed func(domains []string, issuer string, expiresAt time.Time)
}

// CertManager obtains, stores and renews the server's TLS certificate:
// a plex.direct certificate when plex.tv issues one, otherwise a
// self-signed fallback. It serves it through GetCertificate so renewals
// apply without restarting listeners.
type CertManager struct {
	o CertManagerOptions

	// op is a one-slot semaphore serialising certificate operations
	// (Ensure, Install, SyncShared, RequireReissue); see begin. Close takes
	// the slot for good, so no operation writes after it returns.
	op chan struct{}
	// life ends when Close is called; every operation's context follows it.
	life     context.Context
	stopLife context.CancelFunc
	// tasks tracks goroutines the manager starts (bus-triggered syncs) and
	// RunSharedSync; Add happens under mu while closed is false.
	tasks     sync.WaitGroup
	closeOnce sync.Once

	mu   sync.RWMutex
	cert *tls.Certificate
	info CertInfo

	// tlsCfg is the shared server config (see TLSConfig), under mu; nil
	// until asked for, and again after a different certificate chain is
	// installed.
	tlsCfg *tls.Config

	trustRoots *x509.CertPool
	trustDial  trustDialFunc
	trust      certTrust

	// Cluster sharing (certshared.go), guarded by mu.
	allowRenew func() bool
	sharedVer  int64
	bus        EventBus
	unsubs     []func()
	busGen     uint64 // bumped by SetEventBus
	closed     bool
}

// ErrCertManagerClosed is returned by operations started after Close.
var ErrCertManagerClosed = errors.New("plextv: certificate manager closed")

// certCloseWait bounds how long Close waits for in-flight operations,
// which have already been cancelled and only finish their current step.
const certCloseWait = 10 * time.Second

// shareTimeout bounds shareState's store-and-announce (under certCloseWait).
const shareTimeout = 5 * time.Second

type certState struct {
	LastAttempt       time.Time     `json:"lastAttempt"`
	LastError         string        `json:"lastError"`
	Hash              string        `json:"hash"`
	RetryAfter        time.Duration `json:"retryAfter,omitempty"`
	ReissueRequired   bool          `json:"reissueRequired,omitempty"`
	RateLimitFailures int           `json:"rateLimitFailures,omitempty"`
}

// NewCertManager returns a manager and loads any certificate on disk.
func NewCertManager(o CertManagerOptions) (*CertManager, error) {
	if o.Dir == "" && o.CustomCertFile == "" {
		return nil, errors.New("plextv: cert manager needs a directory")
	}
	if o.RetryAfter <= 0 {
		o.RetryAfter = 24 * time.Hour
	}
	if o.ClientErrorRetryAfter <= 0 {
		o.ClientErrorRetryAfter = 5 * time.Minute
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	m := &CertManager{o: o, trustRoots: o.TrustRoots, op: make(chan struct{}, 1)}
	m.life, m.stopLife = context.WithCancel(context.Background())
	if o.Dir != "" {
		if err := os.MkdirAll(o.Dir, 0o700); err != nil {
			return nil, err
		}
		removeStaleTemps(o.Dir)
	}
	if err := m.load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		o.Logger.Warn("stored certificate unusable", "err", err)
	}
	if o.Shared != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if _, err := m.SyncShared(ctx); err != nil {
			o.Logger.Warn("shared certificate unavailable; using the local copy", "err", err)
		}
		cancel()
	}
	return m, nil
}

// begin starts a serialised certificate operation. The returned context
// ends with ctx or when the manager closes; done releases the slot.
func (m *CertManager) begin(ctx context.Context) (context.Context, func(), error) {
	select {
	case m.op <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-m.life.Done():
		return nil, nil, ErrCertManagerClosed
	}
	if m.life.Err() != nil {
		<-m.op
		return nil, nil, ErrCertManagerClosed
	}
	ctx, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(m.life, cancel)
	return ctx, func() { unhook(); cancel(); <-m.op }, nil
}

// track registers a goroutine the manager is about to start; false once
// the manager is closed (the goroutine must not start).
func (m *CertManager) track() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.tasks.Add(1)
	return true
}

// Close disconnects the event bus, cancels in-flight certificate syncs and
// requests, and waits (up to certCloseWait) for them to finish, so no
// certificate file is written after it returns. Later operations fail with
// ErrCertManagerClosed. The served certificate stays available.
func (m *CertManager) Close() {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		unsubs := m.unsubs
		m.unsubs, m.bus = nil, nil
		m.mu.Unlock()
		for _, u := range unsubs {
			if u != nil {
				u()
			}
		}
		m.stopLife()
		done := make(chan struct{})
		go func() {
			m.tasks.Wait()
			m.op <- struct{}{} // held for good: nothing runs after Close
			close(done)
		}()
		t := time.NewTimer(certCloseWait)
		defer t.Stop()
		select {
		case <-done:
		case <-t.C:
			m.o.Logger.Warn("certificate operations still running at shutdown", "waited", certCloseWait)
		}
	})
}

const (
	managedCertFile = "plexdirect.crt"
	managedKeyFile  = "plexdirect.key"
)

// ManagedCertFiles returns the paths Ether uses for its managed Plex TLS pair.
func ManagedCertFiles(dataDir string) (certFile, keyFile string) {
	dir := filepath.Join(dataDir, "certs")
	return filepath.Join(dir, managedCertFile), filepath.Join(dir, managedKeyFile)
}

func (m *CertManager) certPath() string  { return filepath.Join(m.o.Dir, managedCertFile) }
func (m *CertManager) keyPath() string   { return filepath.Join(m.o.Dir, managedKeyFile) }
func (m *CertManager) statePath() string { return filepath.Join(m.o.Dir, "cert-state.json") }

func (m *CertManager) custom() bool {
	if m.o.CustomCertFile == "" || m.o.CustomKeyFile == "" {
		return false
	}
	if m.o.Dir == "" {
		return true
	}
	abs, err := filepath.Abs(m.o.CustomCertFile)
	dir, err2 := filepath.Abs(m.o.Dir)
	if err != nil || err2 != nil {
		return true
	}
	return !strings.HasPrefix(abs, dir+string(filepath.Separator))
}

func (m *CertManager) load() error {
	certFile, keyFile := m.certPath(), m.keyPath()
	if m.custom() {
		certFile, keyFile = m.o.CustomCertFile, m.o.CustomKeyFile
	}
	var st certState
	if m.o.Dir != "" {
		if b, err := os.ReadFile(m.statePath()); err == nil {
			_ = json.Unmarshal(b, &st)
		}
	}
	m.mu.Lock()
	m.info.LastAttempt, m.info.LastError, m.info.RetryAfter = st.LastAttempt, st.LastError, st.RetryAfter
	m.info.rateLimitFailures = st.RateLimitFailures
	m.info.ReissueRequired = st.ReissueRequired
	m.mu.Unlock()
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	pair.Leaf = leaf
	m.install(&pair, leaf, certFile, keyFile, m.custom())
	return nil
}

func (m *CertManager) install(pair *tls.Certificate, leaf *x509.Certificate, certFile, keyFile string, custom bool) {
	info := CertInfo{
		Present:     true,
		Custom:      custom,
		SelfSigned:  isSelfSigned(leaf),
		Subject:     leaf.Subject.CommonName,
		DNSNames:    leaf.DNSNames,
		NotBefore:   leaf.NotBefore,
		NotAfter:    leaf.NotAfter,
		Fingerprint: Fingerprint(leaf),
		CertFile:    certFile,
		KeyFile:     keyFile,
	}
	for _, n := range append([]string{leaf.Subject.CommonName}, leaf.DNSNames...) {
		if mm := plexDirectRe.FindStringSubmatch(n); mm != nil {
			info.Hash = strings.ToLower(mm[1])
			break
		}
	}
	m.mu.Lock()
	info.LastAttempt, info.LastError, info.RetryAfter = m.info.LastAttempt, m.info.LastError, m.info.RetryAfter
	info.ReissueRequired = m.info.ReissueRequired
	info.rateLimitFailures = m.info.rateLimitFailures
	info.chainGeneration = m.info.chainGeneration
	if !sameCertChain(pair, m.cert) {
		info.chainGeneration++
		m.trust = certTrust{}
		// A new config has new session ticket keys. Connections that
		// select their config after a chain change reject tickets
		// from the previous config. Handshakes already using the old
		// config can finish with it.
		m.tlsCfg = nil
	}
	m.cert = pair
	m.info = info
	m.mu.Unlock()
	m.notifyChange()
}

func sameCertChain(a, b *tls.Certificate) bool {
	return a != nil && b != nil && slices.EqualFunc(a.Certificate, b.Certificate, bytes.Equal)
}

func (m *CertManager) sameCertChain(pair *tls.Certificate) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sameCertChain(m.cert, pair)
}

func (m *CertManager) notifyChange() {
	if m != nil && m.o.OnChange != nil {
		m.o.OnChange()
	}
}

func isSelfSigned(c *x509.Certificate) bool {
	return c.Issuer.String() == c.Subject.String() &&
		c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature) == nil
}

// Info returns the current certificate state.
func (m *CertManager) Info() CertInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	info := m.info
	info.DNSNames = append([]string(nil), m.info.DNSNames...)
	if m.trust.fingerprint != "" && m.trust.fingerprint == info.Fingerprint {
		info.Verified = m.trust.verified
		info.VerifyReason = m.trust.reason
	}
	if !info.LastAttempt.IsZero() && info.LastError != "" {
		d := info.RetryAfter
		if d <= 0 {
			d = m.o.RetryAfter
		}
		info.NextAttempt = info.LastAttempt.Add(d)
	}
	return info
}

// GetCertificate is a tls.Config.GetCertificate callback.
func (m *CertManager) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cert == nil {
		return nil, errors.New("no certificate")
	}
	return m.cert, nil
}

// TLSConfig returns the server TLS config, backed by GetCertificate. It is
// shared until a different certificate chain is installed: crypto/tls keeps the
// session ticket keys in the config, so a config per connection would make
// every returning client repeat the full handshake. After a certificate
// change it is a new config: connections that select their config after the
// change reject tickets from the previous config; handshakes already using
// the old config can finish with it. Callers must fetch it for each connection
// and must not modify it.
func (m *CertManager) TLSConfig() *tls.Config {
	m.mu.RLock()
	cfg := m.tlsCfg
	m.mu.RUnlock()
	if cfg != nil {
		return cfg
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tlsCfg == nil {
		m.tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: m.GetCertificate}
	}
	return m.tlsCfg
}

func (m *CertManager) renewBefore(leaf CertInfo) time.Duration {
	if m.o.RenewBefore > 0 {
		return m.o.RenewBefore
	}
	d := leaf.NotAfter.Sub(leaf.NotBefore) / 3
	if d < 7*24*time.Hour {
		d = 7 * 24 * time.Hour
	}
	return d
}

// NeedsRenewal reports whether the current certificate should be replaced.
func (m *CertManager) NeedsRenewal() bool {
	info := m.Info()
	if !info.Present {
		return true
	}
	if info.Custom {
		return false
	}
	if info.ReissueRequired {
		return true
	}
	if info.SelfSigned {
		return true // always prefer a plex.direct certificate when one becomes available
	}
	return m.o.Now().After(info.NotAfter.Add(-m.renewBefore(info)))
}

// Ensure makes sure a usable certificate is installed. With a server token
// and a missing, self-signed or expiring certificate it requests a
// plex.direct certificate. Force can bypass ordinary failures. A plex.tv
// rate limit applies to every caller. If there is no valid certificate,
// it installs a self-signed one for hosts. It returns the resulting info;
// the error reports the plex.tv failure, if any, even when a fallback is
// in place.
func (m *CertManager) Ensure(ctx context.Context, serverToken string, hosts []string, force bool) (CertInfo, error) {
	ctx, done, err := m.begin(ctx)
	if err != nil {
		return m.Info(), err
	}
	defer done()
	if m.custom() {
		if err := m.load(); err != nil {
			return m.Info(), fmt.Errorf("plextv: custom certificate: %w", err)
		}
		return m.Info(), nil
	}
	if m.o.Shared != nil {
		// Another node may have renewed (or failed and backed off) since.
		if _, err := m.syncSharedLocked(ctx); err != nil {
			m.o.Logger.Warn("sync shared certificate", "err", err)
		}
	}
	now := m.o.Now()
	cur := m.Info()
	var reqErr error
	throttled := now.Before(cur.NextAttempt) && (!force || cur.rateLimitFailures > 0)
	canRequest := serverToken != "" && m.o.Client != nil
	needPlex := cur.ReissueRequired || !cur.Present || cur.SelfSigned || now.After(cur.NotAfter.Add(-m.renewBefore(cur)))
	// Local expiry does not establish that the current device record owns the
	// certificate. A claim may have recreated that record since issuance.
	if !needPlex && canRequest && !throttled {
		_, hash, err := m.o.Client.CertificateSubject(ctx, serverToken)
		if err != nil {
			if rateLimitError(err) != nil {
				m.recordCertFailure(ctx, cur, err)
				cur = m.Info()
			}
			return cur, fmt.Errorf("plextv: check device certificate subject: %w", err)
		}
		needPlex = cur.Hash == "" || !strings.EqualFold(cur.Hash, hash)
		if !needPlex && cur.rateLimitFailures > 0 {
			// The device still owns the installed certificate. The subject
			// check recovered, so there is no failed renewal left to retry.
			st := certState{LastAttempt: cur.LastAttempt, Hash: cur.Hash}
			m.mu.Lock()
			m.info.LastError, m.info.RetryAfter, m.info.rateLimitFailures = "", 0, 0
			m.mu.Unlock()
			m.saveState(st)
			m.shareState(ctx, st)
		}
	}
	switch {
	case canRequest && throttled:
		reqErr = fmt.Errorf("plextv: certificate request deferred until %s after: %s", cur.NextAttempt.Format(time.RFC3339), cur.LastError)
	case !needPlex:
	case !canRequest:
		reqErr = errors.New("plextv: not claimed; cannot request a plex.direct certificate")
	case !m.renewalAllowed():
		reqErr = ErrRenewalDeferred
	default:
		reqErr = m.requestPlexDirect(ctx, serverToken, cur, now)
	}
	if ctx.Err() != nil {
		return m.Info(), ctx.Err()
	}
	cur = m.Info()
	valid := cur.Present && now.Before(cur.NotAfter)
	if !valid {
		if err := m.installSelfSigned(hosts, cur.Hash); err != nil {
			return m.Info(), errors.Join(reqErr, err)
		}
	}
	return m.Info(), reqErr
}

func rateLimitError(err error) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusTooManyRequests {
		return apiErr
	}
	return nil
}

func (m *CertManager) recordCertFailure(ctx context.Context, cur CertInfo, err error) {
	st := certState{
		LastAttempt: m.o.Now(), Hash: cur.Hash, LastError: err.Error(),
		RetryAfter: m.o.RetryAfter, ReissueRequired: cur.ReissueRequired,
	}
	var apiErr *APIError
	if limited := rateLimitError(err); limited != nil {
		// Double the configured delay for consecutive rate limits up to 8x.
		// A server-specified delay is a floor. Add up to 25% jitter (at most
		// one hour) so simultaneous rate limits don't synchronize retries.
		st.RateLimitFailures = min(max(cur.rateLimitFailures, 0), 3) + 1
		base := min(max(time.Minute, m.o.RetryAfter), time.Duration(math.MaxInt64>>3))
		delay := max(base<<(st.RateLimitFailures-1), limited.RetryAfter)
		jitter := min(delay/4, time.Hour, time.Duration(math.MaxInt64)-delay)
		st.RetryAfter = delay + rand.N(jitter+1)
	} else if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 {
		st.RetryAfter = m.o.ClientErrorRetryAfter
	}
	m.mu.Lock()
	m.info.LastAttempt, m.info.LastError, m.info.RetryAfter = st.LastAttempt, st.LastError, st.RetryAfter
	m.info.rateLimitFailures = st.RateLimitFailures
	m.mu.Unlock()
	m.saveState(st)
	m.shareState(ctx, st)
}

func (m *CertManager) requestPlexDirect(ctx context.Context, token string, cur CertInfo, now time.Time) error {
	req := m.o.Request
	req.Key = nil
	req.Reason = "missing"
	req.InvalidIn = 0
	if cur.Present && !cur.SelfSigned {
		req.Reason = "expiring"
		req.InvalidIn = int(cur.NotAfter.Sub(now) / time.Second)
	}
	m.o.Logger.Info("requesting plex.direct certificate", "reason", req.Reason)
	bundle, err := m.o.Client.RequestPlexDirectCertificate(ctx, token, req)
	if err != nil {
		if ctx.Err() != nil && rateLimitError(err) == nil {
			return err
		}
		m.recordCertFailure(ctx, cur, err)
		m.o.Logger.Warn("plex.direct certificate request failed", "err", err)
		return err
	}
	st := certState{LastAttempt: now, Hash: bundle.Hash, RetryAfter: m.o.RetryAfter, ReissueRequired: cur.ReissueRequired}
	if err := m.write(bundle); err != nil {
		st.LastError = err.Error()
		m.saveState(st)
		m.mu.Lock()
		m.info.LastAttempt, m.info.LastError, m.info.RetryAfter = st.LastAttempt, st.LastError, st.RetryAfter
		m.info.rateLimitFailures = 0
		m.mu.Unlock()
		m.shareState(ctx, st)
		return err
	}
	st.ReissueRequired = false
	if err := m.persistState(st); err != nil {
		return fmt.Errorf("plextv: persist certificate reissue state: %w", err)
	}
	m.mu.Lock()
	m.info.LastAttempt, m.info.LastError, m.info.RetryAfter = st.LastAttempt, "", 0
	m.info.ReissueRequired = false
	m.info.rateLimitFailures = 0
	m.mu.Unlock()
	m.shareState(ctx, st)
	m.o.Logger.Info("plex.direct certificate installed", "subject", bundle.Subject, "expires", bundle.Leaf.NotAfter)
	if m.o.OnRenewed != nil && bundle != nil && bundle.Leaf != nil {
		m.o.OnRenewed(append([]string(nil), bundle.Leaf.DNSNames...), bundle.Leaf.Issuer.CommonName, bundle.Leaf.NotAfter.UTC())
	}
	return nil
}

func (m *CertManager) installSelfSigned(hosts []string, hash string) error {
	b, err := GenerateSelfSigned(hosts, hash, m.o.SelfSignedValidity)
	if err != nil {
		return err
	}
	m.o.Logger.Info("installed self-signed certificate", "expires", b.Leaf.NotAfter)
	return m.write(b)
}

// Install stores and activates a bundle (used by Ensure; exported so the
// spike can install a certificate it obtained by hand).
func (m *CertManager) Install(b *CertBundle) error {
	ctx, done, err := m.begin(context.Background())
	if err != nil {
		return err
	}
	defer done()
	if err := m.write(b); err != nil {
		return err
	}
	if !isSelfSigned(b.Leaf) {
		m.shareState(ctx, m.currentState())
		if m.o.OnRenewed != nil && b != nil && b.Leaf != nil {
			m.o.OnRenewed(append([]string(nil), b.Leaf.DNSNames...), b.Leaf.Issuer.CommonName, b.Leaf.NotAfter.UTC())
		}
	}
	return nil
}

// shareState stores the certificate and request state for the cluster;
// failures are logged (the local copy keeps serving). It outlives ctx's
// cancellation for a few seconds: a certificate plex.tv issued as shutdown
// began must still reach the cluster, or the next start would replace it
// with the older shared copy. Close waits for it.
func (m *CertManager) shareState(ctx context.Context, st certState) {
	if m.o.Shared == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shareTimeout)
	defer cancel()
	if err := m.pushSharedLocked(ctx, st); err != nil {
		m.o.Logger.Warn("store certificate for the cluster", "err", err)
	}
}

func (m *CertManager) write(b *CertBundle) error {
	if m.o.Dir == "" {
		return errors.New("plextv: no certificate directory")
	}
	pair, err := tls.X509KeyPair(b.CertPEM, b.KeyPEM)
	if err != nil {
		return err
	}
	pair.Leaf = b.Leaf
	if err := writePairAtomic(m.keyPath(), b.KeyPEM, m.certPath(), b.CertPEM); err != nil {
		return err
	}
	m.install(&pair, b.Leaf, m.certPath(), m.keyPath(), false)
	return nil
}

func (m *CertManager) saveState(st certState) {
	if err := m.persistState(st); err != nil {
		m.o.Logger.Warn("save certificate state", "err", err)
	}
	m.notifyChange()
}

func (m *CertManager) persistState(st certState) error {
	if m.o.Dir == "" {
		return errors.New("plextv: no certificate state directory")
	}
	b, _ := json.MarshalIndent(st, "", "  ")
	return writeFileAtomic(m.statePath(), b, 0o600)
}

// RequireReissue records a claim lifecycle change without touching certificate files.
func (m *CertManager) RequireReissue(ctx context.Context) error {
	ctx, done, err := m.begin(ctx)
	if err != nil {
		return err
	}
	defer done()
	if m.custom() {
		return nil
	}
	if m.o.Shared != nil {
		if _, err := m.syncSharedLocked(ctx); err != nil {
			return err
		}
	}
	st := m.currentState()
	st.ReissueRequired = true
	if st.RateLimitFailures == 0 {
		st.LastError = ""
		st.LastAttempt = time.Time{}
	}
	if err := m.persistState(st); err != nil {
		return err
	}
	m.mu.Lock()
	m.info.ReissueRequired = true
	m.info.LastError = st.LastError
	m.info.LastAttempt = st.LastAttempt
	m.mu.Unlock()
	return m.pushSharedLocked(ctx, st)
}

// writeFileAtomic replaces path with data: a uniquely named, fsynced temp
// file in the same directory renamed over path, so an interrupted write
// (shutdown, crash, power loss) leaves the old file or the new one.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	return atomicfile.Write(path, data, perm)
}

// writePairAtomic replaces a key and its certificate. Both are written and
// fsynced before either is renamed into place, so an interruption leaves
// the old pair unless it falls between the two renames.
func writePairAtomic(keyPath string, keyPEM []byte, certPath string, certPEM []byte) error {
	keyTmp, err := writeTemp(keyPath, keyPEM, 0o600)
	if err != nil {
		return err
	}
	certTmp, err := writeTemp(certPath, certPEM, 0o644)
	if err != nil {
		_ = os.Remove(keyTmp)
		return err
	}
	if err := os.Rename(keyTmp, keyPath); err != nil {
		_ = os.Remove(keyTmp)
		_ = os.Remove(certTmp)
		return err
	}
	if err := os.Rename(certTmp, certPath); err != nil {
		_ = os.Remove(certTmp)
		return err
	}
	syncDir(filepath.Dir(certPath))
	return nil
}

func writeTemp(path string, data []byte, perm os.FileMode) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	err = f.Chmod(perm)
	if err != nil && runtime.GOOS == "windows" {
		err = nil
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// syncDir makes renames in dir durable (best effort; Windows journals
// renames and cannot fsync a directory).
func syncDir(dir string) {
	_ = atomicfile.SyncDir(dir)
}

// removeStaleTemps deletes temp files a crash left mid-write.
func removeStaleTemps(dir string) {
	stale, _ := filepath.Glob(filepath.Join(dir, ".*.tmp"))
	for _, p := range stale {
		_ = os.Remove(p)
	}
}
