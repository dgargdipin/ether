package catalogue

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpjson"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

// DefaultRefreshInterval is how often the background loop refreshes the signed index.
const DefaultRefreshInterval = 6 * time.Hour

const (
	updateCheckMaxAge  = 5 * time.Minute
	updateCheckTimeout = 5 * time.Second
)

// Options configures the signed plugin catalogue service.
type Options struct {
	OperatorPolicy operatorpolicy.Policy
	DB             *sql.DB
	Manager        *plugins.Manager
	IndexURL       string
	PublicKey      string
	Client         *http.Client
	Log            *slog.Logger
	Now            func() time.Time
}

// Service fetches, verifies, caches, and serves the signed plugin catalogue,
// and reconciles installed plugins for revocations and auto-updates.
type Service struct {
	marketplaceID string
	applies       func(plugins.Record) bool
	policy        operatorpolicy.Policy
	cache         cacheStore
	mgr           *plugins.Manager
	indexURL      string
	pubKey        ed25519.PublicKey
	client        *http.Client
	log           *slog.Logger
	now           func() time.Time

	lifetime      *refreshLifetime
	updateRefresh refreshFlight
	fetchRefresh  refreshFlight
	ingestMu      sync.Mutex
	mu            sync.RWMutex
	idx           Index
	fetchedAt     time.Time
	lastErr       string
}

// New constructs a catalogue service and loads any previously cached index
// from the database.
func New(opts Options) (*Service, error) {
	return newService(context.Background(), newRefreshLifetime(), opts, "", nil)
}

func newService(ctx context.Context, lifetime *refreshLifetime, opts Options, marketplaceID string, applies func(plugins.Record) bool) (*Service, error) {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.Now().UTC() }
	}
	if opts.Client == nil {
		opts.Client = (&safefetch.Guard{}).Client(egress.Client(egress.CapPlugins, 30*time.Second))
	}
	var pub ed25519.PublicKey
	if strings.TrimSpace(opts.PublicKey) != "" {
		k, err := ParsePublicKey(opts.PublicKey)
		if err != nil {
			return nil, err
		}
		pub = k
	}
	s := &Service{
		lifetime:      lifetime,
		policy:        opts.OperatorPolicy,
		cache:         cacheStore{db: opts.DB, marketplaceID: marketplaceID},
		marketplaceID: marketplaceID,
		applies:       applies,
		mgr:           opts.Manager,
		indexURL:      strings.TrimSpace(opts.IndexURL),
		pubKey:        pub,
		client:        opts.Client,
		log:           opts.Log,
		now:           opts.Now,
	}
	if idx, t, ok := s.cache.load(ctx, pub, s.indexURL); ok && s.Configured() {
		s.idx = idx
		s.fetchedAt = t
	}
	return s, nil
}

// Close cancels refreshes and waits for them to finish.
func (s *Service) Close() {
	s.lifetime.close()
}

// Configured reports whether both an index URL and a public key are set.
func (s *Service) Configured() bool {
	return s.indexURL != "" && len(s.pubKey) == ed25519.PublicKeySize
}

// EnforceCachedRevocations applies the last verified index before plugins start.
// This also closes the gap if Ether stopped after caching an index but before
// its revocations were applied.
func (s *Service) EnforceCachedRevocations(ctx context.Context) error {
	if s.mgr == nil {
		return nil
	}
	s.mu.RLock()
	entries := append([]Entry(nil), s.idx.Entries...)
	s.mu.RUnlock()
	for _, entry := range entries {
		if entry.Revoked {
			if _, err := s.mgr.Revoke(ctx, entry.ID, entry.Reason); err != nil {
				return fmt.Errorf("catalogue: apply cached revocation for %s: %w", entry.ID, err)
			}
		}
	}
	return nil
}

// Run refreshes the catalogue immediately and then on every tick of interval
// (default 6h) until ctx is cancelled.
func (s *Service) Run(ctx context.Context, interval time.Duration) {
	s.run(ctx, interval, true)
}

// RunRevocations keeps the signed index current and applies security
// revocations. The host schedules routine plugin updates separately.
func (s *Service) RunRevocations(ctx context.Context, interval time.Duration) {
	s.run(ctx, interval, false)
}

func (s *Service) run(ctx context.Context, interval time.Duration, checkUpdates bool) {
	ctx, finish, err := s.lifetime.begin(ctx)
	if err != nil {
		return
	}
	defer finish()
	if interval <= 0 {
		interval = DefaultRefreshInterval
	}
	if s.Configured() {
		if _, err := s.refresh(ctx, checkUpdates); err != nil {
			s.log.Warn("catalogue initial refresh", "err", err)
		}
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !s.Configured() {
				continue
			}
			if _, err := s.refresh(ctx, checkUpdates); err != nil {
				s.log.Warn("catalogue periodic refresh", "err", err)
			}
		}
	}
}

// Refresh fetches index.json and index.json.sig, verifies the detached
// ed25519 signature, caches the index in the database, and reconciles
// installed plugins (revocations and auto-updates).
func (s *Service) Refresh(ctx context.Context) (Index, error) {
	return s.refresh(ctx, true)
}

// RefreshForUpdateCheck refreshes a stale signed index for an owner update
// check. On failure it returns the fetch time of any verified cached index.
func (s *Service) RefreshForUpdateCheck(ctx context.Context) (*time.Time, error) {
	if !s.Configured() {
		return nil, nil
	}
	ctx, finish, err := s.lifetime.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer finish()

	// A disconnected caller must not cancel the shared refresh.
	result, err := s.updateRefresh.start(s.lifetime, context.WithoutCancel(ctx), func(ctx context.Context) (Index, error) {
		s.mu.RLock()
		fetchedAt := s.fetchedAt
		s.mu.RUnlock()
		if !fetchedAt.IsZero() && s.now().Sub(fetchedAt) < updateCheckMaxAge {
			return Index{}, nil
		}
		refreshCtx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
		defer cancel()
		return s.refreshShared(refreshCtx, false)
	})
	if err != nil {
		return nil, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()
	select {
	case <-waitCtx.Done():
		err = waitCtx.Err()
	case <-result.done:
		err = result.err
	}
	if err == nil {
		return nil, nil
	}
	s.mu.RLock()
	fetchedAt := s.fetchedAt
	s.mu.RUnlock()
	if fetchedAt.IsZero() {
		return nil, err
	}
	return &fetchedAt, err
}

func (s *Service) refreshShared(ctx context.Context, checkUpdates bool) (Index, error) {
	ctx, finish, err := s.lifetime.begin(ctx)
	if err != nil {
		return Index{}, err
	}
	defer finish()
	// The initiating caller owns cancellation of this fetch. The flight
	// registers its own scope so we can return before the fetch unwinds.
	result, err := s.fetchRefresh.start(s.lifetime, ctx, func(ctx context.Context) (Index, error) {
		return s.fetchAndIngest(ctx, false)
	})
	if err != nil {
		return Index{}, err
	}
	select {
	case <-ctx.Done():
		return Index{}, ctx.Err()
	case <-result.done:
		if result.err == nil && checkUpdates && ctx.Err() == nil {
			s.reconcile(ctx, result.idx, true)
		}
		return result.idx, result.err
	}
}

func (s *Service) refresh(ctx context.Context, checkUpdates bool) (Index, error) {
	ctx, finish, err := s.lifetime.begin(ctx)
	if err != nil {
		return Index{}, err
	}
	defer finish()
	return s.fetchAndIngest(ctx, checkUpdates)
}

func (s *Service) fetchAndIngest(ctx context.Context, checkUpdates bool) (Index, error) {
	if err := s.policy.Require(operatorpolicy.Marketplace); err != nil {
		return Index{}, err
	}
	if !s.Configured() {
		return Index{}, fmt.Errorf("catalogue: index URL or public key is not configured")
	}
	indexBytes, err := s.fetch(ctx, s.indexURL, 8<<20)
	if err != nil {
		s.setErr(err)
		return Index{}, err
	}
	sigBytes, err := s.fetch(ctx, s.sigURL(), 4<<10)
	if err != nil {
		s.setErr(err)
		return Index{}, err
	}
	return s.ingest(ctx, indexBytes, sigBytes, checkUpdates)
}

// Ingest verifies and stores an index and signature directly, then reconciles
// installed plugins.
func (s *Service) Ingest(ctx context.Context, indexBytes, sigBytes []byte) (Index, error) {
	ctx, finish, err := s.lifetime.begin(ctx)
	if err != nil {
		return Index{}, err
	}
	defer finish()
	return s.ingest(ctx, indexBytes, sigBytes, true)
}

func (s *Service) ingest(ctx context.Context, indexBytes, sigBytes []byte, checkUpdates bool) (Index, error) {
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()
	if err := ctx.Err(); err != nil {
		return Index{}, err
	}
	if len(s.pubKey) != ed25519.PublicKeySize {
		err := fmt.Errorf("catalogue: public key is not configured")
		s.setErr(err)
		return Index{}, err
	}
	idx, err := ParseAndVerify(indexBytes, sigBytes, s.pubKey)
	if err != nil {
		s.setErr(err)
		return Index{}, err
	}
	if _, err := time.Parse(time.RFC3339Nano, idx.GeneratedAt); err != nil {
		err = fmt.Errorf("catalogue: valid generation time required")
		s.setErr(err)
		return Index{}, err
	}
	s.mu.RLock()
	previous := s.idx
	s.mu.RUnlock()
	if err := rejectRollback(previous, idx); err != nil {
		s.setErr(err)
		return Index{}, err
	}
	now := s.now()
	if err := store.RetryWrite(ctx, time.Second, func(attempt context.Context) error {
		return s.cache.save(attempt, idx, indexBytes, strings.TrimSpace(string(sigBytes)), now, s.indexURL, s.pubKey)
	}); err != nil {
		s.setErr(err)
		return Index{}, err
	}
	s.mu.Lock()
	s.idx = idx
	s.fetchedAt = now
	s.lastErr = ""
	s.mu.Unlock()

	s.reconcile(ctx, idx, checkUpdates)
	return idx, nil
}

func (s *Service) setErr(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.lastErr = err.Error()
	s.mu.Unlock()
}

func (s *Service) sigURL() string {
	u, err := url.Parse(s.indexURL)
	if err != nil {
		return s.indexURL + ".sig"
	}
	u.Path += ".sig"
	u.RawPath = ""
	return u.String()
}

func (s *Service) fetch(ctx context.Context, rawURL string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("catalogue: invalid request URL")
	}
	req.Header.Set("User-Agent", "Ether plugin catalogue")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("catalogue: request failed")
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalogue: request returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > max {
		return nil, fmt.Errorf("catalogue: response exceeds %d bytes", max)
	}
	return body, nil
}

// reconcile applies revocations and optionally checks updates for installed
// plugins. An owner check handles its target's update after the refresh.
func (s *Service) reconcile(ctx context.Context, idx Index, checkUpdates bool) {
	if s.mgr == nil {
		return
	}
	byID := make(map[string]Entry, len(idx.Entries))
	for _, e := range idx.Entries {
		byID[e.ID] = e
	}
	recs, err := s.mgr.List(ctx)
	if err != nil {
		return
	}
	for _, rec := range recs {
		if ctx.Err() != nil {
			return
		}
		if s.applies != nil && !s.applies(rec) {
			continue
		}
		entry, inCat := byID[rec.ID]
		if inCat && entry.Revoked {
			if _, err := s.mgr.RevokeMarketplace(ctx, rec.ID, entry.Reason, s.applies); err != nil {
				s.log.Warn("catalogue revoke failed", "plugin", rec.ID, "err", err)
			}
			continue
		}
		if !checkUpdates || !inCat || !rec.Verified {
			continue
		}
		latest, ok := entry.Latest()
		if !ok || plugins.CompareSemVer(latest.Version, rec.Version) <= 0 {
			continue
		}
		if rec.UpdateVersion == latest.Version && !rec.AutoUpdate {
			continue
		}
		if _, _, err := s.mgr.CheckUpdate(ctx, rec.ID); err != nil {
			s.log.Warn("catalogue update check failed", "plugin", rec.ID, "err", err)
		}
	}
}

// Resolve implements plugins.Catalogue.
func (s *Service) Resolve(ctx context.Context, idOrURL string, version string) (plugins.CatalogueArtifact, error) {
	s.mu.RLock()
	idx := s.idx
	fetched := s.fetchedAt
	s.mu.RUnlock()

	if len(idx.Entries) == 0 && fetched.IsZero() && s.Configured() {
		if refreshed, err := s.refresh(ctx, false); err == nil {
			idx = refreshed
		}
	}

	for _, e := range idx.Entries {
		if matchedVersion, ok := matchEntry(e, strings.TrimSpace(idOrURL), version); ok {
			return s.artifact(e, matchedVersion)
		}
	}
	return plugins.CatalogueArtifact{}, plugins.ErrNotFound
}

func matchEntry(e Entry, key, version string) (string, bool) {
	if e.ID == key || (e.Repo != "" && strings.EqualFold(e.Repo, key)) {
		return version, true
	}
	for _, v := range e.Versions {
		if v.URL == key {
			return firstNonEmpty(version, v.Version), true
		}
	}
	return "", false
}

func (s *Service) artifact(e Entry, version string) (plugins.CatalogueArtifact, error) {
	if e.Revoked {
		reason := strings.TrimSpace(e.Reason)
		if reason == "" {
			reason = "This plugin has been revoked in the catalogue."
		}
		return plugins.CatalogueArtifact{}, fmt.Errorf("%w: %s", plugins.ErrRevoked, reason)
	}
	v, ok := e.FindVersion(version)
	if !ok {
		if version == "" {
			if len(e.Versions) != 0 {
				return plugins.CatalogueArtifact{}, plugins.CheckMinEther(e.Versions[0].MinEther)
			}
			return plugins.CatalogueArtifact{}, fmt.Errorf("catalogue: %s has no published versions", e.ID)
		}
		return plugins.CatalogueArtifact{}, fmt.Errorf("%w: %s %s", plugins.ErrCatalogueVersionNotFound, e.ID, version)
	}
	if err := plugins.CheckMinEther(v.MinEther); err != nil {
		return plugins.CatalogueArtifact{}, err
	}
	permissions := e.Permissions
	if v.Permissions != nil {
		permissions = *v.Permissions
	}
	capabilities := make([]plugins.Capability, len(e.Capabilities))
	for i, capability := range e.Capabilities {
		capabilities[i] = plugins.Capability(capability)
	}
	return plugins.CatalogueArtifact{
		ID:            e.ID,
		MarketplaceID: s.marketplaceID,
		Version:       v.Version,
		MinEther:      v.MinEther,
		URL:           v.URL,
		SHA256:        v.SHA256,
		Icon:          e.Icon,
		Kind:          plugins.Kind(e.Kind),
		Permissions:   permissions,
		Capabilities:  capabilities,
	}, nil
}

// EntryIcon returns the catalogue entry's icon URL when present and not revoked.
func (s *Service) EntryIcon(id string) string {
	if id == "" {
		return ""
	}
	s.mu.RLock()
	idx := s.idx
	s.mu.RUnlock()
	for _, e := range idx.Entries {
		if e.ID == id {
			if e.Revoked {
				return ""
			}
			return strings.TrimSpace(e.Icon)
		}
	}
	return ""
}

// Filter controls search and filtering over catalogue entries.
type Filter struct {
	Query          string
	Kind           string
	Category       string
	Capability     string
	IncludeRevoked bool
}

// CatalogueItem is one entry decorated with its latest version and install status
// for the console's GET /api/plugins/catalogue response.
type CatalogueItem struct {
	Entry
	MarketplaceID    string   `json:"marketplaceId,omitempty"`
	MarketplaceName  string   `json:"marketplaceName,omitempty"`
	LatestVersion    string   `json:"latestVersion,omitempty"`
	ArtifactURL      string   `json:"artifactUrl,omitempty"`
	SHA256           string   `json:"sha256,omitempty"`
	PermissionLines  []string `json:"permissionLines,omitempty"`
	Installed        bool     `json:"installed"`
	InstalledVersion string   `json:"installedVersion,omitempty"`
	UpdateAvailable  bool     `json:"updateAvailable,omitempty"`
}

// Search returns entries matching Filter.
func (s *Service) Search(ctx context.Context, f Filter) []CatalogueItem {
	s.mu.RLock()
	entries := append([]Entry(nil), s.idx.Entries...)
	s.mu.RUnlock()

	installed := map[string]plugins.Record{}
	if s.mgr != nil {
		if recs, err := s.mgr.List(ctx); err == nil {
			for _, r := range recs {
				installed[r.ID] = r
			}
		}
	}

	items := make([]CatalogueItem, 0, len(entries))
	for _, entry := range entries {
		items = append(items, CatalogueItem{Entry: entry})
	}
	return filterItems(items, installed, f)
}

func filterItems(entries []CatalogueItem, installed map[string]plugins.Record, f Filter) []CatalogueItem {

	q := strings.ToLower(strings.TrimSpace(f.Query))
	kind := strings.ToLower(strings.TrimSpace(f.Kind))
	cat := strings.ToLower(strings.TrimSpace(f.Category))
	capFilter := strings.ToLower(strings.TrimSpace(f.Capability))

	out := make([]CatalogueItem, 0, len(entries))
	for _, item := range entries {
		e := item.Entry
		if e.Revoked && !f.IncludeRevoked {
			if _, isInst := installed[e.ID]; !isInst {
				continue
			}
		}
		if kind != "" && !strings.EqualFold(e.Kind, kind) {
			continue
		}
		if cat != "" && !strings.EqualFold(e.Category, cat) {
			continue
		}
		if capFilter != "" && !hasStringFold(e.Capabilities, capFilter) {
			continue
		}
		if q != "" && !matchesQuery(e, q) {
			continue
		}
		permissions := e.Permissions
		if latest, ok := e.Latest(); ok {
			item.LatestVersion = latest.Version
			item.ArtifactURL = latest.URL
			item.SHA256 = latest.SHA256
			if latest.Permissions != nil {
				permissions = *latest.Permissions
			}
		}
		lines, _, _ := plugins.PermissionSheet(plugins.Manifest{
			ID:   e.ID,
			Name: e.Name,
			Ether: &plugins.EtherBlock{
				Kind:        plugins.Kind(e.Kind),
				Permissions: permissions,
			},
		})
		item.PermissionLines = lines
		if rec, ok := installed[e.ID]; ok {
			item.Installed = true
			item.InstalledVersion = rec.Version
			if item.LatestVersion != "" && !e.Revoked && plugins.CompareSemVer(item.LatestVersion, rec.Version) > 0 {
				item.UpdateAvailable = true
			}
		}
		out = append(out, item)
	}
	return out
}

func hasStringFold(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(s, target) {
			return true
		}
	}
	return false
}

func matchesQuery(e Entry, q string) bool {
	for _, field := range []string{e.ID, e.Name, e.Summary, e.Description, e.Category, e.Kind, e.Author} {
		if strings.Contains(strings.ToLower(field), q) {
			return true
		}
	}
	for _, c := range e.Capabilities {
		if strings.Contains(strings.ToLower(c), q) {
			return true
		}
	}
	return false
}

// ServeHTTP serves GET /api/plugins/catalogue and POST /api/plugins/catalogue/refresh.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.policy.AdmitHTTP(w, operatorpolicy.Marketplace) {
		return
	}
	if r.Method == http.MethodPost {
		if !s.Configured() {
			writeJSON(w, http.StatusOK, map[string]any{
				"entries":    []CatalogueItem{},
				"configured": false,
			})
			return
		}
		refresh := s.Refresh
		if r.URL.Query().Get("ifStale") == "1" {
			refresh = func(ctx context.Context) (Index, error) {
				_, err := s.RefreshForUpdateCheck(ctx)
				return Index{}, err
			}
		}
		if _, err := refresh(r.Context()); err != nil {
			code := "refresh_failed"
			status := http.StatusBadGateway
			msg := "Could not refresh the plugin catalogue."
			if errors.Is(err, ErrSignatureInvalid) {
				code = "signature_invalid"
				msg = "The plugin catalogue signature did not verify."
			}
			writeJSON(w, status, map[string]any{
				"error": map[string]any{
					"code":    code,
					"message": msg,
				},
			})
			return
		}
	}

	q := r.URL.Query()
	items := s.Search(r.Context(), Filter{
		Query:          firstNonEmpty(q.Get("q"), q.Get("query"), q.Get("search")),
		Kind:           q.Get("kind"),
		Category:       q.Get("category"),
		Capability:     q.Get("capability"),
		IncludeRevoked: q.Get("includeRevoked") == "1" || q.Get("revoked") == "1",
	})

	s.mu.RLock()
	fetched := s.fetchedAt
	lastErr := s.lastErr
	s.mu.RUnlock()

	var fetchedUnix int64
	if !fetched.IsZero() {
		fetchedUnix = fetched.Unix()
	}
	resp := map[string]any{
		"entries":    items,
		"configured": s.Configured(),
		"fetchedAt":  fetchedUnix,
	}
	if lastErr != "" {
		resp["lastError"] = lastErr
	}
	writeJSON(w, http.StatusOK, resp)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	httpjson.Write(w, status, v)
}
