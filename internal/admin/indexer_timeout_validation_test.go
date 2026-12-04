package admin

import (
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestValidateConfigIndexerTimeoutSeconds(t *testing.T) {
	base := config.Defaults(t.TempDir())
	base.Indexers = []config.Indexer{{
		ID:      "ix-1",
		Name:    "NZBgeek",
		URL:     "https://api.nzbgeek.info",
		APIKey:  "secret",
		Enabled: true,
	}}

	hasTimeoutErr := func(errs []FieldError) bool {
		for _, e := range errs {
			if e.Field == "indexers[0].timeoutSeconds" {
				return true
			}
		}
		return false
	}

	for _, valid := range []int{0, 1, 45, config.MaxIndexerTimeoutSeconds} {
		cfg := base
		cfg.Indexers = append([]config.Indexer(nil), base.Indexers...)
		cfg.Indexers[0].TimeoutSeconds = valid
		if errs := ValidateConfig(cfg); hasTimeoutErr(errs) {
			t.Fatalf("TimeoutSeconds=%d unexpectedly rejected: %+v", valid, errs)
		}
	}

	for _, invalid := range []int{-1, config.MaxIndexerTimeoutSeconds + 1, 999999} {
		cfg := base
		cfg.Indexers = append([]config.Indexer(nil), base.Indexers...)
		cfg.Indexers[0].TimeoutSeconds = invalid
		if errs := ValidateConfig(cfg); !hasTimeoutErr(errs) {
			t.Fatalf("TimeoutSeconds=%d should have been rejected, errs=%+v", invalid, errs)
		}
	}

	// Save / reload JSON round-trip preserves TimeoutSeconds.
	cfg := base
	cfg.Indexers = append([]config.Indexer(nil), base.Indexers...)
	cfg.Indexers[0].TimeoutSeconds = 75
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded config.Config
	if err := json.Unmarshal(raw, &reloaded); err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Indexers) != 1 || reloaded.Indexers[0].TimeoutSeconds != 75 {
		t.Fatalf("reloaded timeoutSeconds = %+v, want 75", reloaded.Indexers)
	}
}
