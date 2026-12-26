package collections

import "github.com/braedonsaunders/ether/internal/store"

// The catalogue's published collection pages seek this index. It lives with
// the table it indexes so every store that has collections_specs has it.
func init() {
	const component = "published_collection_seek"
	store.RegisterAfter(component, "collections")
	store.Register(component, 1, `CREATE INDEX collections_specs_published_seek
		ON collections_specs((-builtin),browse_anchor,browse_rank,id) WHERE owner_user_id=0;`)
}
