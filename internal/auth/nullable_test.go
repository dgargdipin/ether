package auth

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestNullablePlexIDMigrationPreservesCredentials(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(id,plex_id,username,created_at,updated_at) VALUES (41,123,'viewer',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO auth_tokens VALUES ('hash',41,'friend',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO auth_delegations VALUES ('cast',41,99999)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE auth_users DROP COLUMN plex_title_derived`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE auth_users DROP COLUMN hidden`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE auth_users DROP COLUMN owner_enabled`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE auth_users DROP COLUMN plex_shared`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE auth_users RENAME COLUMN allowed_libraries TO allowed_sections`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE auth_users DROP COLUMN plex_home_pin`); err != nil {
		t.Fatal(err)
	}
	// Restore the historical layout and let auth/17 add the skin setting on replay.
	for _, column := range []string{"profile_name", "profile_photo_tag", "profile_photo", "inherits_languages", "cast_generation", "default_vela_skin_id"} {
		if _, err := db.Exec(`ALTER TABLE auth_users DROP COLUMN ` + column); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`DROP VIEW auth_language_defaults`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE auth_language_fallback`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE auth_cast_signing_key`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE component='auth' AND version IN (10,11,12,13,14,16,17)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE component='auth' AND version=6`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE component='auth' AND version=4`); err != nil {
		t.Fatal(err)
	}
	// auth/4 rebuilds auth_users on SQLite and alters plex_id in place on
	// PostgreSQL; auth/9 then renames allowed_sections to allowed_libraries.
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE component='auth' AND version=9`); err != nil {
		t.Fatal(err)
	}
	// identity_links migrates after auth, so a database still before auth/4
	// cannot have it yet; auth/4 refuses to rebuild under unknown children.
	if _, err := db.Exec(`DROP TABLE identity_links`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE component='identity_links'`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"auth_tokens", "auth_delegations"} {
		var id int
		if err := db.QueryRow(`SELECT user_id FROM ` + table).Scan(&id); err != nil || id != 41 {
			t.Fatalf("%s: id=%d err=%v", table, id, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO auth_users(plex_id,username,created_at,updated_at) VALUES (NULL,'local',1,1),(NULL,'other',1,1)`); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if skin, err := s.ProfileDefaultVelaSkin(ctx, 41); err != nil || skin != "" {
		t.Fatalf("migrated viewer default skin=%q err=%v", skin, err)
	}
	users, err := s.Users(ctx)
	if err != nil || len(users) != 3 {
		t.Fatalf("users=%v err=%v", users, err)
	}
}

func TestFriendSyncKeepsLocalViewersActive(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(plex_id,username,origin,created_at,updated_at) VALUES (NULL,'local','local',1,1)`); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SyncFriends(ctx, []plextv.Friend{}); err != nil {
		t.Fatal(err)
	}
	var active int
	if err := db.QueryRow(`SELECT active FROM auth_users WHERE username='local'`).Scan(&active); err != nil || active != 1 {
		t.Fatalf("active=%d err=%v", active, err)
	}
}
