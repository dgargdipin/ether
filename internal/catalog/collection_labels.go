package catalog

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) hasLiveCollectionLabels(f core.Filter) bool {
	return (len(f.IncludeCollectionNames) > 0 || len(f.ExcludeCollectionNames) > 0 ||
		(f.ChildVisibility != nil && (len(f.ChildVisibility.IncludeCollectionNames) > 0 || len(f.ChildVisibility.ExcludeCollectionNames) > 0)))
}

func (c *Catalog) collectionLabelConds(f core.Filter, name, keySQL string, tagKeys ...string) ([]string, []any) {
	var conds []string
	var args []any
	for _, part := range []struct {
		labels []string
		deny   bool
	}{{f.IncludeCollectionNames, false}, {f.ExcludeCollectionNames, true}} {
		if len(part.labels) > 0 {
			predicate, bind := sharefilter.CollectionLabelPredicateSQL(store.DialectOf(c.db), name, keySQL, part.labels, part.deny, tagKeys...)
			conds = append(conds, predicate)
			args = append(args, bind...)
		}
	}
	return conds, args
}
