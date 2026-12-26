package catalogue

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/plugins"
	"golang.org/x/sync/errgroup"
)

type Marketplaces struct {
	lifetime *refreshLifetime
	config   *config.Store
	options  Options
	onChange func(context.Context)
	mu       sync.Mutex
	services map[string]*Service
}

type MarketplaceView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	IndexURL string `json:"indexUrl"`
	Official bool   `json:"official"`
}

type MarketplaceSettings struct {
	Marketplaces       []MarketplaceView `json:"marketplaces"`
	ShowAdultContent   bool              `json:"showAdultContent"`
	MarketplacesLocked bool              `json:"marketplacesLocked"`
	AdultContentLocked bool              `json:"adultContentLocked"`
}

type marketplace struct {
	MarketplaceView
	service *Service
}

func NewMarketplaces(cfg *config.Store, opts Options, onChange func(context.Context)) *Marketplaces {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	return &Marketplaces{lifetime: newRefreshLifetime(), config: cfg, options: opts, onChange: onChange, services: make(map[string]*Service)}
}

// Close stops refreshes across all marketplaces and waits for their workers.
func (m *Marketplaces) Close() {
	m.lifetime.close()
}

func marketplaceID(entry config.Marketplace) string {
	key, _ := config.MarketplacePublicKey(entry.PublicKey)
	return sourceHash(strings.TrimSpace(entry.IndexURL) + "\x00" + key)
}

func (m *Marketplaces) legacyID() string {
	indexURL, key := m.config.Read().Plugins.Catalogue()
	return marketplaceID(config.Marketplace{IndexURL: indexURL, PublicKey: key})
}

func (m *Marketplaces) installSource(rec plugins.Record) string {
	if rec.MarketplaceID != "" {
		return rec.MarketplaceID
	}
	if rec.SourceKind == "catalogue" {
		return m.legacyID()
	}
	return ""
}

func (m *Marketplaces) snapshot() []marketplace {
	ctx, finish, err := m.lifetime.begin(context.Background())
	if err != nil {
		return nil
	}
	defer finish()
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.config.Read().Plugins
	active := make(map[string]*Service)
	markets := make([]marketplace, 0, len(cfg.MarketplaceList()))
	for _, entry := range cfg.MarketplaceList() {
		entry.IndexURL = strings.TrimSpace(entry.IndexURL)
		key, err := config.MarketplacePublicKey(entry.PublicKey)
		id := marketplaceID(entry)
		if _, duplicate := active[id]; duplicate {
			continue
		}
		official := entry.IndexURL == config.OfficialCatalogueURL && key == config.OfficialCataloguePublicKey
		u, urlErr := url.Parse(entry.IndexURL)
		name := entry.IndexURL
		if urlErr == nil && u.Host != "" {
			name = u.Host
		}
		service, initialized := m.services[id]
		if !initialized && err == nil && urlErr == nil && u.Hostname() != "" && u.User == nil &&
			u.Fragment == "" && (u.Scheme == "https" || u.Scheme == "http") &&
			(key != config.OfficialCataloguePublicKey || official) {
			opts := m.options
			opts.IndexURL, opts.PublicKey = entry.IndexURL, key
			service, _ = newService(ctx, m.lifetime, opts, id, func(rec plugins.Record) bool {
				if !m.active(id) {
					return false
				}
				source := m.installSource(rec)
				// The original marketplace retains its revocation checks for direct installs.
				return source == id || (source == "" && id == m.legacyID())
			})
		}
		if service != nil {
			service.mu.RLock()
			name = firstNonEmpty(strings.TrimSpace(service.idx.Metadata.Name), strings.TrimSpace(service.idx.Name), name)
			service.mu.RUnlock()
		}
		active[id] = service
		markets = append(markets, marketplace{MarketplaceView: MarketplaceView{
			ID: id, Name: name, IndexURL: entry.IndexURL, Official: official,
		}, service: service})
	}
	m.services = active
	// Stable ordering preserves the owner's order for all other marketplaces.
	slices.SortStableFunc(markets, func(a, b marketplace) int {
		if a.Official == b.Official {
			return 0
		}
		if a.Official {
			return -1
		}
		return 1
	})
	return markets
}

func (m *Marketplaces) active(id string) bool {
	for _, entry := range m.config.Read().Plugins.MarketplaceList() {
		if marketplaceID(entry) == id {
			return true
		}
	}
	return false
}

func (m *Marketplaces) Configured() bool {
	for _, market := range m.snapshot() {
		if market.service != nil && market.service.Configured() {
			return true
		}
	}
	return false
}

func (m *Marketplaces) ShowAdultContent() bool {
	return m.config.Read().Plugins.ShowAdultContent
}

func (m *Marketplaces) Settings() MarketplaceSettings {
	cfg := m.config.Read().Plugins
	result := MarketplaceSettings{
		Marketplaces:       []MarketplaceView{},
		ShowAdultContent:   cfg.ShowAdultContent,
		MarketplacesLocked: m.config.Locked("plugins.marketplaces"),
		AdultContentLocked: m.config.Locked("plugins.showAdultContent"),
	}
	for _, market := range m.snapshot() {
		result.Marketplaces = append(result.Marketplaces, market.MarketplaceView)
	}
	return result
}

var (
	errMarketplaceLocked    = errors.New("This setting is managed outside the console.")
	errDuplicateMarketplace = errors.New("This marketplace is already in the list.")
	errMarketplaceRefresh   = errors.New("Could not refresh one or more marketplaces.")
	errMarketplaceSignature = errors.New("Could not verify the marketplace signature.")
)

type marketplaceInputError struct{ error }

func (m *Marketplaces) updateSettings(ctx context.Context, change func(*config.Config) error) error {
	if err := m.config.Update(change); err != nil {
		return err
	}
	if m.onChange != nil {
		m.onChange(context.WithoutCancel(ctx))
	}
	return nil
}

func (m *Marketplaces) Add(ctx context.Context, link, key string) error {
	if err := m.options.OperatorPolicy.Require(operatorpolicy.Marketplace); err != nil {
		return err
	}
	if m.config.Locked("plugins.marketplaces") {
		return errMarketplaceLocked
	}
	ctx, finish, err := m.lifetime.begin(ctx)
	if err != nil {
		return err
	}
	defer finish()
	entry, err := config.ParseMarketplace(link, key)
	if err != nil {
		return &marketplaceInputError{err}
	}
	duplicate := func(p config.Plugins) bool {
		return slices.ContainsFunc(p.MarketplaceList(), func(item config.Marketplace) bool {
			return strings.TrimSpace(item.IndexURL) == entry.IndexURL
		})
	}
	if duplicate(m.config.Read().Plugins) {
		return errDuplicateMarketplace
	}
	opts := m.options
	opts.IndexURL, opts.PublicKey, opts.Manager = entry.IndexURL, entry.PublicKey, nil
	service, err := newService(ctx, m.lifetime, opts, marketplaceID(entry), nil)
	if err != nil {
		return err
	}
	if _, err := service.refresh(ctx, false); err != nil {
		if errors.Is(err, ErrSignatureInvalid) {
			return errMarketplaceSignature
		}
		return errMarketplaceRefresh
	}
	return m.updateSettings(ctx, func(cfg *config.Config) error {
		if duplicate(cfg.Plugins) {
			return errDuplicateMarketplace
		}
		cfg.Plugins.Marketplaces = append(slices.Clone(cfg.Plugins.MarketplaceList()), entry)
		return nil
	})
}

func (m *Marketplaces) Remove(ctx context.Context, id string) error {
	if err := m.options.OperatorPolicy.Require(operatorpolicy.Marketplace); err != nil {
		return err
	}
	if m.config.Locked("plugins.marketplaces") {
		return errMarketplaceLocked
	}
	return m.updateSettings(ctx, func(cfg *config.Config) error {
		list := append([]config.Marketplace{}, cfg.Plugins.MarketplaceList()...)
		next := slices.DeleteFunc(list, func(entry config.Marketplace) bool { return marketplaceID(entry) == id })
		if len(list) == len(next) {
			return plugins.ErrNotFound
		}
		cfg.Plugins.Marketplaces = next
		return nil
	})
}

func (m *Marketplaces) SetAdultContent(ctx context.Context, show bool) error {
	if err := m.options.OperatorPolicy.Require(operatorpolicy.Marketplace); err != nil {
		return err
	}
	if m.config.Locked("plugins.showAdultContent") {
		return errMarketplaceLocked
	}
	return m.updateSettings(ctx, func(cfg *config.Config) error {
		cfg.Plugins.ShowAdultContent = show
		return nil
	})
}

// entries joins the verified snapshots with a single read of installed plugins.
// Selection precedes filtering so a search cannot return a different duplicate.
func (m *Marketplaces) entries(ctx context.Context) ([]CatalogueItem, map[string]plugins.Record, error) {
	out := []CatalogueItem{}
	installed := map[string]plugins.Record{}
	if m.options.Manager != nil {
		var err error
		installed, err = m.options.Manager.MarketplaceRecords(ctx)
		if err != nil {
			return nil, nil, err
		}
	}
	positions := make(map[string]int)
	for _, market := range m.snapshot() {
		if market.service == nil {
			continue
		}
		market.service.mu.RLock()
		entries := market.service.idx.Entries
		market.service.mu.RUnlock()
		for _, entry := range entries {
			item := CatalogueItem{Entry: entry, MarketplaceID: market.ID, MarketplaceName: market.Name}
			item.Adult = item.Adult || installed[entry.ID].Manifest.Adult
			pos, exists := positions[entry.ID]
			if !exists {
				positions[entry.ID] = len(out)
				out = append(out, item)
			} else if m.installSource(installed[entry.ID]) == market.ID {
				out[pos] = item
			}
		}
	}
	if !m.ShowAdultContent() {
		out = slices.DeleteFunc(out, func(item CatalogueItem) bool {
			return item.Adult || installed[item.ID].Manifest.Adult
		})
	}
	return out, installed, nil
}

func (m *Marketplaces) Search(ctx context.Context, filter Filter) ([]CatalogueItem, error) {
	items, installed, err := m.entries(ctx)
	if err != nil {
		return nil, err
	}
	items = filterItems(items, installed, filter)
	for i := range items {
		source := m.installSource(installed[items[i].ID])
		if source != "" && source != items[i].MarketplaceID {
			items[i].UpdateAvailable = false
		}
	}
	return items, nil
}

func (m *Marketplaces) Detail(ctx context.Context, id string) (CatalogueItem, error) {
	items, err := m.Search(ctx, Filter{IncludeRevoked: true})
	if err != nil {
		return CatalogueItem{}, err
	}
	for _, item := range items {
		if item.ID == id {
			return item, nil
		}
	}
	return CatalogueItem{}, plugins.ErrNotFound
}

func (m *Marketplaces) Resolve(ctx context.Context, idOrURL, version string) (plugins.CatalogueArtifact, error) {
	return m.ResolveMarketplace(ctx, idOrURL, version, "", false)
}

func (m *Marketplaces) ResolveMarketplace(ctx context.Context, idOrURL, version, marketplaceID string, update bool) (plugins.CatalogueArtifact, error) {
	key := strings.TrimSpace(idOrURL)
	markets := m.snapshot()
	installed := make(map[string]plugins.Record)
	lookup := func(id string) (plugins.Record, error) {
		if rec, ok := installed[id]; ok {
			return rec, nil
		}
		if m.options.Manager == nil {
			return plugins.Record{}, nil
		}
		rec, err := m.options.Manager.MarketplaceRecord(ctx, id)
		if err == nil {
			installed[id] = rec
		}
		return rec, err
	}
	rec, err := lookup(key)
	if err != nil {
		return plugins.CatalogueArtifact{}, err
	}

	if origin := m.installSource(rec); origin != "" {
		if marketplaceID != "" && marketplaceID != origin {
			return plugins.CatalogueArtifact{}, plugins.ErrNotFound
		}
		marketplaceID = origin
	}
	var selected *Service
	var choice Entry
	var chosenVersion string
	for _, market := range markets {
		service := market.service
		if service == nil || (marketplaceID != "" && market.ID != marketplaceID) {
			continue
		}
		service.mu.RLock()
		idx, fetched := service.idx, service.fetchedAt
		service.mu.RUnlock()
		if fetched.IsZero() {
			if refreshed, err := service.refreshShared(ctx, false); err == nil {
				idx = refreshed
			}
		}
		for _, entry := range idx.Entries {
			v, match := matchEntry(entry, key, version)
			if !match {
				continue
			}
			rec, err := lookup(entry.ID)
			if err != nil {
				return plugins.CatalogueArtifact{}, err
			}
			origin := m.installSource(rec)
			if origin != "" && origin != market.ID {
				continue
			}
			if selected == nil || entry.ID == key {
				selected, choice, chosenVersion = service, entry, v
			}
			if entry.ID == key {
				break
			}
		}
		if selected != nil && choice.ID == key {
			break
		}
	}
	if selected == nil || !m.active(selected.marketplaceID) ||
		(!update && !m.ShowAdultContent() && (choice.Adult || installed[choice.ID].Manifest.Adult)) {
		return plugins.CatalogueArtifact{}, plugins.ErrNotFound
	}
	return selected.artifact(choice, chosenVersion)
}

func (m *Marketplaces) EnforceCachedRevocations(ctx context.Context) error {
	if m.options.Manager == nil {
		return nil
	}
	records, err := m.options.Manager.MarketplaceRecords(ctx)
	if err != nil {
		return err
	}
	for _, rec := range records {
		if rec.SourceKind == "catalogue" && rec.MarketplaceID == "" {
			if err := m.options.Manager.PinLegacyMarketplace(ctx, m.legacyID()); err != nil {
				return err
			}
			break
		}
	}
	for _, market := range m.snapshot() {
		service := market.service
		if service == nil {
			continue
		}
		service.mu.RLock()
		entries := service.idx.Entries
		service.mu.RUnlock()
		for _, entry := range entries {
			if rec, ok := records[entry.ID]; ok && entry.Revoked && service.applies(rec) {
				if _, err := m.options.Manager.RevokeMarketplace(ctx, entry.ID, entry.Reason, service.applies); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (m *Marketplaces) EntryIconFor(rec plugins.Record) string {
	source := m.installSource(rec)
	for _, market := range m.snapshot() {
		if market.service != nil && (source == "" || market.ID == source) {
			if icon := market.service.EntryIcon(rec.ID); icon != "" {
				return icon
			}
		}
	}
	return ""
}

func (m *Marketplaces) refresh(ctx context.Context, stale, updates bool, source string) (*time.Time, error) {
	ctx, finish, err := m.lifetime.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer finish()
	var group errgroup.Group
	group.SetLimit(4)
	var mu sync.Mutex
	var problems error
	var fetched *time.Time
	for _, market := range m.snapshot() {
		service := market.service
		if service == nil || (source != "" && market.ID != source) {
			continue
		}
		group.Go(func() error {
			var err error
			if stale {
				_, err = service.RefreshForUpdateCheck(ctx)
			} else {
				_, err = service.refreshShared(ctx, updates)
			}
			service.mu.RLock()
			at := service.fetchedAt
			service.mu.RUnlock()
			mu.Lock()
			defer mu.Unlock()
			if !at.IsZero() && (fetched == nil || at.After(*fetched)) {
				fetched = &at
			}
			problems = errors.Join(problems, err)
			return nil
		})
	}
	_ = group.Wait()
	return fetched, problems
}

func (m *Marketplaces) Refresh(ctx context.Context) (*time.Time, error) {
	return m.refresh(ctx, false, true, "")
}

func (m *Marketplaces) RefreshPluginSource(ctx context.Context, rec plugins.Record) (*time.Time, error) {
	fetched, err := m.refresh(ctx, true, false, m.installSource(rec))
	if err == nil {
		return nil, nil
	}
	return fetched, err
}

func (m *Marketplaces) RunRevocations(ctx context.Context, interval time.Duration) {
	ctx, finish, err := m.lifetime.begin(ctx)
	if err != nil {
		return
	}
	defer finish()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, err := m.refresh(ctx, false, false, ""); err != nil && ctx.Err() == nil {
			m.options.Log.Warn("marketplace refresh", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
