package catalog

import "github.com/braedonsaunders/ether/internal/store"

// ruleRatingMigration indexes the browsable titles by the columns a
// collection's content rating rule reads (enforcement rating, then the
// displayed rating's rank), so a rule build reads the titles at the levels
// it accepts instead of every title. It is index-only: on a database with
// titles it is built online after the server listens, on both backends.
const ruleRatingMigration = "catalog_rule_rating"

func init() {
	store.RegisterAfter(ruleRatingMigration, "catalog")
	store.Register(ruleRatingMigration, 1, `CREATE INDEX catalog_titles_rule_rating ON catalog_titles(enforcement_rating,content_rating_rank,key) WHERE type IN ('movie','show') AND browsable=1 AND adult=0;`)
}
