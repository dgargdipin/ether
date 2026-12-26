package config

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestParseNodeRoles(t *testing.T) {
	valid := []struct {
		raw  string
		want NodeRoles
	}{
		{"", nil},
		{"   ", nil},
		{"full", nil},
		{"FULL", nil},
		{"transcode", NodeRoles{RoleTranscode}},
		{" source , delivery ", NodeRoles{RoleSource, RoleDelivery}},
		{"SERVER", NodeRoles{RoleServer}},
	}
	for _, tc := range valid {
		got, err := ParseNodeRoles(tc.raw)
		if err != nil {
			t.Fatalf("ParseNodeRoles(%q) unexpected error: %v", tc.raw, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("ParseNodeRoles(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	invalid := []string{"bogus", "transcode,transcode", "transcode,", ",source", "full,transcode"}
	for _, raw := range invalid {
		if _, err := ParseNodeRoles(raw); err == nil {
			t.Fatalf("ParseNodeRoles(%q) succeeded, want error", raw)
		}
	}
}

func TestNodeRolesEnvParity(t *testing.T) {
	t.Setenv(NodeRolesEnv, "")
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !s.Get().Server.NodeRoles.FullServer() {
		t.Fatalf("default Server.NodeRoles = %v, want full server", s.Get().Server.NodeRoles)
	}
	if s.Locked("server.nodeRoles") {
		t.Fatal("server.nodeRoles reported locked without env override")
	}
	if got := ScopeOf("server.nodeRoles"); got != Local {
		t.Fatalf("ScopeOf(server.nodeRoles) = %v, want Local (%v)", got, Local)
	}

	cases := []struct {
		raw  string
		want NodeRoles
	}{
		{"full", nil},
		{"transcode", NodeRoles{RoleTranscode}},
		{"source,delivery", NodeRoles{RoleSource, RoleDelivery}},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv(NodeRolesEnv, tc.raw)
			st, err := Open(t.TempDir())
			if err != nil {
				t.Fatalf("Open(%q): %v", tc.raw, err)
			}
			if got := st.Get().Server.NodeRoles; !slices.Equal(got, tc.want) {
				t.Fatalf("NodeRoles(%q) = %v, want %v", tc.raw, got, tc.want)
			}
			if got := st.EnvironmentLock("server.nodeRoles"); got != NodeRolesEnv {
				t.Fatalf("EnvironmentLock = %q, want %q", got, NodeRolesEnv)
			}
			if !st.Locked("server.nodeRoles") {
				t.Fatal("Locked(server.nodeRoles) = false, want true")
			}
			err = st.Update(func(c *Config) error {
				c.Server.NodeRoles = NodeRoles{RoleBackground}
				return nil
			})
			var lock *OperatorLockError
			if !errors.As(err, &lock) || lock.Path != "server.nodeRoles" {
				t.Fatalf("Update locked server.nodeRoles returned %v, want OperatorLockError", err)
			}
		})
	}
}

func TestNodeRolesEnvInvalid(t *testing.T) {
	for _, raw := range []string{"unknown", "transcode,transcode", "transcode,", "full,source"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(NodeRolesEnv, raw)
			_, err := Open(t.TempDir())
			if err == nil {
				t.Fatalf("Open(%q) succeeded, want error", raw)
			}
			if !strings.Contains(err.Error(), NodeRolesEnv) {
				t.Fatalf("Open(%q) error = %v, want mention of %s", raw, err, NodeRolesEnv)
			}
		})
	}
}

func TestDatabaseDeferMigrationsEnvParity(t *testing.T) {
	t.Setenv(DatabaseDeferMigrationsEnv, "")
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if s.Get().Database.DeferMigrations {
		t.Fatal("default Database.DeferMigrations = true, want false")
	}
	if s.Locked("database.deferMigrations") {
		t.Fatal("database.deferMigrations reported locked without env override")
	}
	if got := ScopeOf("database.deferMigrations"); got != Local {
		t.Fatalf("ScopeOf(database.deferMigrations) = %v, want Local (%v)", got, Local)
	}

	cases := []struct {
		raw  string
		want bool
	}{
		{"true", true},
		{"false", false},
		{"on", true},
		{"off", false},
		{"1", true},
		{"0", false},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv(DatabaseDeferMigrationsEnv, tc.raw)
			st, err := Open(t.TempDir())
			if err != nil {
				t.Fatalf("Open(%q): %v", tc.raw, err)
			}
			if got := st.Get().Database.DeferMigrations; got != tc.want {
				t.Fatalf("DeferMigrations(%q) = %v, want %v", tc.raw, got, tc.want)
			}
			if got := st.EnvironmentLock("database.deferMigrations"); got != DatabaseDeferMigrationsEnv {
				t.Fatalf("EnvironmentLock = %q, want %q", got, DatabaseDeferMigrationsEnv)
			}
			if !st.Locked("database.deferMigrations") {
				t.Fatal("Locked(database.deferMigrations) = false, want true")
			}
			err = st.Update(func(c *Config) error {
				c.Database.DeferMigrations = !tc.want
				return nil
			})
			var lock *OperatorLockError
			if !errors.As(err, &lock) || lock.Path != "database.deferMigrations" {
				t.Fatalf("Update locked database.deferMigrations returned %v, want OperatorLockError", err)
			}
		})
	}
}

func TestDatabaseDeferMigrationsEnvInvalid(t *testing.T) {
	for _, raw := range []string{"maybe", "yes", "2", "invalid"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(DatabaseDeferMigrationsEnv, raw)
			_, err := Open(t.TempDir())
			if err == nil {
				t.Fatalf("Open(%q) succeeded, want error", raw)
			}
			if !strings.Contains(err.Error(), DatabaseDeferMigrationsEnv) {
				t.Fatalf("Open(%q) error = %v, want mention of %s", raw, err, DatabaseDeferMigrationsEnv)
			}
		})
	}
}
