package config

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

var benchmarkConfig *Config

func BenchmarkStoreGet(b *testing.B) {
	store, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	if err := store.Update(func(cfg *Config) error {
		for i := range 255 {
			cfg.Resolver.CustomFormats = append(cfg.Resolver.CustomFormats, core.CustomFormat{
				ID: fmt.Sprintf("format-%03d", i), Name: fmt.Sprintf("Example Format %03d", i),
				Scores: map[string]int{"default": 100, "streaming": 200},
				Specifications: []core.FormatSpecification{
					{Name: "Release group", Implementation: "ReleaseGroupSpecification", Required: true,
						Fields: map[string]json.RawMessage{"value": json.RawMessage(`"^(Example|Sample|AnotherGroup)$"`)}},
					{Name: "Resolution", Implementation: "ResolutionSpecification",
						Fields: map[string]json.RawMessage{"value": json.RawMessage("1080")}},
				},
			})
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		benchmarkConfig = store.Get()
	}
}

func TestStoreSnapshotPublication(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var draft, delivered Config
	store.Subscribe(func(c Config) { delivered = c })
	if err := store.Update(func(c *Config) error {
		c.Indexers = []Indexer{{ID: "source", SecretSettings: map[string]string{"password": "first"}}}
		draft = *c
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old := store.Get()
	if &old.Indexers[0] != &store.Read().Indexers[0] || &old.Indexers[0] != &store.Get().Indexers[0] {
		t.Fatal("reads failed to reuse the published snapshot")
	}
	detached := store.Clone()
	detached.Indexers[0].SecretSettings["password"] = "detached"
	draft.Indexers[0].SecretSettings["password"] = "update draft"
	delivered.Indexers[0].SecretSettings["password"] = "subscriber"
	if got := store.Get().Indexers[0].SecretSettings["password"]; got != "first" {
		t.Fatal("an owned copy changed the published snapshot")
	}
	if err := store.Update(func(c *Config) error {
		if c.Indexers[0].SecretSettings["password"] != "first" {
			return fmt.Errorf("an owned copy changed the stored config")
		}
		c.Indexers[0].SecretSettings["password"] = "second"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if store.Get().Indexers[0].SecretSettings["password"] != "second" ||
		old.Indexers[0].SecretSettings["password"] != "first" {
		t.Fatal("publication failed to isolate successive snapshots")
	}
}
