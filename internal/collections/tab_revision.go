package collections

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const seed = `INSERT INTO collections_meta(k,v) VALUES ('tab_revision','0');`
	const bump = `UPDATE collections_meta SET v=CAST(CAST(v AS BIGINT)+1 AS TEXT) WHERE k='tab_revision';`
	const columns = `spec_json, owner_user_id, created_at, updated_at, changed_at, item_count, browse_anchor, browse_rank`
	const changed = `OLD.spec_json IS DISTINCT FROM NEW.spec_json
		OR OLD.owner_user_id IS DISTINCT FROM NEW.owner_user_id
		OR OLD.created_at IS DISTINCT FROM NEW.created_at
		OR OLD.updated_at IS DISTINCT FROM NEW.updated_at
		OR OLD.changed_at IS DISTINCT FROM NEW.changed_at
		OR OLD.item_count IS DISTINCT FROM NEW.item_count
		OR OLD.browse_anchor IS DISTINCT FROM NEW.browse_anchor
		OR OLD.browse_rank IS DISTINCT FROM NEW.browse_rank`
	store.RegisterDialect("collections", 32, store.SQLite, seed+`
CREATE TRIGGER collections_tab_revision_insert AFTER INSERT ON collections_specs BEGIN `+bump+` END;
CREATE TRIGGER collections_tab_revision_delete AFTER DELETE ON collections_specs BEGIN `+bump+` END;
CREATE TRIGGER collections_tab_revision_update AFTER UPDATE OF `+columns+` ON collections_specs
WHEN `+changed+` BEGIN `+bump+` END;`)
	store.RegisterDialect("collections", 32, store.Postgres, seed+`
CREATE FUNCTION collections_bump_tab_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	`+bump+`
	RETURN NULL;
END;
$$;
CREATE TRIGGER collections_tab_revision_insert_delete AFTER INSERT OR DELETE ON collections_specs
FOR EACH STATEMENT EXECUTE FUNCTION collections_bump_tab_revision();
CREATE TRIGGER collections_tab_revision_update AFTER UPDATE OF `+columns+` ON collections_specs
FOR EACH ROW WHEN (`+changed+`) EXECUTE FUNCTION collections_bump_tab_revision();`)
	// A PostgreSQL statement trigger fires for a statement that changes no
	// row too: every start's INSERT ... ON CONFLICT DO NOTHING of the
	// built-in rows bumped the revision once each. Bump only when the
	// statement inserted or deleted a row, as SQLite's row triggers do.
	store.Register("collections", 36, `SELECT 1;`)
	store.RegisterDialect("collections", 36, store.Postgres, `
DROP TRIGGER collections_tab_revision_insert_delete ON collections_specs;
CREATE FUNCTION collections_bump_tab_revision_rows() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF EXISTS (SELECT 1 FROM changed_rows) THEN
		`+bump+`
	END IF;
	RETURN NULL;
END;
$$;
CREATE TRIGGER collections_tab_revision_insert AFTER INSERT ON collections_specs
REFERENCING NEW TABLE AS changed_rows FOR EACH STATEMENT EXECUTE FUNCTION collections_bump_tab_revision_rows();
CREATE TRIGGER collections_tab_revision_delete AFTER DELETE ON collections_specs
REFERENCING OLD TABLE AS changed_rows FOR EACH STATEMENT EXECUTE FUNCTION collections_bump_tab_revision_rows();`)
}

func (s *Service) CollectionTabState(ctx context.Context) (core.CollectionTabOrder, string, error) {
	var mode core.CollectionTabOrder
	var revision string
	err := s.db.QueryRowContext(ctx, `SELECT tab.v, rev.v FROM collections_meta tab CROSS JOIN collections_meta rev
		WHERE tab.k='tab_order' AND rev.k='tab_revision'`).Scan(&mode, &revision)
	return mode, revision, err
}
