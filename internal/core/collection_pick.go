package core

// CollectionItemPick is a shared plugin entry in a saved collection.
// A chapter keeps its own key and uses its parent for catalogue policy.
type CollectionItemPick struct {
	Ref   ItemRef
	Part  RatingKey
	Title string
	Index int
}
