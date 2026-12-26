package admin_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestOpenAPITokenScopes(t *testing.T) {
	const specPath = "/ether/api/openapi.json"
	ctx := t.Context()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(db)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := local.CreateOwner(ctx, "owner", "owner test password")
	if err != nil {
		t.Fatal(err)
	}
	if err := users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(db, users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.SetupComplete = true
	})
	h := admin.NewHandler(admin.Deps{
		Config: cfg, IdentityGrants: grants, ActiveViewer: users.ActiveUser,
		IsOwnerToken: storedOwner(cfg),
	})
	if rec := serve(h, req(http.MethodGet, specPath, "")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated reference returned %d", rec.Code)
	}

	type operation struct {
		Parameters []struct {
			Name   string
			Schema struct{ Enum []string }
		}
	}
	for _, scope := range []string{"", identity.ScopeRead, identity.ScopeFull} {
		t.Run("scope="+scope, func(t *testing.T) {
			var spec struct {
				Paths map[string]map[string]operation
			}
			r := req(http.MethodGet, specPath, "")
			switch scope {
			case "":
				r.Header.Set("X-Plex-Token", ownerToken)
			case identity.ScopeRead, identity.ScopeFull:
				token, _, err := grants.IssueOwnerAPI(ctx, owner, "reference", scope, time.Now().Add(time.Hour))
				if err != nil {
					t.Fatal(err)
				}
				if scope == identity.ScopeRead {
					r.Header.Set("Authorization", "Bearer "+token)
				} else {
					r.Header.Set("X-Ether-Admin-Token", token)
				}
			}
			rec := serve(h, r)
			if rec.Code != http.StatusOK {
				t.Fatalf("reference returned %d", rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			decode(t, rec, &spec)
			if _, ok := spec.Paths[specPath]["get"]; !ok {
				t.Fatal("reference download is missing")
			}
			_, managesTokens := spec.Paths["/ether/api/owner-api-tokens"]["get"]
			if want := scope == ""; managesTokens != want {
				t.Errorf("token management listed = %v, want %v", managesTokens, want)
			}
			_, patchesConfig := spec.Paths["/ether/api/config/{section}"]["patch"]
			if want := scope != identity.ScopeRead; patchesConfig != want {
				t.Errorf("config PATCH listed = %v, want %v", patchesConfig, want)
			}

			operations := []struct {
				method, path, parameter, value string
				want                           bool
			}{
				{"get", "/api/status/{name}", "name", "catalog", true},
				{"get", "/api/status/{name}", "name", "hwaccel", scope == identity.ScopeFull},
				{"get", "/api/config/{section}", "section", "transcode", scope == identity.ScopeFull},
				{"patch", "/api/config/{section}", "section", "transcode", false},
				{"patch", "/api/config/{section}", "section", "quality", scope == identity.ScopeFull},
				{"get", "/api/config/{section}", "section", "usenet", false},
			}
			if scope == "" {
				return // Console access does not use the token policy.
			}
			for _, tc := range operations {
				listed := false
				for _, param := range spec.Paths["/ether"+tc.path][tc.method].Parameters {
					if param.Name != tc.parameter {
						continue
					}
					for _, value := range param.Schema.Enum {
						listed = listed || value == tc.value
					}
				}
				if listed != tc.want {
					t.Errorf("%s %s (%s) listed = %v, want %v", tc.method, tc.path, tc.value, listed, tc.want)
				}
			}
		})
	}
}
