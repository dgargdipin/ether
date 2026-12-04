package plex

import (
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestOperatorPolicyPlex(t *testing.T) {
	t.Setenv(operatorpolicy.DisableEnv, "downloads,updates")
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(func(d *testServerDeps) { setDepsConfig(d, cfg.Read) })
	root := f.request(t, "GET", "/", nil).Body.String()
	if strings.Contains(root, "offlineTranscode") || strings.Contains(root, `allowSync="1"`) {
		t.Fatal("Plex advertised offline downloads")
	}
	for _, entry := range []struct{ method, path string }{
		{"GET", "/sync"},
		{"POST", "/downloadQueue"},
		{"GET", "/library/parts/1/1/movie.mkv?download=%2B001"},
		{"PUT", "/updater/check"},
		{"PUT", "/updater/apply"},
	} {
		rec := f.request(t, entry.method, entry.path, nil)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "operator_policy") {
			t.Errorf("%s %s: %d %s", entry.method, entry.path, rec.Code, rec.Body)
		}
	}
}
