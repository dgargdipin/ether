package admin_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAdminsSignInAndPermissions(t *testing.T) {
	db := store.OpenTest(t)
	ctx := context.Background()
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	limiter, _ := identity.NewLoginLimiter(db, time.Minute, 100, 20, nil)
	adminsStore := admins.NewStore(db)
	auditLog := auditlog.NewStore(db)
	t.Cleanup(auditLog.Close)
	cfg := newStore(t, nil)
	h := admin.NewHandler(admin.Deps{
		Config: cfg, LocalIdentity: local, IdentityGrants: grants, IdentityLimiter: limiter,
		RefreshViewers: users.RefreshViewers, ActiveViewer: users.ActiveUser,
		Admins: adminsStore, AuditLog: auditLog,
		Extensions: map[string]http.Handler{
			"safety/policies":    policyRouter("PUT /{id}"),
			"livetv":             route.Leaf(policyRouter("PUT /policies/{id}")),
			"discovery":          policyRouter("POST /users/{id}/sync"),
			"metadata":           policyRouter("PUT /shows/{show}/users/{user}"),
			"stream-preferences": policyRouter("PUT /{user}"),
		},
		LocalOwnerConfigured: func(ctx context.Context) bool { x, err := users.Owner(ctx); return err == nil && x.PlexID == 0 },
	})
	setup := serve(h, req("POST", "/ether/api/setup/local", `{"username":"alice","password":"secret-pass1"}`))
	if setup.Code != 200 {
		t.Fatalf("setup: %d %s", setup.Code, setup.Body)
	}
	var tok struct {
		Token string `json:"token"`
	}
	decode(t, setup, &tok)
	owner := tok.Token

	sam, err := local.CreateViewer(ctx, "sam", "secret-pass2")
	if err != nil {
		t.Fatal(err)
	}
	if err := users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	as := func(token, method, path, body string) int {
		r := req(method, path, body)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return serve(h, r).Code
	}

	// A viewer who is not admins cannot sign in to the console.
	if res := serve(h, req("POST", "/ether/api/auth/local", `{"username":"sam","password":"secret-pass2"}`)); res.Code != 401 {
		t.Fatalf("viewer console sign-in: %d", res.Code)
	}

	// The owner creates an administrator role and gives it to Sam.
	r := req("POST", "/ether/api/admins/roles", `{"name":"Activity viewer","permissions":["viewers.view","logs.view"]}`)
	r.Header.Set("Authorization", "Bearer "+owner)
	res := serve(h, r)
	if res.Code != 200 {
		t.Fatalf("create role: %d %s", res.Code, res.Body)
	}
	var role admins.Role
	decode(t, res, &role)
	if code := as(owner, "PUT", "/ether/api/admins/members/"+itoa(sam), `{"roleId":`+itoa(role.ID)+`}`); code != 200 {
		t.Fatalf("add member: %d", code)
	}

	res = serve(h, req("POST", "/ether/api/auth/local", `{"username":"sam","password":"secret-pass2"}`))
	if res.Code != 200 {
		t.Fatalf("administrator console sign-in: %d %s", res.Code, res.Body)
	}
	decode(t, res, &tok)
	mod := tok.Token

	r = req("GET", "/ether/api/bootstrap", "")
	r.Header.Set("Authorization", "Bearer "+mod)
	var boot struct {
		Authenticated bool `json:"authenticated"`
		Admins        *struct {
			Name string      `json:"name"`
			Role admins.Role `json:"role"`
		} `json:"admins"`
	}
	decode(t, serve(h, r), &boot)
	if !boot.Authenticated || boot.Admins == nil || boot.Admins.Role.Name != "Activity viewer" {
		t.Fatalf("admins bootstrap: %+v", boot)
	}

	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/ether/api/audit-log", "", 200},
		{"GET", "/ether/api/config", "", 403},
		{"POST", "/ether/api/status/hwaccel/retest", `{}`, 403},
		{"GET", "/ether/api/status/database/compact", "", 403},
		{"PUT", "/ether/api/admins/members/" + itoa(sam), `{"roleId":` + itoa(role.ID) + `}`, 403},
		{"POST", "/ether/api/admins/roles", `{"name":"Mine","permissions":["server.manage"]}`, 403},
		// The owner's own account routes check their own sign-in, so a
		// administrator token is not even recognised there.
		{"GET", "/ether/api/me/identities", "", 401},
	} {
		if code := as(mod, tc.method, tc.path, tc.body); code != tc.want {
			t.Errorf("administrator %s %s = %d, want %d", tc.method, tc.path, code, tc.want)
		}
	}

	if code := as(owner, "PUT", "/ether/api/admins/roles/"+itoa(role.ID),
		`{"name":"Activity viewer","permissions":["viewers.manage","livetv.manage","library.manage","sources.manage","logs.view"]}`); code != 200 {
		t.Fatalf("edit role: %d", code)
	}
	if code := as(mod, "GET", "/ether/api/audit-log", ""); code != 401 {
		t.Fatalf("old token survived a role update: %d", code)
	}
	res = serve(h, req("POST", "/ether/api/auth/local", `{"username":"sam","password":"secret-pass2"}`))
	decode(t, res, &tok)
	mod = tok.Token
	parentOwner, err := users.Owner(ctx)
	if err != nil || parentOwner == nil {
		t.Fatalf("owner: %v, err %v", parentOwner, err)
	}
	otherAdmin, err := local.CreateViewer(ctx, "operator", "secret-pass3")
	if err != nil {
		t.Fatal(err)
	}
	ordinary, err := local.CreateViewer(ctx, "viewer", "secret-pass4")
	if err != nil {
		t.Fatal(err)
	}
	if err := users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	if code := as(owner, "PUT", "/ether/api/admins/members/"+itoa(otherAdmin), `{"roleId":`+itoa(role.ID)+`}`); code != 200 {
		t.Fatalf("add other administrator: %d", code)
	}
	for _, route := range []struct{ method, prefix, suffix string }{
		{"PUT", "/ether/api/safety/policies/", ""},
		{"PUT", "/ether/api/livetv/policies/", ""},
		{"POST", "/ether/api/discovery/users/", "/sync"},
		{"PUT", "/ether/api/metadata/shows/42/users/", ""},
		{"PUT", "/ether/api/stream-preferences/", ""},
	} {
		path := func(id int64) string { return route.prefix + itoa(id) + route.suffix }
		for _, protected := range []int64{parentOwner.ID, sam, otherAdmin} {
			if code := as(mod, route.method, path(protected), ""); code != http.StatusForbidden {
				t.Errorf("delegated write to protected viewer at %s = %d", path(protected), code)
			}
		}
		if code := as(mod, route.method, path(ordinary), ""); code != http.StatusNoContent {
			t.Errorf("delegated write to ordinary viewer at %s = %d", path(ordinary), code)
		}
		if code := as(owner, route.method, path(otherAdmin), ""); code != http.StatusNoContent {
			t.Errorf("owner write at %s = %d", path(otherAdmin), code)
		}
	}

	// An administrator grant is never an owner grant, and taking the role away ends
	// console access at once.
	if code := as(owner, "DELETE", "/ether/api/admins/members/"+itoa(sam), ""); code != 200 {
		t.Fatalf("remove member: %d", code)
	}
	if code := as(mod, "GET", "/ether/api/audit-log", ""); code != 401 {
		t.Fatalf("removed member still has access: %d", code)
	}

	auditLog.Close()
	// Administrator changes land in the audit log.
	page, err := auditLog.List(ctx, auditlog.Query{Categories: []string{auditlog.CategoryConsole}})
	if err != nil || len(page.Entries) < 3 {
		t.Fatalf("audit log: %+v %v", page.Entries, err)
	}
}

func policyRouter(pattern string) http.Handler {
	mux := &route.Mux{}
	mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return mux
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
