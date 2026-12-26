package config

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	_ "modernc.org/sqlite"
)

type transactionalShared struct{ memShared }

func (b *transactionalShared) LoadSharedTx(ctx context.Context, _ *sql.Tx) (SharedDoc, bool, error) {
	return b.LoadShared(ctx)
}

func (b *transactionalShared) SaveSharedTx(ctx context.Context, _ *sql.Tx, d SharedDoc, expect int64) (int64, error) {
	return b.SaveShared(ctx, d, expect)
}

func (b *transactionalShared) LockSharedVersion(ctx context.Context, _ *sql.Tx) (int64, error) {
	return b.SharedVersion(ctx)
}

func TestTransactionalSharedUpdatePreservesNewerSettings(t *testing.T) {
	ctx := t.Context()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var seed map[string]json.RawMessage
	if err := json.Unmarshal(SharedJSON(s.Read()), &seed); err != nil {
		t.Fatal(err)
	}
	seed["newerNodeSetting"] = json.RawMessage(`{"keep":true}`)
	raw, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := s.sealShared(raw)
	if err != nil {
		t.Fatal(err)
	}
	backend := &transactionalShared{}
	if _, err := backend.SaveShared(ctx, SharedDoc{Doc: sealed, KeyFingerprint: s.KeyFingerprint()}, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachShared(ctx, backend, SharedOptions{PollInterval: -1}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wantAutoUpdate := !s.Read().Updates.AutoUpdate
	committed, err := s.UpdateInTransaction(ctx, db, func(c *Config) error {
		c.Updates.AutoUpdate = wantAutoUpdate
		return nil
	}, func(*sql.Tx) error { return nil })
	if err != nil || !committed {
		t.Fatalf("shared update committed=%v, err=%v", committed, err)
	}
	saved, _, err := backend.LoadShared(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = s.openShared(saved)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	var newer struct {
		Keep bool `json:"keep"`
	}
	if err := json.Unmarshal(got["newerNodeSetting"], &newer); err != nil || !newer.Keep {
		t.Fatalf("newer node's setting disappeared: %s (%v)", got["newerNodeSetting"], err)
	}
	if cfg, _, err := mergeShared(s.Read(), raw); err != nil || cfg.Updates.AutoUpdate != wantAutoUpdate {
		t.Fatalf("shared update was not saved: %v", err)
	}
	wantLogLevel := "debug"
	committed, err = s.UpdateInTransaction(ctx, db, func(c *Config) error {
		c.Server.LogLevel = wantLogLevel
		return nil
	}, func(*sql.Tx) error { return nil })
	if err != nil || !committed || s.Read().Server.LogLevel != wantLogLevel {
		t.Fatalf("local update committed=%v, err=%v, level=%q", committed, err, s.Read().Server.LogLevel)
	}
	if version := s.SharedVersion(); version != saved.Version {
		t.Fatalf("local update changed the shared version from %d to %d", saved.Version, version)
	}
}
