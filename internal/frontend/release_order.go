package frontend

import "github.com/braedonsaunders/ether/internal/core"

// CompareTitleRelease orders titles the way the indexed catalogue and plugin
// release listings do, so a merged page matches each source's own order.
func CompareTitleRelease(a, b Title, desc bool) int {
	return core.CompareTitleRelease(a, b, desc)
}
