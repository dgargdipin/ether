package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

// The startup guardrail.
//
// A server listens with its real handlers in the same work on a library of
// any size, and runs no FFmpeg first. These tests start a server on a
// library and on one ten times its size, from the open database to the
// moment its handlers take requests, and count what it did: the pages and
// runs of every statement, and every FFmpeg and FFprobe it started. Never
// time.
//
// Work that grows with the library belongs after the server listens: in a
// worker that waits for listening (App.listening), in an online upgrade
// chunk (store/online_upgrade.go), or on first use. FFmpeg probes run after
// listening too (transcode.WithDeferredDetection).

// startupFFmpeg writes executables that stand in for FFmpeg and FFprobe:
// each records that it ran and fails. It returns the directory and the
// record.
func startupFFmpeg(t *testing.T) (dir, record string) {
	t.Helper()
	dir = t.TempDir()
	record = filepath.Join(dir, "runs.log")
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		script := fmt.Sprintf("#!/bin/sh\necho \"%s $*\" >> %q\nexit 1\n", name, record)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir, record
}

func ffmpegRuns(t *testing.T, record string) []string {
	t.Helper()
	data, err := os.ReadFile(record)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// startupGuardIndexer is a configured source whose stored feed evidence
// predates the current feed generation, so the availability upgrade has
// rows to rekey in proportion to the library.
var startupGuardIndexer = config.Indexer{ID: "guard", Name: "Guard", URL: "http://indexer.invalid", APIKey: "key", Enabled: true}

// seedLegacyFeedEvidence stores feed evidence under the generation an
// earlier release wrote, without the upgrade marker.
func seedLegacyFeedEvidence(t *testing.T, dir string, scale int) {
	t.Helper()
	ctx := context.Background()
	db, _, err := store.OpenWith(ctx, store.Options{DataDir: dir, Logger: quietLog(), DeferPlannerStats: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	upgrade := newznab.FeedGenerationUpgrades([]config.Indexer{startupGuardIndexer})[0]
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM availability_feed_generation_upgrades`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO availability_feeds(source_id,generation) VALUES(?,?)`, upgrade.SourceID, upgrade.Previous); err != nil {
		t.Fatal(err)
	}
	item, err := tx.PrepareContext(ctx, `INSERT INTO availability_feed_items(id,source_id,generation,match_title,payload,seen_at) VALUES(?,?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	for n := range 2000 * scale {
		if _, err := item.ExecContext(ctx, fmt.Sprintf("item-%07d", n), upgrade.SourceID, upgrade.Previous, fmt.Sprintf("title %d", n), `{}`, 1700000000+n); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// startupGuardLibrary is a data directory holding scale units of library,
// configured to run the stand-in FFmpeg from ffmpegDir.
func startupGuardLibrary(t *testing.T, scale int, ffmpegDir string) string {
	t.Helper()
	// The upgrade guardrail's library, on the current schema: upgrades
	// belong to that guardrail, this one is a server restarting.
	dir := t.TempDir()
	ctx := context.Background()
	db, _, err := store.OpenWith(ctx, store.Options{DataDir: dir, Logger: quietLog(), DeferPlannerStats: true})
	if err != nil {
		t.Fatal(err)
	}
	seedBeta7Library(t, db, scale)
	if _, err := db.ExecContext(ctx, `PRAGMA analysis_limit=0; ANALYZE;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	seedLegacyFeedEvidence(t, dir, scale)
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Transcode.FFmpegPath = filepath.Join(ffmpegDir, "ffmpeg")
		c.Transcode.FFprobePath = filepath.Join(ffmpegDir, "ffprobe")
		c.Server.BindAddress = "127.0.0.1"
		c.Indexers = []config.Indexer{startupGuardIndexer}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return dir
}

type startupWork struct {
	statements map[string]store.SQLiteStatementWork
	ffmpeg     []string
}

// startServer starts the server in dir and returns what it did from the
// open database to listening with its real handlers. measure leaves the
// first start of a library uncounted: it seeds and upgrades once.
func startServer(t *testing.T, dir, record string, measure bool) (startupWork, *App, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ether.db")
	stop := func() {}
	if measure {
		stop = store.AccountSQLiteWork(path)
	}
	var work startupWork
	front := newFrontDoor(startup.NewTracker("test", nil), quietLog())
	server := readNodeFacts(dir, os.Getenv).Server
	server.Port, server.ConsolePort, server.BindAddress = 0, 0, "127.0.0.1"
	if err := front.bind(server, false); err != nil {
		t.Fatal(err)
	}
	a, err := New(ctx, Options{DataDir: dir, Logger: quietLog(), front: front, fixtureEphemeralFrontendPorts: true,
		fixtureBeforeListening: func() {
			// Read before anything held for listening is released.
			work.statements = statementShapes(store.SQLiteWork(path))
			work.ffmpeg = ffmpegRuns(t, record)
			stop()
		}})
	if err != nil {
		cancel()
		front.close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-a.listening.channel():
	case err := <-done:
		t.Fatalf("the server stopped before it listened: %v", err)
	}
	return work, a, func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		a.Close()
		front.close()
	}
}

func startupWorkBeforeListening(t *testing.T, scale int) startupWork {
	t.Helper()
	ffmpegDir, record := startupFFmpeg(t)
	dir := startupGuardLibrary(t, scale, ffmpegDir)
	_, _, stop := startServer(t, dir, record, false)
	stop()
	work, a, stop := startServer(t, dir, record, true)
	defer stop()
	if len(work.statements) == 0 {
		t.Fatalf("size %d: no work was counted before listening", scale)
	}
	// What was held for listening runs afterwards: the availability
	// upgrade, and FFmpeg's probes.
	for {
		done, err := availability.FeedPolicyMigrated(t.Context(), a.db)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		select {
		case <-t.Context().Done():
			t.Fatal("the availability upgrade did not finish after listening")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if a.transcoder == nil {
		t.Fatal("no transcoder was built on the stand-in FFmpeg")
	}
	a.transcoder.StartHardwareDetection()
	for !a.transcoder.HardwareDetected() {
		select {
		case <-t.Context().Done():
			t.Fatal("graphics detection did not finish after listening")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if len(ffmpegRuns(t, record)) == 0 {
		t.Fatal("FFmpeg was never probed after listening")
	}
	return work
}

func TestStartupBeforeListeningIsConstant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in FFmpeg is a shell script")
	}
	small := startupWorkBeforeListening(t, 1)
	large := startupWorkBeforeListening(t, 10)
	for _, w := range []startupWork{small, large} {
		// The health monitor asks this beside the start, on a connection of
		// its own. It costs one load of the schema whatever the library's
		// size, and can fall before listening in one run and after it in
		// the other.
		delete(w.statements, "SELECT 0 FROM sqlite_schema LIMIT 0")
		if len(w.ffmpeg) != 0 {
			t.Errorf("startup ran FFmpeg before the server listened:\n%s", strings.Join(w.ffmpeg, "\n"))
		}
	}
	t.Logf("before listening: %d pages in %d statements on the small library, %d pages in %d statements on one ten times its size",
		totalPages(small.statements), len(small.statements), totalPages(large.statements), len(large.statements))
	if grown := upgradeWorkGrowth(small.statements, large.statements); len(grown) != 0 {
		t.Fatalf("startup did more work before listening on a larger library. Move it after listening "+
			"(App.listening, an online upgrade chunk, or first use):\n%s", strings.Join(grown, "\n"))
	}
}
