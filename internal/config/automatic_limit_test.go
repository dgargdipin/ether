package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFormerDefaultEncoderLimitBecomesAutomaticOnce(t *testing.T) {
	for _, tc := range []struct {
		name, stored, previous string
		want                   int
	}{
		{"former default", `{"transcode":{"maxTranscodes":2}}`, "", AutomaticTranscodes},
		{"never saved", `{"transcode":{}}`, "", AutomaticTranscodes},
		{"owner's number", `{"transcode":{"maxTranscodes":4}}`, "", 4},
		{"no limit", `{"transcode":{"maxTranscodes":0}}`, "", 0},
		{"2 chosen instead of another number", `{"transcode":{"maxTranscodes":2}}`, `{"transcode":{"maxTranscodes":5}}`, 2},
		{"2 before and after another change", `{"transcode":{"maxTranscodes":2}}`, `{"transcode":{"maxTranscodes":2}}`, AutomaticTranscodes},
		{"2 chosen after the update", `{"transcode":{"maxTranscodes":2,"automaticLimitMigrated":true}}`, "", 2},
		{"automatic saved as two", `{"transcode":{"maxTranscodes":2,"automaticLimitMigrated":true,"automaticEncoderLimit":true}}`, "", AutomaticTranscodes},
		{"beta 9 edit while on automatic", `{"transcode":{"maxTranscodes":2}}`, `{"transcode":{"maxTranscodes":2,"automaticLimitMigrated":true,"automaticEncoderLimit":true}}`, AutomaticTranscodes},
		{"beta 9 edit while on manual two", `{"transcode":{"maxTranscodes":2}}`, `{"transcode":{"maxTranscodes":2,"automaticLimitMigrated":true}}`, 2},
		{"beta 9 sets unlimited", `{"transcode":{"maxTranscodes":0}}`, `{"transcode":{"maxTranscodes":2,"automaticLimitMigrated":true,"automaticEncoderLimit":true}}`, 0},
		{"damaged earlier copy", `{"transcode":{"maxTranscodes":2}}`, `{`, AutomaticTranscodes},
	} {
		cfg, _, err := decodeStartupConfig(Defaults(t.TempDir()), []byte(tc.stored), []byte(tc.previous))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if cfg.Transcode.MaxTranscodes != tc.want || !cfg.Transcode.AutomaticLimitMigrated {
			t.Errorf("%s: limit %d (migrated %v), want %d", tc.name, cfg.Transcode.MaxTranscodes, cfg.Transcode.AutomaticLimitMigrated, tc.want)
		}
	}
	if d := Defaults(t.TempDir()); d.Transcode.MaxTranscodes != AutomaticTranscodes {
		t.Fatalf("new installs start with %d", d.Transcode.MaxTranscodes)
	}
}

func TestEncoderLimitEnvironment(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{{"automatic", AutomaticTranscodes}, {"2", 2}, {"0", 0}} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv(MaxTranscodesEnv, tc.raw)
			s, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Read().Transcode.MaxTranscodes; got != tc.want {
				t.Fatalf("effective encoder limit %d, want %d", got, tc.want)
			}
			if got := s.EnvironmentLock("transcode.maxTranscodes"); got != MaxTranscodesEnv {
				t.Fatalf("environment lock %q, want %q", got, MaxTranscodesEnv)
			}
			if err := s.Update(func(c *Config) error {
				c.Server.FriendlyName = "Encoder limit fixture"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			assertStoredEncoderLimit(t, s.Path(), 2, true)
		})
	}
	for _, raw := range []string{"-2", "wide open", "2.5"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(MaxTranscodesEnv, raw)
			if _, err := Open(t.TempDir()); err == nil || !strings.Contains(err.Error(), MaxTranscodesEnv) {
				t.Fatalf("bad encoder limit %q: %v", raw, err)
			}
		})
	}
}

func assertStoredEncoderLimit(t *testing.T, path string, want int, automatic bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var disk struct {
		Transcode struct {
			MaxTranscodes         int  `json:"maxTranscodes"`
			AutomaticEncoderLimit bool `json:"automaticEncoderLimit"`
		} `json:"transcode"`
	}
	if err := json.Unmarshal(b, &disk); err != nil {
		t.Fatal(err)
	}
	if got := disk.Transcode; got.MaxTranscodes != want || got.AutomaticEncoderLimit != automatic {
		t.Fatalf("stored limit = %d, automatic = %v, want %d, %v", got.MaxTranscodes, got.AutomaticEncoderLimit, want, automatic)
	}
}

func TestEncoderLimitMigrationSurvivesReopenAndUnrelatedSave(t *testing.T) {
	t.Setenv(MaxTranscodesEnv, "")
	for _, tc := range []struct {
		name, stored, previous string
		want                   int
	}{
		{"untouched two", `{"transcode":{"maxTranscodes":2}}`, "", AutomaticTranscodes},
		{"first Automatic build", `{"transcode":{"maxTranscodes":-1,"automaticLimitMigrated":true}}`, "", AutomaticTranscodes},
		{"pinned two", `{"transcode":{"maxTranscodes":2}}`, `{"transcode":{"maxTranscodes":4}}`, 2},
		{"unlimited", `{"transcode":{"maxTranscodes":0}}`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(tc.stored), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.previous != "" {
				if err := os.WriteFile(filepath.Join(dir, previousSettingsFile), []byte(tc.previous), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				store, err := Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				got := store.Read().Transcode
				if got.MaxTranscodes != tc.want || !got.AutomaticLimitMigrated {
					t.Fatalf("limit %d (migrated %v), want %d", got.MaxTranscodes, got.AutomaticLimitMigrated, tc.want)
				}
				diskLimit := tc.want
				if tc.want == AutomaticTranscodes {
					diskLimit = 2
				}
				assertStoredEncoderLimit(t, store.Path(), diskLimit, tc.want == AutomaticTranscodes)
				snapshot, err := Read(dir)
				if err != nil || snapshot.Transcode.MaxTranscodes != tc.want {
					t.Fatalf("read-only limit %d: %v", snapshot.Transcode.MaxTranscodes, err)
				}
				if err := store.Update(func(c *Config) error {
					c.Server.FriendlyName = "Encoder limit fixture"
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
