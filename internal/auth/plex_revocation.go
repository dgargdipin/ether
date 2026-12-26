package auth

import (
	"context"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const schema = `
CREATE TABLE auth_plex_epoch (id INTEGER PRIMARY KEY, epoch BIGINT NOT NULL);
INSERT INTO auth_plex_epoch VALUES(1,0);
CREATE TABLE auth_removed_plex_tokens (token_hash TEXT PRIMARY KEY);
CREATE TABLE auth_checked_plex_tokens (token_hash TEXT PRIMARY KEY);`
	store.Register("auth", 15, schema+`
CREATE TRIGGER auth_plex_user_changed AFTER UPDATE OF active,is_owner,plex_id,origin,allowed_libraries,plex_sections ON auth_users
WHEN OLD.active<>NEW.active OR OLD.is_owner<>NEW.is_owner OR OLD.plex_id IS NOT NEW.plex_id OR OLD.origin<>NEW.origin OR OLD.allowed_libraries<>NEW.allowed_libraries OR OLD.plex_sections<>NEW.plex_sections
BEGIN UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1; END;
CREATE TRIGGER auth_plex_user_added AFTER INSERT ON auth_users
BEGIN UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1; END;
CREATE TRIGGER auth_plex_user_removed AFTER DELETE ON auth_users
BEGIN UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1; END;
CREATE TRIGGER auth_plex_token_added AFTER INSERT ON auth_tokens
BEGIN
 DELETE FROM auth_removed_plex_tokens WHERE token_hash=NEW.token_hash;
 UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1;
END;
CREATE TRIGGER auth_plex_token_changed AFTER UPDATE OF user_id,source ON auth_tokens
WHEN OLD.user_id<>NEW.user_id OR OLD.source<>NEW.source
BEGIN UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1; END;
CREATE TRIGGER auth_plex_token_removed AFTER DELETE ON auth_tokens
BEGIN
 INSERT INTO auth_removed_plex_tokens(token_hash) VALUES(OLD.token_hash) ON CONFLICT DO NOTHING;
 UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1;
END;`)
	store.RegisterDialect("auth", 15, store.Postgres, schema+`
CREATE FUNCTION auth_bump_plex_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1;
 RETURN NULL;
END;
$$;
CREATE FUNCTION auth_change_plex_token() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN
  INSERT INTO auth_removed_plex_tokens(token_hash) VALUES(OLD.token_hash) ON CONFLICT DO NOTHING;
 ELSIF TG_OP='INSERT' THEN
  DELETE FROM auth_removed_plex_tokens WHERE token_hash=NEW.token_hash;
 END IF;
 UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1;
 RETURN NULL;
END;
$$;
CREATE TRIGGER auth_plex_user_added_removed AFTER INSERT OR DELETE ON auth_users
 FOR EACH ROW EXECUTE FUNCTION auth_bump_plex_epoch();
CREATE TRIGGER auth_plex_user_changed AFTER UPDATE OF active,is_owner,plex_id,origin,allowed_libraries,plex_sections ON auth_users
 FOR EACH ROW WHEN ((OLD.active,OLD.is_owner,OLD.plex_id,OLD.origin,OLD.allowed_libraries,OLD.plex_sections)
 IS DISTINCT FROM (NEW.active,NEW.is_owner,NEW.plex_id,NEW.origin,NEW.allowed_libraries,NEW.plex_sections))
 EXECUTE FUNCTION auth_bump_plex_epoch();
CREATE TRIGGER auth_plex_token_added_removed AFTER INSERT OR DELETE ON auth_tokens
 FOR EACH ROW EXECUTE FUNCTION auth_change_plex_token();
CREATE TRIGGER auth_plex_token_changed AFTER UPDATE OF user_id,source ON auth_tokens
 FOR EACH ROW WHEN ((OLD.user_id,OLD.source) IS DISTINCT FROM (NEW.user_id,NEW.source))
 EXECUTE FUNCTION auth_bump_plex_epoch();`)
	store.Register("auth", 18, `
DROP TRIGGER IF EXISTS auth_plex_token_added;
DROP TRIGGER IF EXISTS auth_plex_token_removed;
DELETE FROM auth_removed_plex_tokens;
CREATE TRIGGER auth_plex_token_added AFTER INSERT ON auth_tokens
BEGIN UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1; END;
CREATE TRIGGER auth_plex_token_removed AFTER DELETE ON auth_tokens
BEGIN UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1; END;`)
	store.RegisterDialect("auth", 18, store.Postgres, `
CREATE OR REPLACE FUNCTION auth_change_plex_token() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE auth_plex_epoch SET epoch=epoch+1 WHERE id=1;
 RETURN NULL;
END;
$$;
DELETE FROM auth_removed_plex_tokens;`)

}

// Reload shared credentials when another node changes Plex membership or tokens.
func (s *Service) syncPlexCredential(ctx context.Context) error {
	var epoch int64
	if err := s.db.QueryRowContext(ctx, `SELECT epoch FROM auth_plex_epoch WHERE id=1`).Scan(&epoch); err != nil {
		return err
	}
	if s.plexEpoch.Load() < epoch {
		return s.reload(ctx)
	}
	return nil
}

// rememberPlexCheck keeps first-use share reconciliation from repeating after
// a validated personal token falls out of the bounded process cache.
func (s *Service) rememberPlexCheck(ctx context.Context, hash string) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO auth_checked_plex_tokens(token_hash) VALUES(?) ON CONFLICT DO NOTHING`, hash); err != nil {
		s.log.Debug("remember Plex credential share check", "err", err)
	}
}
