package app

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
)

func TestBuildPrivateEncoderSubscribesToLiveConfigUpdates(t *testing.T) {
	dir := t.TempDir()
	store, err := config.Open(dir)
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	if err := store.Update(func(c *config.Config) error {
		c.Transcode.HWAccel = "none"
		c.Transcode.TempDir = filepath.Join(dir, "transcode")
		return nil
	}); err != nil {
		t.Fatalf("store.Update initial: %v", err)
	}

	a := &App{
		opts: Options{DataDir: dir, Version: "test"},
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		cfg:  store,
		deployment: &deploymentRuntime{
			settings: clusterconfig.Deployment{
				Roles:    config.NodeRoles{config.RoleTranscode},
				Capacity: 2,
			},
		},
	}
	t.Cleanup(func() {
		for i := len(a.closers) - 1; i >= 0; i-- {
			a.closers[i]()
		}
	})

	if err := a.buildPrivateEncoder(store.Read()); err != nil {
		t.Fatalf("buildPrivateEncoder: %v", err)
	}
	if a.deployment.encoder == nil {
		t.Fatal("expected private encoder manager")
	}

	// Changing ffmpegPath to a nonexistent binary via config.Store must reach
	// the private encoder live and surface the detection failure without restart.
	if err := store.Update(func(c *config.Config) error {
		c.Transcode.FFmpegPath = filepath.Join(dir, "missing-ffmpeg-live")
		return nil
	}); err != nil {
		t.Fatalf("store.Update updated: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cap := a.deployment.encoder.Capability()
		if !cap.Testing && (strings.Contains(cap.Reason, "missing-ffmpeg-live") || strings.Contains(cap.Notice, "missing-ffmpeg-live")) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("private encoder did not observe live config update; capability=%+v", a.deployment.encoder.Capability())
}
