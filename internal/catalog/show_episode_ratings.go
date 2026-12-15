package catalog

import (
	"github.com/braedonsaunders/ether/internal/store"
)

// catalog_show_episode_ratings splits catalog_show_episodes by the episode
// facts a viewer's rating cap and plex.tv share filter read: the episode's
// own content rating, its rank and its collection name (an empty rating
// inherits the series'). A restricted viewer's whole-library episode total
// is then a sum over the admitted series' few rows, as an unrestricted one
// is, instead of a join over every stored episode. Triggers keep it in the
// writing transaction, per series like catalog_show_episodes.

func episodeRatingsMember(alias string) string {
	return alias + ".type='episode' AND " + alias + ".adult=0 AND " + alias + ".released_ts<>0 AND " + alias + ".show_key<>0"
}

func insertEpisodeRatingsHistogram(from, where string) string {
	return `INSERT INTO catalog_show_episode_ratings(show_key,content_rating,rating_rank,collection_name,known)
 SELECT e.show_key,e.content_rating,e.content_rating_rank,e.collection_name,COUNT(*) FROM ` + from + ` WHERE ` + episodeRatingsMember("e") + where + `
 GROUP BY e.show_key,e.content_rating,e.content_rating_rank,e.collection_name`
}

var showEpisodeRatingsBackfill = insertEpisodeRatingsHistogram("catalog_titles e", "")

func episodeRatingsUpsert(alias string) string {
	return `INSERT INTO catalog_show_episode_ratings(show_key,content_rating,rating_rank,collection_name,known) VALUES (` + alias + `.show_key,` + alias + `.content_rating,` + alias + `.content_rating_rank,` + alias + `.collection_name,1)
  ON CONFLICT(show_key,content_rating,rating_rank,collection_name) DO UPDATE SET known=catalog_show_episode_ratings.known+1;`
}

func episodeRatingsDecrement(alias string) string {
	return `UPDATE catalog_show_episode_ratings SET known=known-1 WHERE show_key=` + alias + `.show_key AND content_rating=` + alias + `.content_rating AND rating_rank=` + alias + `.content_rating_rank AND collection_name=` + alias + `.collection_name;`
}

const episodeRatingsColumns = `type, adult, released_ts, show_key, content_rating, content_rating_rank, collection_name`

var episodeRatingsChanged = `(` + episodeRatingsMember("old") + `) IS NOT (` + episodeRatingsMember("new") + `) OR old.show_key IS NOT new.show_key OR old.content_rating IS NOT new.content_rating OR old.content_rating_rank IS NOT new.content_rating_rank OR old.collection_name IS NOT new.collection_name`

func sqliteShowEpisodeRatingTriggers(guard string) string {
	return `
CREATE TRIGGER catalog_show_episode_ratings_insert AFTER INSERT ON catalog_titles
WHEN ` + episodeRatingsMember("new") + guard + ` BEGIN ` + episodeRatingsUpsert("new") + ` END;
CREATE TRIGGER catalog_show_episode_ratings_delete AFTER DELETE ON catalog_titles
WHEN ` + episodeRatingsMember("old") + ` BEGIN ` + episodeRatingsDecrement("old") + ` END;
CREATE TRIGGER catalog_show_episode_ratings_update AFTER UPDATE OF ` + episodeRatingsColumns + ` ON catalog_titles
WHEN ` + episodeRatingsChanged + ` BEGIN
 UPDATE catalog_show_episode_ratings SET known=known-1 WHERE show_key=old.show_key AND content_rating=old.content_rating AND rating_rank=old.content_rating_rank AND collection_name=old.collection_name AND ` + episodeRatingsMember("old") + `;
 INSERT INTO catalog_show_episode_ratings(show_key,content_rating,rating_rank,collection_name,known)
  SELECT new.show_key,new.content_rating,new.content_rating_rank,new.collection_name,1 WHERE ` + episodeRatingsMember("new") + `
  ON CONFLICT(show_key,content_rating,rating_rank,collection_name) DO UPDATE SET known=catalog_show_episode_ratings.known+1;
END;`
}

func init() {
	store.Register("catalog", 45, `CREATE TABLE catalog_show_episode_ratings(show_key INTEGER NOT NULL, content_rating TEXT NOT NULL, rating_rank INTEGER NOT NULL, collection_name TEXT NOT NULL, known INTEGER NOT NULL, PRIMARY KEY(show_key,content_rating,rating_rank,collection_name));
`+showEpisodeRatingsBackfill+`;`+sqliteShowEpisodeRatingTriggers(""))
	store.RegisterDialect("catalog", 45, store.Postgres, `LOCK TABLE catalog_titles IN SHARE ROW EXCLUSIVE MODE;
CREATE TABLE catalog_show_episode_ratings(show_key BIGINT NOT NULL, content_rating TEXT NOT NULL, rating_rank BIGINT NOT NULL, collection_name TEXT NOT NULL, known BIGINT NOT NULL, PRIMARY KEY(show_key,content_rating,rating_rank,collection_name));
`+showEpisodeRatingsBackfill+`;
CREATE FUNCTION catalog_show_episode_ratings_count() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP IN ('UPDATE','DELETE') AND `+episodeRatingsMember("OLD")+` THEN `+episodeRatingsDecrement("OLD")+` END IF;
 IF TG_OP IN ('INSERT','UPDATE') AND `+episodeRatingsMember("NEW")+` THEN `+episodeRatingsUpsert("NEW")+` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_show_episode_ratings_count AFTER INSERT OR DELETE ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION catalog_show_episode_ratings_count();
CREATE TRIGGER catalog_show_episode_ratings_update AFTER UPDATE OF `+episodeRatingsColumns+` ON catalog_titles
 FOR EACH ROW WHEN (`+pgDistinct(episodeRatingsChanged)+`) EXECUTE FUNCTION catalog_show_episode_ratings_count();`)
}
