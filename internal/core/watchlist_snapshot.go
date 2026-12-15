package core

// WatchlistSnapshot describes one source read. Titles are in upstream order.
// Observed counts upstream entries before filtering and catalogue resolution.
type WatchlistSnapshot struct {
	Titles   []Title
	Observed int
	Complete bool
	// Capped marks a valid prefix that can refresh observed titles.
	Capped bool
}
