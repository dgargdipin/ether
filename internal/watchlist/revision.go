package watchlist

import "github.com/braedonsaunders/ether/internal/store"

// A revision and row count maintained by the database cover every writer,
// including imports and account merges. Both roll back with the list change.
func init() {
	const schema = `
CREATE TABLE watchlist_revisions (user_id BIGINT PRIMARY KEY, revision BIGINT NOT NULL, item_count BIGINT NOT NULL);
INSERT INTO watchlist_revisions(user_id,revision,item_count)
 SELECT user_id,1,COUNT(*) FROM watchlist_items GROUP BY user_id;
CREATE INDEX watchlist_added ON watchlist_items(user_id,added);
`
	store.Register("watchlist", 18, schema+`
CREATE TRIGGER watchlist_revision_insert AFTER INSERT ON watchlist_items BEGIN
 INSERT INTO watchlist_revisions(user_id,revision,item_count) VALUES(NEW.user_id,1,1)
 ON CONFLICT(user_id) DO UPDATE SET revision=watchlist_revisions.revision+1,item_count=watchlist_revisions.item_count+1;
END;
CREATE TRIGGER watchlist_revision_delete AFTER DELETE ON watchlist_items BEGIN
 UPDATE watchlist_revisions SET revision=revision+1,item_count=item_count-1 WHERE user_id=OLD.user_id;
END;
CREATE TRIGGER watchlist_revision_update AFTER UPDATE ON watchlist_items
WHEN (OLD.user_id,OLD.item_key,OLD.source,OLD.title,OLD.added,OLD.checked,OLD.available)
  IS NOT (NEW.user_id,NEW.item_key,NEW.source,NEW.title,NEW.added,NEW.checked,NEW.available)
BEGIN
 UPDATE watchlist_revisions SET revision=revision+1,item_count=item_count-1
  WHERE user_id=OLD.user_id AND OLD.user_id<>NEW.user_id;
 INSERT INTO watchlist_revisions(user_id,revision,item_count) VALUES(NEW.user_id,1,OLD.user_id<>NEW.user_id)
 ON CONFLICT(user_id) DO UPDATE SET revision=watchlist_revisions.revision+1,item_count=watchlist_revisions.item_count+excluded.item_count;
END;`)
	store.RegisterDialect("watchlist", 18, store.Postgres, schema+`
CREATE FUNCTION watchlist_bump_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE item_delta BIGINT := 1;
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.user_id,OLD.item_key,OLD.source,OLD.title,OLD.added,OLD.checked,OLD.available)
     IS NOT DISTINCT FROM (NEW.user_id,NEW.item_key,NEW.source,NEW.title,NEW.added,NEW.checked,NEW.available) THEN
   RETURN NULL;
  END IF;
  IF OLD.user_id=NEW.user_id THEN item_delta := 0; END IF;
 END IF;
 IF TG_OP='DELETE' OR (TG_OP='UPDATE' AND item_delta=1) THEN
  UPDATE watchlist_revisions SET revision=revision+1,item_count=item_count-1 WHERE user_id=OLD.user_id;
 END IF;
 IF TG_OP<>'DELETE' THEN
  INSERT INTO watchlist_revisions(user_id,revision,item_count) VALUES(NEW.user_id,1,item_delta)
  ON CONFLICT(user_id) DO UPDATE SET revision=watchlist_revisions.revision+1,item_count=watchlist_revisions.item_count+excluded.item_count;
 END IF;
 RETURN NULL;
END;
$$;
CREATE TRIGGER watchlist_revision_change AFTER INSERT OR UPDATE OR DELETE ON watchlist_items
 FOR EACH ROW EXECUTE FUNCTION watchlist_bump_revision();`)
}
