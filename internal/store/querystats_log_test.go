package store

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
)

func TestSlowQueryLoggingGatedAndFingerprinted(t *testing.T) {
	rawSQL := "SELECT secret_token FROM owners WHERE email = 'alice@example.com'"

	t.Run("debug off emits nothing and skips timing gate", func(t *testing.T) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
		defer slog.SetDefault(prev)

		if storeDebugEnabled(context.Background()) {
			t.Fatal("storeDebugEnabled should be false at Info level")
		}
		logSlowQuery(context.Background(), "query", rawSQL, 250*time.Millisecond)
		logSlowTxBegin(context.Background(), 250*time.Millisecond)
		if buf.Len() != 0 {
			t.Fatalf("expected no debug output at Info level, got %q", buf.String())
		}
	})

	t.Run("debug on logs verb and hash without raw SQL", func(t *testing.T) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		defer slog.SetDefault(prev)

		if !storeDebugEnabled(context.Background()) {
			t.Fatal("storeDebugEnabled should be true at Debug level")
		}
		logSlowQuery(context.Background(), "query", rawSQL, 250*time.Millisecond)
		out := buf.String()
		if !strings.Contains(out, "sql_op=SELECT") || !strings.Contains(out, "sql_hash=") {
			t.Fatalf("expected sql_op and sql_hash in log output, got %q", out)
		}
		if strings.Contains(out, "secret_token") || strings.Contains(out, "alice@example.com") {
			t.Fatalf("raw SQL leaked into debug log: %q", out)
		}
	})
}

func TestSQLFingerprintVerbAllowlist(t *testing.T) {
	cases := map[string]string{
		"select 1":                      "SELECT",
		"  (SELECT 1) UNION (SELECT 2)": "SELECT",
		"WITH x AS (SELECT 1) SELECT 1": "WITH",
		"alice@example.com":             "OTHER",
		"secret_token=abc":              "OTHER",
		"":                              "OTHER",
	}
	for q, want := range cases {
		if got, _ := sqlFingerprint(q); got != want {
			t.Errorf("sqlFingerprint(%q) verb = %q, want %q", q, got, want)
		}
	}
}

func TestDebugGateOverridesDefaultLogger(t *testing.T) {
	prev := slog.Default()
	defer slog.SetDefault(prev)
	defer debuggate.Set(nil)
	// Default logger enables Debug (as the console buffer does) ...
	slog.SetDefault(slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if !DebugTimingEnabled(context.Background()) {
		t.Fatal("without a gate the default logger decides")
	}
	// ... but the installed gate says no sink wants it.
	debuggate.Set(func(context.Context) bool { return false })
	if DebugTimingEnabled(context.Background()) {
		t.Fatal("gate must override the default logger")
	}
}
