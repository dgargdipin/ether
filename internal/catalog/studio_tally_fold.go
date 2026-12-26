package catalog

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	// A popular studio can accumulate a delta for every imported title.
	// SQLite already serializes these writes. Fold studio contributions
	// in their writing transaction so a paged read sees only rank buckets.
	// The existing tally triggers update studio presence and its counts.
	const component = "catalog_studio_tally_fold"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
INSERT INTO catalog_facet_tally(type,facet,value,rating_rank,n)
 SELECT type,facet,value,rating_rank,SUM(d)
 FROM catalog_facet_tally_delta WHERE facet='studio'
 GROUP BY type,facet,value,rating_rank
 ON CONFLICT(type,facet,value,rating_rank) DO UPDATE SET n=catalog_facet_tally.n+excluded.n;
DELETE FROM catalog_facet_tally_delta WHERE facet='studio';
CREATE TRIGGER catalog_studio_tally_fold AFTER INSERT ON catalog_facet_tally_delta
WHEN NEW.facet='studio' BEGIN
 INSERT INTO catalog_facet_tally(type,facet,value,rating_rank,n)
 VALUES(NEW.type,NEW.facet,NEW.value,NEW.rating_rank,NEW.d)
 ON CONFLICT(type,facet,value,rating_rank) DO UPDATE SET n=catalog_facet_tally.n+excluded.n;
 DELETE FROM catalog_facet_tally_delta WHERE id=NEW.id;
END;
`)
	// PostgreSQL keeps its background fold to avoid locking shared tally
	// rows in catalogue writer transactions.
	store.RegisterDialect(component, 1, store.Postgres, "")
}
