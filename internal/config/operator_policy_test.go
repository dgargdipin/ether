package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestOperatorPolicySettings(t *testing.T) {
	dir := t.TempDir()
	original, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := original.Update(func(c *Config) error {
		c.Cache.Mode, c.Cache.Storage, c.Cache.PreloadEnabled = "adaptive", "shared", true
		c.Cache.Dir = filepath.Join(dir, "..", "owner-pool")
		c.SetCachePolicy(c.Cache)
		c.Extras.ResolverCommand = "owner-command"
		c.Extras.ResolverArgs = []string{"owner-arg"}
		c.Transcode.FFmpegPath, c.Transcode.FFprobePath = "owner-ffmpeg", "owner-ffprobe"
		c.Transcode.RTXVideo.ExecutablePath = "owner-nvenc"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(operatorpolicy.DisableEnv, "updates, downloads, cache.persistent, frontend:plex, external-commands")
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(`{"lock":{"server.friendlyName":"Managed","transcode.videoTranscoding":"off","database.driver":"sqlite"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(operatorpolicy.FileEnv, path)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	check := func(c Config) {
		t.Helper()
		cache := c.EffectiveCache()
		if c.Updates.Enabled || c.Updates.AutoUpdate || c.Downloads.Enabled || cache.Mode != "off" || cache.Storage != "local" || cache.Dir != filepath.Join(dir, "cache") || cache.PreloadEnabled || c.Frontends["plex"].Enabled {
			t.Fatalf("effective restrictions were not applied: updates %+v, downloads %+v, cache %+v, frontends %+v", c.Updates, c.Downloads, cache, c.Frontends)
		}
		if c.Extras.ResolverCommand != "" || len(c.Extras.ResolverArgs) != 0 || c.Transcode.FFmpegPath != "" || c.Transcode.FFprobePath != "" || c.Transcode.RTXVideo.ExecutablePath != "" {
			t.Fatal("custom executables remain effective")
		}
		if c.Server.FriendlyName != "Managed" || !c.Transcode.VideoTranscodingOff() || c.Database.Driver != DatabaseSQLite {
			t.Fatal("explicit settings locks were not applied")
		}
	}
	if err := s.Update(func(c *Config) error {
		c.Cache.Dir = "/elsewhere"
		return nil
	}); err == nil {
		t.Fatal("persistent cache policy accepted an alternate path")
	}
	check(s.Read())
	if err := s.Update(func(c *Config) error {
		c.Downloads.Enabled = true
		return nil
	}); !errors.As(err, new(*OperatorLockError)) {
		t.Fatalf("locked write: %v", err)
	}
	if err := s.Update(func(c *Config) error {
		c.Server.AllowRemoteConsole = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	check(reloaded)
	if !reloaded.Server.AllowRemoteConsole {
		t.Fatal("unlocked edit was lost")
	}
	if err := os.Unsetenv(operatorpolicy.FileEnv); err != nil {
		t.Fatal(err)
	}
	t.Setenv(operatorpolicy.DisableEnv, "")
	saved, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Server.FriendlyName == "Managed" || saved.Frontends != nil || !saved.Downloads.Enabled ||
		saved.Cache.Mode != "adaptive" || saved.EffectiveCache().Mode != "adaptive" || saved.Extras.ResolverCommand != "owner-command" {
		t.Fatalf("policy values escaped into saved settings: name=%q, frontends=%v, cache=%+v", saved.Server.FriendlyName, saved.Frontends, saved.Cache)
	}
}

func TestOperatorPolicyInvalidFiles(t *testing.T) {
	for _, raw := range []string{
		`{"disable":["updaets"]}`, `{"lock":{"cache.nonexistent":false}}`, `{"lock":{"cache.mode":"oops"}}`,
		`{"lock":{"downloads.enabled":"false"}}`, `{"disable":["updates"], "disable":[]}`, `{"unknown":[]}`, `null`,
	} {
		t.Run(raw, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "policy.json")
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(operatorpolicy.FileEnv, path)
			if _, err := Open(t.TempDir()); err == nil {
				t.Fatal("accepted invalid policy")
			}
		})
	}
	t.Setenv(operatorpolicy.FileEnv, filepath.Join(t.TempDir(), "missing.json"))
	if _, err := Open(t.TempDir()); err == nil {
		t.Fatal("accepted missing policy")
	}
}

func TestOperatorPolicySharedRefreshAndSave(t *testing.T) {
	ctx := context.Background()
	aDir, bDir := clusterNodes(t)
	owner, err := Open(aDir)
	if err != nil {
		t.Fatal(err)
	}
	backend := &memShared{}
	opts := SharedOptions{PollInterval: -1}
	if err := owner.AttachShared(ctx, backend, opts); err != nil {
		t.Fatal(err)
	}

	t.Setenv(operatorpolicy.DisableEnv, "updates")
	node, err := Open(bDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := node.AttachShared(ctx, backend, opts); err != nil {
		t.Fatal(err)
	}
	if node.Read().Updates.Enabled {
		t.Fatal("shared settings bypassed the instance policy on attach")
	}
	if err := node.Update(func(c *Config) error {
		c.Server.FriendlyName = "Cluster"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := owner.RefreshShared(ctx); err != nil {
		t.Fatal(err)
	}
	if c := owner.Read(); !c.Updates.Enabled || c.Server.FriendlyName != "Cluster" {
		t.Fatalf("cluster settings lost owner values: %+v", c.Updates)
	}
	if err := owner.Update(func(c *Config) error {
		c.Updates.AutoUpdate = false
		c.Server.FriendlyName = "Refreshed"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := node.RefreshShared(ctx); err != nil {
		t.Fatal(err)
	}
	if c := node.Read(); c.Updates.Enabled || c.Updates.AutoUpdate || c.Server.FriendlyName != "Refreshed" {
		t.Fatalf("cluster refresh bypassed policy: %+v", c.Updates)
	}
}

func TestOperatorPolicyRejectsDebridKindWrites(t *testing.T) {
	t.Setenv(operatorpolicy.DebridKindsEnv, "torbox")
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	save := func(kind string) error {
		return store.Update(func(c *Config) error {
			c.Debrid.Providers = append(c.Debrid.Providers, DebridProvider{Kind: kind})
			return nil
		})
	}
	err = save(DebridRealDebrid)
	var blocked *DebridKindPolicyError
	if !errors.As(err, &blocked) || blocked.Field() != "debrid.providers[0].kind" {
		t.Fatalf("save blocked kind: %v", err)
	}
	if err := save(DebridTorBox); err != nil {
		t.Fatalf("save allowed kind: %v", err)
	}
	if got := store.Read().Debrid.Providers; len(got) != 1 || got[0].Kind != DebridTorBox {
		t.Fatalf("saved providers: %+v", got)
	}
}

func TestPreferDirectVersionsEnvironmentLock(t *testing.T) {
	t.Setenv("ETHER_PREFER_DIRECT_VERSIONS", "only")
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Read().Resolver.PreferDirectVersions; got != "only" {
		t.Fatalf("preferDirectVersions = %q", got)
	}
	err = s.Update(func(c *Config) error {
		c.Resolver.PreferDirectVersions = "off"
		return nil
	})
	if !errors.As(err, new(*OperatorLockError)) {
		t.Fatalf("changing environment-owned setting returned %v", err)
	}
}

func TestServeArticlePrefixEnvironmentLock(t *testing.T) {
	const variable = "ETHER_USENET_SERVE_ARTICLE_PREFIX"
	t.Setenv(variable, "true")
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !s.Read().Usenet.ServeArticlePrefix {
		t.Fatal("serveArticlePrefix not set from the environment")
	}
	if got := s.EnvironmentLocks()["usenet.serveArticlePrefix"]; got != variable {
		t.Fatalf("console lock = %q, want %s", got, variable)
	}
	err = s.Update(func(c *Config) error {
		c.Usenet.ServeArticlePrefix = false
		return nil
	})
	if !errors.As(err, new(*OperatorLockError)) {
		t.Fatalf("changing environment-owned setting returned %v", err)
	}
	for raw, want := range map[string]bool{"on": true, " ON ": true, "1": true, "TRUE": true, "off": false, "Off": false, "0": false, "f": false} {
		t.Setenv(variable, raw)
		if s, err := Open(t.TempDir()); err != nil || s.Read().Usenet.ServeArticlePrefix != want {
			t.Fatalf("%s=%q: %v, want %v", variable, raw, err, want)
		}
	}
	t.Setenv(variable, "sometimes")
	if _, err := Open(t.TempDir()); err == nil || !strings.Contains(err.Error(), variable) {
		t.Fatalf("invalid %s accepted: %v", variable, err)
	}
	t.Setenv(variable, "")
	if s, err := Open(t.TempDir()); err != nil || s.Read().Usenet.ServeArticlePrefix || s.EnvironmentLock("usenet.serveArticlePrefix") != "" {
		t.Fatalf("unset: %v", err)
	}
}
