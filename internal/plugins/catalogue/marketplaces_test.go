package catalogue

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMarketplacesSelectSourceBeforeFiltering(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mgr, err := plugins.New(plugins.Deps{DB: db, Registry: extend.New(), Tools: tools.NewCatalogue()})
	if err != nil {
		t.Fatal(err)
	}
	first := config.OfficialMarketplace()
	second := config.Marketplace{
		IndexURL:  "https://example.invalid/index.json",
		PublicKey: base64.StdEncoding.EncodeToString(make([]byte, 32)),
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Plugins.Marketplaces = []config.Marketplace{second, first}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	entry := Entry{
		ID:       "example.reader",
		Kind:     "content",
		Versions: []Version{{Version: "1.0.0", URL: "https://example.invalid/reader.etherpkg", SHA256: strings.Repeat("a", 64)}},
	}
	officialEntry := entry
	officialEntry.Name = "Reader"
	otherEntry := entry
	otherEntry.Name, otherEntry.Adult = "Second Reader", true
	service := NewMarketplaces(cfg, Options{Manager: mgr}, nil)
	service.services[marketplaceID(first)] = &Service{
		marketplaceID: marketplaceID(first), idx: Index{Entries: []Entry{officialEntry}}, fetchedAt: time.Now(),
	}
	service.services[marketplaceID(second)] = &Service{
		marketplaceID: marketplaceID(second), idx: Index{Name: "Second Shop", Entries: []Entry{otherEntry}}, fetchedAt: time.Now(),
	}
	got, err := service.Detail(ctx, entry.ID)
	if err != nil || got.Name != officialEntry.Name {
		t.Fatalf("official should win: %+v, %v", got, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO plugins_installed
  (id,name,version,kind,manifest,source_kind,marketplace_id,installed_at,updated_at) VALUES (?,?,?,?,?,?,?,0,0)`,
		entry.ID, otherEntry.Name, "0.9.0", entry.Kind, "{}", "catalogue", marketplaceID(second)); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Detail(ctx, entry.ID); !errors.Is(err, plugins.ErrNotFound) {
		t.Fatalf("hidden winning entry must not fall back: %v", err)
	}
	if got, err := service.Search(ctx, Filter{Query: "Reader"}); err != nil || len(got) != 0 {
		t.Fatalf("hidden search results: %+v, %v", got, err)
	}
	if got, err := service.ResolveMarketplace(ctx, entry.ID, "", "", true); err != nil || got.MarketplaceID != marketplaceID(second) {
		t.Fatalf("update should still use original marketplace: %+v, %v", got, err)
	}
	if err := service.SetAdultContent(ctx, true); err != nil {
		t.Fatal(err)
	}
	if got, err := service.Detail(ctx, entry.ID); err != nil || got.MarketplaceName != "Second Shop" || !got.UpdateAvailable {
		t.Fatalf("visible installed marketplace entry: %+v, %v", got, err)
	}
	if err := service.Remove(ctx, marketplaceID(second)); err != nil {
		t.Fatal(err)
	}
	if got, err := service.Detail(ctx, entry.ID); err != nil || got.UpdateAvailable || !got.Installed || got.Name != officialEntry.Name {
		t.Fatalf("fallback listing must not offer an update: %+v, %v", got, err)
	}
	if _, err := service.ResolveMarketplace(ctx, entry.ID, "", "", true); !errors.Is(err, plugins.ErrNotFound) {
		t.Fatalf("removed marketplace must not redirect updates: %v", err)
	}
}
