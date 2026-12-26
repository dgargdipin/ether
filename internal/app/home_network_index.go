package app

import "github.com/braedonsaunders/ether/internal/networkindex"

func init() {
	networkindex.RegisterLibraryRuleFacets()
	networkindex.RegisterScope("libraries", "libraries_catalogue_members", "source", "source_id", "1=1", "key,source_id", "source_id,key")
	networkindex.RegisterScope("collections", "collections_members", "collection", "spec_id", "$.shared=1", "key,spec_id,shared", "spec_id,pos")
}
