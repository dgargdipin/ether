package vault

import (
	"context"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

// ErrInvalidCursor is returned when a ListPage cursor cannot be decoded or
// does not match the requested sort order.
var ErrInvalidCursor = errors.New("vault: invalid cursor")

// ListSort selects the column that ListPage orders by.
type ListSort string

const (
	SortLastUsed ListSort = "lastUsed"
	SortName     ListSort = "name"
	SortKind     ListSort = "kind"
	SortSize     ListSort = "size"
	SortAdded    ListSort = "added"
	SortUses     ListSort = "uses"
	SortHealth   ListSort = "health"
	SortSource   ListSort = "source"
)

// ParseListSort parses a query sort parameter; empty defaults to SortLastUsed.
func ParseListSort(raw string) (ListSort, bool) {
	switch ListSort(raw) {
	case "", SortLastUsed:
		return SortLastUsed, true
	case SortName, SortKind, SortSize, SortAdded, SortUses, SortHealth, SortSource:
		return ListSort(raw), true
	default:
		return "", false
	}
}

// DefaultSortDesc reports the default sort direction when a caller omits dir.
func DefaultSortDesc(sort ListSort) bool {
	switch sort {
	case SortLastUsed, SortAdded, SortSize, SortUses:
		return true
	default:
		return false
	}
}

// ListQuery filters, sorts and cursor-pages the release index.
type ListQuery struct {
	Q           string
	Kind        Kind
	Health      *Health
	Sort        ListSort
	Desc        bool
	Limit       int
	Cursor      string
	SourceNames map[string]string
}

// ListPageResult is one page of release index rows and an opaque next cursor.
type ListPageResult struct {
	Entries         []Entry
	NextCursor      string
	SearchTruncated bool
}

// Lister pages the release index in ascending key order, after cursor.
type Lister interface {
	List(ctx context.Context, q string, kind Kind, health *Health, limit int, cursor string) ([]Entry, error)
}

// PageLister pages the release index with server-side sorting and keyset cursors.
type PageLister interface {
	ListPage(ctx context.Context, q ListQuery) (ListPageResult, error)
}

// LibraryTitleLister serves grouped title pages and their release drawers.
type LibraryTitleLister interface {
	ListLibraryTitles(context.Context, ListQuery) (ListPageResult, error)
	ListLibraryReleases(context.Context, string, string, int) (ListPageResult, error)
}

// ResolveSource turns a stored vault source identifier into a kind tag and
// display label using the caller's pre-fetched indexer name map.
func ResolveSource(raw string, names map[string]string) (kind, name string) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", ""
	}
	if n := strings.TrimSpace(names[id]); n != "" {
		return "indexer", n
	}
	switch {
	case id == "owner:upload":
		return "upload", "Uploaded"
	case id == LegacyAliasIndexer:
		return "legacy", "Legacy cache"
	case strings.HasPrefix(id, "import:"):
		return "import", "Imported"
	default:
		return "removed", "Removed indexer"
	}
}

func sourceSortKey(raw string, names map[string]string) string {
	_, name := ResolveSource(raw, names)
	return strings.ToLower(name)
}

// VerifyRecord samples the first, middle and last article of the largest file.
func VerifyRecord(ctx context.Context, r *Record, v Verifier) (bool, error) {
	var largest *nzb.File
	var size int64
	if r != nil && r.NZB != nil {
		if r.NZB.HasExecutablePayload() {
			return false, core.ErrNotMediaFile
		}
		for _, f := range r.NZB.Files {
			if f != nil && len(f.Segments) > 0 {
				if n := f.Bytes(); largest == nil || n > size {
					largest, size = f, n
				}
			}
		}
	}
	if largest == nil || v == nil {
		return false, errors.New("vault: article verification unavailable")
	}
	seg := largest.Segments
	var ids []string
	for _, i := range []int{0, len(seg) / 2, len(seg) - 1} {
		if len(ids) == 0 || ids[len(ids)-1] != seg[i].MessageID {
			ids = append(ids, seg[i].MessageID)
		}
	}
	return v.VerifyArticles(ctx, ids, largest.Groups)
}
