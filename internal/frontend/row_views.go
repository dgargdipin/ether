package frontend

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

type rowSnapshotReader interface {
	SnapshotRows(context.Context, RowRequest) ([]Row, error)
}

// ReadRowSnapshot reads authorized rows without issuing interaction receipts
// when the host supports snapshots. Otherwise it uses the standard row read.
func ReadRowSnapshot(ctx context.Context, experience Experience, req RowRequest) ([]Row, error) {
	if reader, ok := experience.(rowSnapshotReader); ok {
		return reader.SnapshotRows(ctx, req)
	}
	return experience.Rows(ctx, req)
}

type rowSnapshotProjectionKey struct{}

type rowSnapshotProjection struct {
	key     string
	project func([]Row) []Row
}

// WithRowSnapshotProjection describes which entries a snapshot consumer will
// deliver. The cache key identifies that projection within the same surface.
func WithRowSnapshotProjection(ctx context.Context, key string, project func([]Row) []Row) context.Context {
	return context.WithValue(ctx, rowSnapshotProjectionKey{}, rowSnapshotProjection{key, project})
}

// RowSnapshotProjection returns the delivery projection, if one was requested.
func RowSnapshotProjection(ctx context.Context) (string, func([]Row) []Row) {
	projection, _ := ctx.Value(rowSnapshotProjectionKey{}).(rowSnapshotProjection)
	return projection.key, projection.project
}

// WithoutRowSnapshotProjection keeps a delivery window out of nested reads.
func WithoutRowSnapshotProjection(ctx context.Context) context.Context {
	return context.WithValue(ctx, rowSnapshotProjectionKey{}, rowSnapshotProjection{})
}

// ReadDistinctItemPage reads bounded windows and deduplicates projected items
// before applying the offset. A nil compare visits sources in order.
// Set firstDistinct only when the first source projects one unique item per title.
func ReadDistinctItemPage[T any, K comparable](
	sources []string, q ItemQuery, window, maxScanned int, firstDistinct bool,
	read func(string, ItemQuery) (Page, error), project func([]Title) ([]T, error),
	key func(T) K, compare func(T, T) int,
) ([]T, error) {
	if len(sources) == 0 || q.Limit == 0 {
		return nil, nil
	}
	q.NoTotal, q.SuppressExpand = true, true
	// An indexed offset is already distinct within a unique first source.
	// Crossing sources needs the skipped IDs for deduplication. A sorted
	// merge needs to consider items from every source before skipping.
	if firstDistinct && compare == nil && q.Offset >= window {
		indexed := q
		indexed.IndexedOnly = true
		page, err := read(sources[0], indexed)
		if err == nil && (len(page.Items) == q.Limit || len(sources) == 1) {
			return project(page.Items)
		}
		if err != nil && !errors.Is(err, ErrNotAvailable) {
			return nil, err
		}
	}
	readWindow := func(source string, offset, limit int) (paging.Window[T], error) {
		query := q
		query.Offset, query.Limit = offset, limit
		page, err := read(source, query)
		if err != nil {
			return paging.Window[T]{}, err
		}
		items, err := project(page.Items)
		scanned := len(page.Items)
		done := scanned < limit || page.TotalExact && offset+scanned >= page.Total
		return paging.Window[T]{Items: items, Scanned: scanned, Done: done}, err
	}
	collector := paging.NewDistinctPage[K, T](q.Offset, q.Limit)
	if err := paging.WalkWindows(sources, window, maxScanned, readWindow, compare, func(item T) bool {
		collector.Add(key(item), item)
		return !collector.Full()
	}); err != nil {
		return nil, err
	}
	return collector.Items, nil
}

// RowView identifies one server-owned, viewer/device/surface-scoped visit.
// ID binds one immutable snapshot and changes on refresh.
type RowView struct {
	// ExpiresAt bounds caching of this immutable visit. Zero means unknown.
	ExpiresAt time.Time
	ID        string
	// Key is the row's identity across visits: the experience row id
	// (Row.ID, e.g. "home.continue"), which stays put when ID is re-minted.
	Key         string
	Title, Kind string
	Purpose     RowPurpose
	Layout      RowLayout
	Rank        int
}

type RowViewRequest struct {
	Viewer    *Viewer
	Device    Device
	Protocol  Protocol
	Placement Placement
	ViewID    string
	Tab       string
	Item      RatingKey
	// Refresh starts new snapshots and invalidates earlier page generations.
	Refresh bool
}

type RowViewPageRequest struct {
	Viewer        *Viewer
	Device        Device
	Protocol      Protocol
	ID            string
	Offset, Limit int
	Kinds         []RowEntryKind
}

// RowViewDescription carries the presentation and placement of an authorized snapshot.
type RowViewDescription struct {
	RowView
	Collection  RatingKey
	Placement   Placement
	ViewID, Tab string
	Item        RatingKey
}

type RowViewPage struct {
	Description *RowViewDescription
	// ExpiresAt is the earliest expiry of the visit and its page receipts.
	ExpiresAt        time.Time
	RankedTop10      bool
	Entries          []RowEntry
	ImpressionHandle string
	Total            int
	TotalExact       bool
	More             bool
	// Truncated means the snapshot is a bounded prefix of the source row.
	// More only indicates entries available in this snapshot.
	Truncated bool
}

// RowViews is optional; IDs are not credentials. Implementations
// must reauthorize each call and issue page-scoped interaction handles.
type RowViews interface {
	ListRowViews(context.Context, RowViewRequest) ([]RowView, error)
	ResolveRowView(context.Context, RowViewPageRequest) (RowViewPage, error)
}

// RowViewPages resolves one bounded group of pages in request order. Every
// page belongs to the same viewer/device/surface; admission remains atomic.
type RowViewPages interface {
	ResolveRowViews(context.Context, []RowViewPageRequest) ([]RowViewPage, error)
}

// RowViewValidator rechecks a bounded set of published visits without
// creating new snapshots or issuing interaction handles.
type RowViewValidator interface {
	ValidateRowViews(context.Context, []RowViewPageRequest) error
}
