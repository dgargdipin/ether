package catalog

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	// Both directions put rank zero last and use an ascending key for ties.
	// The public per-type index fixes all three visibility columns. Stored
	// children and owned sources can mix browsable and unbrowsable rows.
	store.Register("catalog", 97, `
CREATE INDEX catalog_browse_rating_order_asc ON catalog_titles(type, browsable, adult, (content_rating_rank = 0), content_rating_rank ASC, key);
CREATE INDEX catalog_browse_rating_order_desc ON catalog_titles(type, browsable, adult, (content_rating_rank = 0), content_rating_rank DESC, key);
CREATE INDEX catalog_titles_rating_order_asc ON catalog_titles(type, adult, (content_rating_rank = 0), content_rating_rank ASC, key);
CREATE INDEX catalog_titles_rating_order_desc ON catalog_titles(type, adult, (content_rating_rank = 0), content_rating_rank DESC, key);
CREATE INDEX catalog_root_rating_order_asc ON catalog_titles(adult, (content_rating_rank = 0), content_rating_rank ASC, key) WHERE type IN ('movie','show');
CREATE INDEX catalog_root_rating_order_desc ON catalog_titles(adult, (content_rating_rank = 0), content_rating_rank DESC, key) WHERE type IN ('movie','show');
`)
}

func ratingOrderIndex(prefix string, desc bool) string {
	if desc {
		return prefix + "_desc"
	}
	return prefix + "_asc"
}

func contentRatingOrder(alias string, desc bool) string {
	column := alias + ".content_rating_rank"
	direction := " ASC"
	if desc {
		direction = " DESC"
	}
	return "(" + column + " = 0) ASC, " + column + direction
}
