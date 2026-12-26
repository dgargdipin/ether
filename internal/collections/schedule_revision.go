package collections

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// A build can change the public tab revision by updating its report. The
	// scheduler only needs a new scan when the definitions or their order
	// change, or when stored build state can make a deadline come sooner.
	// A later deadline is picked up by the keyed read at the old deadline.
	const columns = `id, builtin, owner_user_id, spec_json, updated_at, last_built_at, build_hash, partial_build`
	maxStamp := strconv.FormatInt(maxUnixStamp, 10)
	changed := `OLD.id IS DISTINCT FROM NEW.id
		OR OLD.builtin IS DISTINCT FROM NEW.builtin
		OR OLD.owner_user_id IS DISTINCT FROM NEW.owner_user_id
		OR OLD.spec_json IS DISTINCT FROM NEW.spec_json
		OR OLD.updated_at IS DISTINCT FROM NEW.updated_at
		OR NEW.last_built_at < OLD.last_built_at
		OR (NEW.last_built_at > ` + maxStamp + ` AND OLD.last_built_at <= ` + maxStamp + `)
		OR (NEW.build_hash = '' AND OLD.build_hash <> '')
		OR OLD.partial_build IS DISTINCT FROM NEW.partial_build`
	const column = `ALTER TABLE collections_meta ADD COLUMN schedule_revision BIGINT NOT NULL DEFAULT 0;`
	const bump = `UPDATE collections_meta SET schedule_revision=schedule_revision+1 WHERE k='tab_revision';`
	store.RegisterDialect("collections", 38, store.SQLite, column+`
CREATE TRIGGER collections_schedule_revision_insert AFTER INSERT ON collections_specs BEGIN `+bump+` END;
CREATE TRIGGER collections_schedule_revision_delete AFTER DELETE ON collections_specs BEGIN `+bump+` END;
CREATE TRIGGER collections_schedule_revision_update AFTER UPDATE OF `+columns+` ON collections_specs
WHEN `+changed+` BEGIN `+bump+` END;`)
	store.RegisterDialect("collections", 38, store.Postgres, column+`
CREATE FUNCTION collections_bump_schedule_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	`+bump+`
	RETURN NULL;
END;
$$;
CREATE FUNCTION collections_bump_schedule_revision_rows() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF EXISTS (SELECT 1 FROM changed_rows) THEN
		`+bump+`
	END IF;
	RETURN NULL;
END;
$$;
CREATE TRIGGER collections_schedule_revision_insert AFTER INSERT ON collections_specs
REFERENCING NEW TABLE AS changed_rows FOR EACH STATEMENT EXECUTE FUNCTION collections_bump_schedule_revision_rows();
CREATE TRIGGER collections_schedule_revision_delete AFTER DELETE ON collections_specs
REFERENCING OLD TABLE AS changed_rows FOR EACH STATEMENT EXECUTE FUNCTION collections_bump_schedule_revision_rows();
CREATE TRIGGER collections_schedule_revision_update AFTER UPDATE OF `+columns+` ON collections_specs
FOR EACH ROW WHEN (`+changed+`) EXECUTE FUNCTION collections_bump_schedule_revision();`)
}

func (s *Service) scheduleRevision(ctx context.Context) (int64, error) {
	var revision int64
	err := s.db.QueryRowContext(ctx, `SELECT schedule_revision FROM collections_meta WHERE k='tab_revision'`).Scan(&revision)
	return revision, err
}
