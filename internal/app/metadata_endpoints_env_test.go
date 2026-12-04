package app

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestWarnInvalidEnvMetadataEndpoints(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	t.Setenv(config.TMDBBaseURLEnv, "http://tmdb-cache.svc.cluster.local/3")
	t.Setenv(config.TVDBBaseURLEnv, "https://user:supersecret@tvdb.invalid/v4")
	t.Setenv(config.MDBListBaseURLEnv, "ftp://mdblist.invalid")
	t.Setenv(config.CinemetaURLEnv, "")

	warnInvalidEnvMetadataEndpoints(log)
	out := buf.String()
	if strings.Count(out, "level=WARN") != 2 {
		t.Fatalf("expected 2 warnings, got: %s", out)
	}
	if !strings.Contains(out, config.TVDBBaseURLEnv) || !strings.Contains(out, config.MDBListBaseURLEnv) {
		t.Fatalf("missing variable names in warnings: %s", out)
	}
	if strings.Contains(out, "supersecret") {
		t.Fatalf("warning leaked credentials: %s", out)
	}
}
