package admins

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	_ "github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRoleAllows(t *testing.T) {
	mod := Role{Permissions: []string{"viewers.view", "activity.control", "library.manage", "logs.view"}}
	co := Role{FullAccess: true}
	cases := []struct {
		role         Role
		method, path string
		want         bool
	}{
		{mod, "GET", "/api/bootstrap", true},
		{mod, "GET", "/api/viewers", true},
		{mod, "GET", "/api/status", true},
		{mod, "GET", "/api/libraries", true},
		{Role{Permissions: []string{"library.view"}}, "PUT", "/api/collections/{id}/favorite", true},
		{Role{Permissions: []string{"activity.view"}}, "PUT", "/api/collections/{id}/favorite", false},
		{mod, "DELETE", "/api/viewers/7", false},
		{mod, "POST", "/api/activity/sessions/abc/stop", true},
		{mod, "GET", "/api/config/server", false},
		{mod, "GET", "/api/audit-log", true},
		{mod, "DELETE", "/api/logs", false},
		{mod, "GET", "/api/admins", false},
		{mod, "GET", "/api/unknown-area", false},
		{mod, "POST", "/api/viewers/preview", false},
		{co, "PUT", "/api/config/server", false},
		{co, "PUT", "/api/plex-servers/{id}", false},
		{co, "GET", "/api/admin/prerolls/{id}/preview", false},
		{co, "GET", "/api/unknown-area", false},
		{co, "DELETE", "/api/auth/lockouts", false},
		{co, "GET", "/api/me/identities", false},
		{co, "POST", "/api/setup/finish", false},
		{co, "POST", "/api/plugins/install", false},
		{co, "POST", "/api/plugins/{id}/enable", false},
		{co, "POST", "/api/plugins/{id}/disable", true},
		{mod, "GET", "/ether/api/viewers", false},
		{co, "GET", "/api/cache/vault/releases", true},
		{co, "GET", "/api/cache/vault/fetches", false},
	}
	for _, tc := range cases {
		if got := tc.role.Allows(tc.method, tc.path); got != tc.want {
			t.Errorf("co=%v %s %s = %v, want %v", tc.role.FullAccess, tc.method, tc.path, got, tc.want)
		}
	}
}

func TestCanGrant(t *testing.T) {
	mod := Role{Permissions: []string{"viewers.manage", "admins.manage"}}
	if !CanGrant(mod, false, Role{Permissions: []string{"viewers.view"}}) {
		t.Fatal("a manager may hand out what they hold")
	}
	if CanGrant(mod, false, Role{Permissions: []string{"server.manage"}}) {
		t.Fatal("a manager may not hand out more than they hold")
	}
	if CanGrant(Role{FullAccess: true}, false, Role{FullAccess: true}) {
		t.Fatal("only the owner hands out full-access")
	}
	if !CanGrant(Role{}, true, Role{FullAccess: true}) {
		t.Fatal("the owner may hand out anything")
	}
}

func TestNormalize(t *testing.T) {
	r, err := Normalize(Role{Name: "  Viewer access ", Color: "#AA00ff", Permissions: []string{"library.manage", "nope", "library.manage", "activity.control", "activity.view"}})
	want := []string{"activity.control", "activity.view", "library.manage", "library.view"}
	if err != nil || r.Name != "Viewer access" || !slices.Equal(r.Permissions, want) {
		t.Fatalf("normalize: %+v %v", r, err)
	}
	if _, err := Normalize(Role{Name: ""}); !errors.Is(err, ErrInvalid) {
		t.Fatal("a name is required")
	}
	if _, err := Normalize(Role{Name: "x", Color: "red"}); !errors.Is(err, ErrInvalid) {
		t.Fatal("colour must be #rrggbb")
	}
	if r, _ := Normalize(Role{Name: "Co", FullAccess: true, Permissions: []string{"viewers.view"}}); len(r.Permissions) != 0 {
		t.Fatal("a full-access role stores no list")
	}
}

func TestStoreRolesAndMembers(t *testing.T) {
	ctx := context.Background()
	s := NewStore(store.OpenTest(t))
	mods, err := s.SaveRole(ctx, Role{Name: "Viewer access", Permissions: []string{"viewers.view"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetMember(ctx, 5, mods.ID); err != nil {
		t.Fatal(err)
	}
	role, err := s.RoleOf(ctx, 5)
	if err != nil || role.Name != "Viewer access" || !role.Has("viewers.view") || role.Has("viewers.manage") {
		t.Fatalf("role of member: %+v %v", role, err)
	}
	mods.Permissions = append(mods.Permissions, "viewers.manage")
	if _, err := s.SaveRole(ctx, mods); err != nil {
		t.Fatal(err)
	}
	if role, _ := s.RoleOf(ctx, 5); !role.Has("viewers.manage") {
		t.Fatal("role edits reach members at once")
	}
	roles, _ := s.Roles(ctx)
	if len(roles) != 1 || roles[0].Members != 1 {
		t.Fatalf("roles: %+v", roles)
	}
	if err := s.SetMember(ctx, 6, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown role: %v", err)
	}
	if err := s.DeleteRole(ctx, mods.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RoleOf(ctx, 5); !errors.Is(err, ErrNotFound) {
		t.Fatal("deleting a role takes it from its members")
	}
	if err := s.RemoveMember(ctx, 5); !errors.Is(err, ErrNotFound) {
		t.Fatal("member already gone")
	}
}

func TestAdministratorTablesOnExistingDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "existing.db")
	db, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a database whose previous release had no administrator feature.
	if _, err := db.ExecContext(ctx, `DROP TABLE admin_members; DROP TABLE admin_roles;
		DELETE FROM schema_migrations WHERE component='admins'`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewStore(db)
	if _, err := s.SaveRole(ctx, Role{Name: "Library access"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Members(ctx); err != nil {
		t.Fatal(err)
	}
}
