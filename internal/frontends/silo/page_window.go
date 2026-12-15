package silo

import "github.com/braedonsaunders/ether/internal/frontend"

// pageWindow describes a source window before it is encoded for its route.
type pageWindow struct {
	offset   int
	consumed int
	cap      int // Exclusive bound for a continuation offset. Zero is unbounded.
	total    int
	exact    bool
	more     bool
}

func (p pageWindow) nextOffset() (int, bool) {
	next := p.offset + p.consumed
	return next, p.more && p.consumed > 0 && (p.cap == 0 || next < p.cap)
}

func (p pageWindow) catalogResponse(items []any, initial catalogWindow, after frontend.RatingKey) map[string]any {
	var next any
	if offset, ok := p.nextOffset(); ok {
		next = catalogWindow{Scope: initial.Scope, Offset: offset, After: after}.encode()
	}
	return map[string]any{
		"items": items, "total": p.total, "total_exact": p.exact, "window_cursor": initial.encode(),
		"page": map[string]any{"has_more": next != nil, "next_cursor": next},
	}
}
