package trakt

import "github.com/braedonsaunders/ether/internal/store"

// The title-match index serves RekeyProgress range updates.
func init() {
	store.RegisterAfter("trakt_title_match", "trakt")
	store.Register("trakt_title_match", 1, `
CREATE INDEX trakt_progress_title_match ON trakt_progress_item(rating_key) WHERE rating_key<>0;
`)
}
