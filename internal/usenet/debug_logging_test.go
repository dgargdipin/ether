package usenet

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestDebugLoggingObservabilityAndCredentialRedaction(t *testing.T) {
	const secretUser = "super-secret-nntp-user"
	const secretPass = "super-secret-nntp-pass"

	primary := nntptest.Start(t, nntptest.Options{
		Username: secretUser,
		Password: secretPass,
		TLS:      true,
	})
	backfill := nntptest.Start(t, nntptest.Options{
		Username: secretUser,
		Password: secretPass,
	})

	if _, err := backfill.AddYenc("a1@example", []byte("hello-world-1"), yenc.EncodeOptions{Name: "a1.bin"}); err != nil {
		t.Fatalf("AddYenc a1: %v", err)
	}
	if _, err := backfill.AddYenc("a2@example", []byte("hello-world-2"), yenc.EncodeOptions{Name: "a2.bin"}); err != nil {
		t.Fatalf("AddYenc a2: %v", err)
	}
	if _, err := backfill.AddYenc("a3@example", []byte("hello-world-3"), yenc.EncodeOptions{Name: "a3.bin"}); err != nil {
		t.Fatalf("AddYenc a3: %v", err)
	}

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	p1 := primary.Provider("primary", 2)
	p1.Priority = 1
	p2 := backfill.Provider("backfill", 2)
	p2.Priority = 2
	p2.Backfill = true

	f := New([]config.UsenetProvider{p1, p2}, Options{
		Logger:        logger,
		MinIdle:       -1,
		KeepAlive:     -1,
		TraceProtocol: true,
		TLSConfig:     primary.ClientTLSConfig(),
	})
	defer f.Close()

	// Update TLSConfig to trust backfill too? Both nntptest servers use the same
	// generated root/cert or separate ones? Let's check: if separate, disable TLS on backfill
	// or use primary's TLSConfig only if shared. Let's check with plain TCP on backfill if needed.
	ctx := context.Background()
	res, err := f.StatMany(ctx, []string{"a1@example", "a2@example"})
	if err != nil {
		t.Fatalf("StatMany: %v", err)
	}
	if !res["a1@example"] || !res["a2@example"] {
		t.Fatalf("unexpected StatMany result: %v", res)
	}

	data, err := f.Body(ctx, "a3@example", nil, core.PriorityLive)
	if err != nil {
		t.Fatalf("Body: %v", err)
	}
	if string(data) != "hello-world-3" {
		t.Fatalf("Body = %q, want hello-world-3", data)
	}

	out := logBuf.String()
	for _, want := range []string{
		"usenet: connection dialed",
		"usenet: stat batch",
		"usenet: provider failover",
		"usenet: body fetched",
		"nntp command",
		"nntp status",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected debug log %q in output:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, "usenet: body fetched") {
			continue
		}
		for _, field := range []string{"provider=", "pool_wait="} {
			if !strings.Contains(line, field) {
				t.Errorf("body fetched log missing %s:\n%s", field, line)
			}
		}
	}
	for _, secret := range []string{secretUser, secretPass, "a1@example", "a2@example", "a3@example", p1.Host, p2.Host} {
		if strings.Contains(out, secret) {
			t.Fatalf("debug log leaked sensitive or source-identifying value %q:\n%s", secret, out)
		}
	}
}

func TestUsenetDebugLoggingFollowsConfiguredLevelGate(t *testing.T) {
	defer debuggate.Set(nil)
	srv := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	if _, err := srv.AddYenc("g1@example", []byte("gate-body"), yenc.EncodeOptions{Name: "g1.bin"}); err != nil {
		t.Fatal(err)
	}
	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f := New([]config.UsenetProvider{srv.Provider("p", 2)}, Options{
		Logger: logger, MinIdle: -1, KeepAlive: -1, TraceProtocol: true,
	})
	defer f.Close()
	ctx := context.Background()

	debuggate.Set(func(context.Context) bool { return false })
	if _, err := f.StatMany(ctx, []string{"g1@example"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Body(ctx, "g1@example", nil, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{"usenet: connection dialed", "usenet: stat batch", "usenet: body fetched", "nntp command", "nntp status"} {
		if strings.Contains(logBuf.String(), msg) {
			t.Fatalf("debug record %q built with the configured level at Info:\n%s", msg, logBuf.String())
		}
	}

	debuggate.Set(func(context.Context) bool { return true })
	if _, err := f.StatMany(ctx, []string{"g1@example"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logBuf.String(), "usenet: stat batch") {
		t.Fatalf("expected stat batch debug record at configured Debug:\n%s", logBuf.String())
	}
}
