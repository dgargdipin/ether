package personalize

import (
	"context"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

var cachedDefaultHomePage = sync.OnceValue(func() core.RowPage {
	return DefaultPage(core.PageHome)
})

func (e *Engine) homePageCached(ctx context.Context) (core.RowPage, bool) {
	if d, ok := ctx.Value(draftPagesKey{}).(core.RowPage); ok && d.Key == core.PageHome {
		return d, true
	}
	e.mu.Lock()
	p, saved := e.pages[core.PageHome]
	e.mu.Unlock()
	return p, saved
}

func (e *Engine) rowNeedsEtherOptions(row core.HomeRow) bool {
	src, _ := sourceOf(row.HubID, row.Kind)
	if !editableEtherSource(src) {
		return false
	}
	if strings.HasPrefix(src, "plugin:") {
		return true
	}
	info, ok := e.sourceInfo(src)
	if !ok {
		return true
	}
	for _, param := range info.Params {
		if param.Key != "count" {
			return true
		}
	}
	return false
}

// homeGatePlan compiles the cached in-memory Home page for lightweight
// visibility and slot checks (HomeRowEnabled, HomeRowPinnedPosition) without
// querying library metadata, plugin surfaces, or built-in Ether row specs
// unless the requested row depends on them.
func (e *Engine) homeGatePlan(ctx context.Context, viewer int64, row core.HomeRow) *pagePlan {
	p, saved := e.homePageCached(ctx)
	_, _, isRowID := pageRowID(row.HubID)
	if !saved {
		if isRowID && e.opts.Surfaces != nil {
			p = e.defaultPage(ctx, core.PageHome)
		} else {
			p = cachedDefaultHomePage()
		}
	}
	if !isRowID && e.rowNeedsEtherOptions(row) {
		p = e.resolveEtherOptions(ctx, p)
	}
	return compilePage(p, saved, viewer, nil)
}
