package logredact

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestUnwrapKeepsMaskingForSensitiveGroups(t *testing.T) {
	var buf bytes.Buffer
	leaf := slog.NewTextHandler(&buf, nil)
	grouped := Handler(leaf).WithGroup("token")

	unwrapped := Unwrap(grouped)
	slog.New(unwrapped).Info("grouped", "value", "hunter2")
	if out := buf.String(); strings.Contains(out, "hunter2") {
		t.Fatalf("Unwrap dropped sensitive-group masking: %q", out)
	}

	// A handler outside any sensitive group still unwraps to the leaf.
	if got := Unwrap(Handler(leaf)); got != slog.Handler(leaf) {
		t.Fatalf("Unwrap(plain) = %T, want leaf", got)
	}
}
