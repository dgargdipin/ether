package personalize

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	const schema = `
ALTER TABLE personalize_serve_items ADD COLUMN play_started_at BIGINT NOT NULL DEFAULT 0;
CREATE INDEX personalize_serve_items_play ON personalize_serve_items(play_id) WHERE label = 1 AND play_id <> 0;
CREATE TABLE personalize_ranker_outcomes (
  id INTEGER PRIMARY KEY CHECK(id = 1),
  revision BIGINT NOT NULL,
  labels BIGINT NOT NULL
);
INSERT INTO personalize_ranker_outcomes (id, revision, labels)
  SELECT 1, 0, COUNT(*) FROM personalize_serve_items WHERE label IN (0, 1);
`
	// Advance both fields in the source transaction. The upsert also lets
	// restore rebuild the counter by replaying inserts from older backups.
	const insert = `INSERT INTO personalize_ranker_outcomes (id, revision, labels) VALUES (1, 1, 1)
		ON CONFLICT(id) DO UPDATE SET revision = personalize_ranker_outcomes.revision + 1, labels = personalize_ranker_outcomes.labels + 1;`
	const remove = `UPDATE personalize_ranker_outcomes SET revision = revision + 1, labels = labels - 1 WHERE id = 1;`
	const relabel = `UPDATE personalize_ranker_outcomes SET revision = revision + 1,
		labels = labels + CASE WHEN NEW.label IN (0, 1) THEN 1 ELSE 0 END - CASE WHEN OLD.label IN (0, 1) THEN 1 ELSE 0 END
		WHERE id = 1;`
	const changed = `(OLD.label IN (0, 1) OR NEW.label IN (0, 1)) AND
		(OLD.label <> NEW.label OR OLD.play_id <> NEW.play_id OR OLD.user_id <> NEW.user_id)`
	const rewardChanged = `(OLD.completed <> NEW.completed OR OLD.abandoned <> NEW.abandoned
		OR (OLD.max_fraction >= 0.5) <> (NEW.max_fraction >= 0.5))`
	const rewarded = `EXISTS (SELECT 1 FROM personalize_serve_items WHERE play_id = OLD.id AND label = 1 AND play_id <> 0)`
	const bump = `UPDATE personalize_ranker_outcomes SET revision = revision + 1 WHERE id = 1;`

	store.Register("personalize", 17, schema+`
CREATE TRIGGER personalize_ranker_outcome_insert AFTER INSERT ON personalize_serve_items
	WHEN NEW.label IN (0, 1) BEGIN `+insert+` END;
CREATE TRIGGER personalize_ranker_outcome_delete AFTER DELETE ON personalize_serve_items
	WHEN OLD.label IN (0, 1) BEGIN `+remove+` END;
CREATE TRIGGER personalize_ranker_outcome_update AFTER UPDATE ON personalize_serve_items
	WHEN `+changed+` BEGIN `+relabel+` END;
CREATE TRIGGER personalize_ranker_reward_update AFTER UPDATE ON personalize_plays
	WHEN `+rewardChanged+` AND `+rewarded+` BEGIN `+bump+` END;
CREATE TRIGGER personalize_ranker_reward_delete AFTER DELETE ON personalize_plays
	WHEN `+rewarded+` BEGIN `+bump+` END;
`)
	store.RegisterDialect("personalize", 17, store.Postgres, schema+`
CREATE FUNCTION personalize_ranker_outcome_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP = 'INSERT' THEN
		IF NEW.label IN (0, 1) THEN `+insert+` END IF;
	ELSIF TG_OP = 'DELETE' THEN
		IF OLD.label IN (0, 1) THEN `+remove+` END IF;
	ELSIF `+changed+` THEN
		`+relabel+`
	END IF;
	RETURN NULL;
END; $$;
CREATE TRIGGER personalize_ranker_outcome_change AFTER INSERT OR UPDATE OR DELETE ON personalize_serve_items
	FOR EACH ROW EXECUTE FUNCTION personalize_ranker_outcome_change();
CREATE FUNCTION personalize_ranker_reward_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP = 'UPDATE' THEN
		IF NOT `+rewardChanged+` THEN RETURN NULL; END IF;
	END IF;
	IF `+rewarded+` THEN `+bump+` END IF;
	RETURN NULL;
END; $$;
CREATE TRIGGER personalize_ranker_reward_change AFTER UPDATE OR DELETE ON personalize_plays
	FOR EACH ROW EXECUTE FUNCTION personalize_ranker_reward_change();
`)
}
