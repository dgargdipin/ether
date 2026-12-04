package app

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
)

// The console buffer always enables Debug, so the real logger stack reports
// Debug as enabled at Info level; the store gate must follow the sink level.
func TestStoreDebugTimingFollowsConfiguredLevelWithRealLogStack(t *testing.T) {
	prev := slog.Default()
	defer slog.SetDefault(prev)
	defer debuggate.Set(nil)

	for _, tc := range []struct {
		level slog.Level
		want  bool
	}{{slog.LevelInfo, false}, {slog.LevelDebug, true}} {
		var out bytes.Buffer
		base := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: tc.level}))
		stack := newLogStack(base, admin.NewLogBuffer(100), stats.NewSessionLogSink())
		slog.SetDefault(stack)
		debuggate.Set(func(ctx context.Context) bool { return base.Handler().Enabled(ctx, slog.LevelDebug) })

		if !stack.Enabled(context.Background(), slog.LevelDebug) {
			t.Fatal("precondition: the stack's buffer should enable Debug at any level")
		}
		if got := store.DebugTimingEnabled(context.Background()); got != tc.want {
			t.Fatalf("level %v: DebugTimingEnabled = %v, want %v", tc.level, got, tc.want)
		}
	}
}

// A credential logged under a credential-named group must be masked in every
// sink behind the stack: the console buffer, the per-play sink and the base.
func TestLogStackMasksSensitiveGroupsInEverySink(t *testing.T) {
	var out bytes.Buffer
	base := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logs := admin.NewLogBuffer(100)
	db := store.OpenTest(t)
	service := stats.New(db, stats.Options{})
	t.Cleanup(func() {
		if err := service.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	playLogs := stats.NewSessionLogSink()
	service.AttachLogSink(playLogs)
	stack := newLogStack(base, logs, playLogs)

	const secret = "hunter2-group-secret"
	stack.With("session", "redaction-test").WithGroup("token").Info("grouped", "value", secret)
	stack.With("session", "redaction-test").WithGroup("token").With("pre", secret).Info("grouped with attrs", "value", secret)
	stack.With("session", "redaction-test").Info("nested", slog.Group("token", slog.String("value", secret)))

	if strings.Contains(out.String(), secret) {
		t.Fatalf("base sink leaked the credential: %q", out.String())
	}
	for _, e := range logs.Entries(0, "", "") {
		for k, v := range e.Attrs {
			if strings.Contains(v, secret) {
				t.Fatalf("log buffer leaked the credential in %s=%q", k, v)
			}
		}
	}
	if err := service.FlushTimeline(t.Context()); err != nil {
		t.Fatal(err)
	}
	var rows, leaked int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*), COUNT(CASE WHEN detail LIKE ? THEN 1 END)
FROM stats_play_timeline WHERE play_id = ?`, "%"+secret+"%", "redaction-test").Scan(&rows, &leaked); err != nil {
		t.Fatal(err)
	}
	if rows != 3 || leaked != 0 {
		t.Fatalf("session sink recorded %d entries and leaked %d credentials", rows, leaked)
	}
}

// A base logger already inside a credential-named group must not let its
// credentials reach the other sinks through the fan-out.
func TestLogStackMasksGroupedBaseInEverySink(t *testing.T) {
	var out bytes.Buffer
	leaf := slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})
	base := slog.New(logredact.Handler(leaf).WithGroup("token"))
	logs := admin.NewLogBuffer(100)
	stack := newLogStack(base, logs, stats.NewSessionLogSink())

	const secret = "hunter2-base-secret"
	stack.Info("grouped base", "value", secret)

	if strings.Contains(out.String(), secret) {
		t.Fatalf("base sink leaked the credential: %q", out.String())
	}
	for _, e := range logs.Entries(0, "", "") {
		for k, v := range e.Attrs {
			if strings.Contains(v, secret) {
				t.Fatalf("log buffer leaked the credential in %s=%q", k, v)
			}
		}
	}
}
