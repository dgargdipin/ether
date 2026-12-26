package identity

import (
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("vela_profiles", "auth", "identity_refresh", "identity_grants")
	store.Register("vela_profiles", 1, profileTables+profileSQLiteTriggers)
	store.RegisterDialect("vela_profiles", 1, store.Postgres, store.TranslateDDL(profileTables)+profilePostgresTriggers)
	store.Register("vela_profiles", 2, `ALTER TABLE vela_profile_groups ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;`)
	store.Register("vela_profiles", 3, `CREATE INDEX vela_profile_groups_name ON vela_profile_groups(LOWER(name),id);`)
	store.RegisterViewerPurge("auth_profiles", []string{"vela_profile_sessions", "vela_profile_group_members", "vela_profile_pins"}, purgeViewerProfiles)
	store.RegisterViewerMerge("auth_profiles", []string{"vela_profile_sessions", "vela_profile_group_members", "vela_profile_pins"}, func(ctx context.Context, tx *sql.Tx, from, _ int64) error {
		return purgeViewerProfiles(ctx, tx, from)
	})
}

const profileTables = `
CREATE TABLE vela_profile_groups (
 id TEXT PRIMARY KEY,
 name TEXT NOT NULL,
 revision INTEGER NOT NULL
);
CREATE TABLE vela_profile_group_members (
 group_id TEXT NOT NULL REFERENCES vela_profile_groups(id) ON DELETE CASCADE,
 viewer_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE,
 PRIMARY KEY(group_id,viewer_id)
);
CREATE INDEX vela_profile_group_members_viewer ON vela_profile_group_members(viewer_id,group_id);
CREATE TABLE vela_profile_pins (
 viewer_id INTEGER NOT NULL PRIMARY KEY REFERENCES auth_users(id) ON DELETE CASCADE,
 password_hash TEXT NOT NULL,
 revision INTEGER NOT NULL
);
CREATE TABLE vela_profile_sessions (
 id TEXT PRIMARY KEY,
 anchor_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE,
 viewer_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE,
 family_id TEXT NOT NULL UNIQUE REFERENCES identity_refresh_families(id) ON DELETE CASCADE,
 device_id TEXT NOT NULL,
 generation INTEGER NOT NULL,
 absolute_expiry INTEGER NOT NULL,
 return_pending INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX vela_profile_sessions_anchor ON vela_profile_sessions(anchor_id);
CREATE INDEX vela_profile_sessions_active ON vela_profile_sessions(viewer_id);
CREATE TABLE vela_profile_switch_replays (
 prior_hash TEXT NOT NULL,
 device_id TEXT NOT NULL,
 request_key TEXT NOT NULL,
 request_digest TEXT NOT NULL,
 session_id TEXT NOT NULL REFERENCES vela_profile_sessions(id) ON DELETE CASCADE,
 generation INTEGER NOT NULL,
 access_hash TEXT NOT NULL,
 sealed_response TEXT NOT NULL,
 expires INTEGER NOT NULL,
 PRIMARY KEY(prior_hash,device_id,request_key)
);
CREATE INDEX vela_profile_replays_session ON vela_profile_switch_replays(session_id);
CREATE INDEX vela_profile_replays_expiry ON vela_profile_switch_replays(expires);
CREATE TABLE vela_profile_pin_attempts (
 bucket TEXT PRIMARY KEY,
 attempts INTEGER NOT NULL,
 expires INTEGER NOT NULL
);
CREATE INDEX vela_profile_pin_attempts_expiry ON vela_profile_pin_attempts(expires);
`

const profileSQLiteTriggers = `
CREATE TRIGGER vela_profile_viewer_disabled AFTER UPDATE OF active, is_owner, is_home, plex_home_pin ON auth_users
WHEN (OLD.active=1 AND NEW.active=0) OR (
 (NEW.is_owner=1 OR (NEW.is_home=1 AND NEW.plex_id IS NOT NULL AND COALESCE(NEW.plex_home_pin,1)=1))
 AND NOT EXISTS(SELECT 1 FROM vela_profile_pins WHERE viewer_id=NEW.id)
) BEGIN
 UPDATE identity_refresh_families SET revoked=1 WHERE id IN
 (SELECT family_id FROM vela_profile_sessions WHERE (NEW.active=0 AND anchor_id=NEW.id) OR (viewer_id=NEW.id AND (NEW.active=0 OR anchor_id<>viewer_id)));
 UPDATE identity_grants SET revoked=1 WHERE hash IN
 (SELECT f.access_hash FROM identity_refresh_families f JOIN vela_profile_sessions s ON s.family_id=f.id
  WHERE (NEW.active=0 AND s.anchor_id=NEW.id) OR (s.viewer_id=NEW.id AND (NEW.active=0 OR s.anchor_id<>s.viewer_id)));
END;
`

const profilePostgresTriggers = `
CREATE FUNCTION vela_profile_lock_membership() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM 1 FROM auth_membership_epoch WHERE id=1 FOR UPDATE;
 RETURN NULL;
END;
$$;
CREATE TRIGGER vela_profile_membership_lock BEFORE UPDATE OF active, is_owner, is_home, plex_home_pin OR DELETE ON auth_users
 FOR EACH STATEMENT EXECUTE FUNCTION vela_profile_lock_membership();
CREATE FUNCTION vela_profile_disable_viewer() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT ((OLD.active=1 AND NEW.active=0) OR (
  (NEW.is_owner=1 OR (NEW.is_home=1 AND NEW.plex_id IS NOT NULL AND COALESCE(NEW.plex_home_pin,1)=1))
  AND NOT EXISTS(SELECT 1 FROM vela_profile_pins WHERE viewer_id=NEW.id)
 )) THEN
  RETURN NEW;
 END IF;
 UPDATE identity_refresh_families SET revoked=1 WHERE id IN
 (SELECT family_id FROM vela_profile_sessions WHERE (NEW.active=0 AND anchor_id=NEW.id) OR (viewer_id=NEW.id AND (NEW.active=0 OR anchor_id<>viewer_id)));
 UPDATE identity_grants SET revoked=1 WHERE hash IN
 (SELECT f.access_hash FROM identity_refresh_families f JOIN vela_profile_sessions s ON s.family_id=f.id
  WHERE (NEW.active=0 AND s.anchor_id=NEW.id) OR (s.viewer_id=NEW.id AND (NEW.active=0 OR s.anchor_id<>s.viewer_id)));
 RETURN NEW;
END;
$$;
CREATE TRIGGER vela_profile_viewer_disabled AFTER UPDATE OF active, is_owner, is_home, plex_home_pin ON auth_users FOR EACH ROW
 EXECUTE FUNCTION vela_profile_disable_viewer();
`

// The membership epoch row is the first lock, before viewer, family and grant
// rows. SQLite takes its write lock on the first write to the same row.
func lockProfiles(ctx context.Context, tx *sql.Tx) error {
	return store.LockViewerMembership(ctx, tx)
}

func purgeViewerProfiles(ctx context.Context, tx *sql.Tx, viewer int64) error {
	if err := lockProfiles(ctx, tx); err != nil {
		return err
	}
	for _, query := range []string{
		`UPDATE identity_refresh_families SET revoked=1 WHERE id IN (SELECT family_id FROM vela_profile_sessions WHERE anchor_id=? OR viewer_id=?)`,
		`UPDATE identity_grants SET revoked=1 WHERE hash IN (SELECT f.access_hash FROM identity_refresh_families f JOIN vela_profile_sessions s ON s.family_id=f.id WHERE s.anchor_id=? OR s.viewer_id=?)`,
		`DELETE FROM vela_profile_sessions WHERE anchor_id=? OR viewer_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, query, viewer, viewer); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE vela_profile_groups SET revision=revision+1,updated_at=? WHERE id IN (SELECT group_id FROM vela_profile_group_members WHERE viewer_id=?)`, time.Now().UnixMilli(), viewer); err != nil {
		return err
	}
	for _, query := range []string{
		`DELETE FROM vela_profile_group_members WHERE viewer_id=?`,
		`DELETE FROM vela_profile_pins WHERE viewer_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, query, viewer); err != nil {
			return err
		}
	}
	return nil
}
