package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestOperatorPolicyDisablesItemDownloads(t *testing.T) {
	t.Setenv(operatorpolicy.DisableEnv, "downloads")
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	host := frontend.Host{
		HostConfig: cfg.Read,
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, _ string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1, IsOwner: true}, nil
		}},
	}
	for _, surface := range []struct {
		prefix string
		mount  func(context.Context, frontend.Host) (frontend.Instance, error)
	}{
		{"", (Jellyfin{MachineID: "test"}).Mount},
		{"/emby", (Emby{MachineID: "test"}).Mount},
	} {
		instance, err := surface.mount(context.Background(), host)
		if err != nil {
			t.Fatal(err)
		}
		defer instance.Close(context.Background())
		for _, alias := range []string{"Download", "File"} {
			for _, method := range []string{"GET", "HEAD"} {
				rec := httptest.NewRecorder()
				path := surface.prefix + "/Items/0/" + alias + "?api_key=owner"
				instance.Handler().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
				if rec.Code != http.StatusForbidden || (method == "GET" && !strings.Contains(rec.Body.String(), "operator_policy")) {
					t.Errorf("%s %s: %d %s", method, path, rec.Code, rec.Body)
				}
			}
		}
	}
}
