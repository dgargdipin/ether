package catalog

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type libraryMembers struct {
	source string
	keys   map[core.RatingKey]core.MediaType
}

type libraryMembershipCache struct {
	pendingMu sync.Mutex
	pending   map[string]struct{}
	bus       atomic.Pointer[clusterbus.Invalidator]
	mu        sync.Mutex
	snapshot  atomic.Pointer[map[core.LibraryID]libraryMembers]
}

// arrLibrarySQL identifies Arr-backed catalogue libraries using the same
// definition for direct access, visibility predicates and the in-memory set.
func (c *Catalog) arrLibrarySQL() (source, condition string) {
	source = "json_extract(l.sources,'$[0]')"
	length := "json_array_length(l.sources)"
	if store.DialectOf(c.db) == store.Postgres {
		source = "(l.sources::jsonb->>0)"
		length = "jsonb_array_length(l.sources::jsonb)"
	}
	return source, "l.deleted=0 AND l.source='catalogue' AND " + length + "=1 AND " + source + " LIKE 'arr:%'"
}

// RefreshLibraryMembership publishes a whole generation after a membership
// change. Readers of a prior generation can finish without locks or queries.
func (c *Catalog) RefreshLibraryMembership(ctx context.Context, source string) error {
	err := c.reloadLibraryMembership(ctx, source)
	c.libraryMembership.bus.Load().Notify(source)
	return err
}

// QueueLibraryMembershipRefresh keeps the rebuild off owner and webhook requests.
func (c *Catalog) QueueLibraryMembershipRefresh(source string) {
	c.CatalogueSourcesChanged()
	cache := &c.libraryMembership
	cache.pendingMu.Lock()
	defer cache.pendingMu.Unlock()
	if cache.pending != nil {
		cache.pending[source] = struct{}{}
		return
	}
	if !c.beginBackground() {
		return
	}
	cache.pending = map[string]struct{}{source: {}}
	go func() {
		defer c.background.Done()
		for {
			cache.pendingMu.Lock()
			pending := cache.pending
			if len(pending) == 0 {
				cache.pending = nil
				cache.pendingMu.Unlock()
				return
			}
			cache.pending = make(map[string]struct{})
			cache.pendingMu.Unlock()
			for source := range pending {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				err := c.RefreshLibraryMembership(ctx, source)
				cancel()
				if err != nil {
					c.log.Error("refresh library membership", "source", source, "err", err)
				}
			}
		}
	}()
}

// SetLibraryMembershipBus keeps each frontend node's rule cache current.
func (c *Catalog) SetLibraryMembershipBus(bus clusterbus.Bus) {
	iv := clusterbus.NewInvalidator(bus, "arr_rule_membership", c.log, func(ctx context.Context, sources []string, all bool) {
		if all {
			sources = []string{""}
		}
		for _, source := range sources {
			if err := c.reloadLibraryMembership(ctx, source); err != nil {
				c.log.Error("reload library membership", "source", source, "err", err)
			}
		}
	})
	c.libraryMembership.bus.Swap(iv).Close()
}

func (c *Catalog) reloadLibraryMembership(ctx context.Context, changedSource string) error {
	c.libraryMembership.mu.Lock()
	defer c.libraryMembership.mu.Unlock()
	sets := make(map[core.LibraryID]libraryMembers)
	if changedSource == "" || !core.IsLocalCatalogueSource(changedSource) {
		source, library := c.arrLibrarySQL()
		var args []any
		if changedSource != "" {
			library += " AND " + source + "=?"
			args = append(args, changedSource)
		}
		rows, err := c.db.QueryContext(ctx, "SELECT l.id,"+source+",COALESCE(d.key,0),COALESCE(d.kind,'') FROM libraries l "+
			"LEFT JOIN arr_downloaded_titles d ON d.source_id="+source+" AND (l.media_type='' OR l.media_type=d.kind) WHERE "+library, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id core.LibraryID
			var sourceID string
			var key core.RatingKey
			var kind core.MediaType
			if err := rows.Scan(&id, &sourceID, &key, &kind); err != nil {
				return err
			}
			set, ok := sets[id]
			if !ok {
				set = libraryMembers{source: sourceID, keys: make(map[core.RatingKey]core.MediaType)}
				sets[id] = set
			}
			if key != 0 {
				set.keys[key] = kind
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	if changedSource == "" || core.IsLocalCatalogueSource(changedSource) {
		localWhere := "l.deleted=0 AND l.source='local-folders'"
		var localArgs []any
		if libID, ok := parseLocalLibrarySource(changedSource); ok {
			localWhere += " AND l.id=?"
			localArgs = append(localArgs, libID)
			changedSource = core.LocalCatalogueSource(core.LibraryID(libID))
		}
		localRows, err := c.db.QueryContext(ctx,
			"SELECT l.id, COALESCE(lcm.key,0) FROM libraries l LEFT JOIN libraries_catalogue_members lcm ON lcm.source_id=('local:' || CAST(l.id AS TEXT)) WHERE "+localWhere,
			localArgs...)
		if err != nil {
			return err
		}
		defer localRows.Close()
		for localRows.Next() {
			var id core.LibraryID
			var key core.RatingKey
			if err := localRows.Scan(&id, &key); err != nil {
				return err
			}
			sourceID := core.LocalCatalogueSource(id)
			set, ok := sets[id]
			if !ok {
				set = libraryMembers{source: sourceID, keys: make(map[core.RatingKey]core.MediaType)}
				sets[id] = set
			}
			switch key.Kind() {
			case core.KindMovie:
				set.keys[key] = core.TypeMovie
			case core.KindShow:
				set.keys[key] = core.TypeShow
			}
		}
		if err := localRows.Err(); err != nil {
			return err
		}
	}
	if old := c.libraryMembership.snapshot.Load(); changedSource != "" && old != nil {
		for id, set := range *old {
			if _, replaced := sets[id]; !replaced && set.source != changedSource {
				sets[id] = set
			}
		}
	}
	c.libraryMembership.snapshot.Store(&sets)
	c.CatalogueSourcesChanged()
	return nil
}

func (c *Catalog) bindLibraryMembership(id core.LibraryID, op string) (string, []any, func(*core.Title) bool) {
	source, library := c.arrLibrarySQL()
	// The download table is the SQL membership cache, updated in the same
	// transaction as the Arr snapshot. Its covering index bounds each probe.
	arrMember := "EXISTS (SELECT 1 FROM arr_downloaded_titles d WHERE d.source_id=" + source +
		" AND d.kind=t.type AND d.key=t.key AND (l.media_type='' OR l.media_type=d.kind) LIMIT 1 OFFSET 0)"
	localSourceKey := core.CatalogueSourceStorageKey(core.LocalCatalogueSource(id))
	localMember := "EXISTS (SELECT 1 FROM libraries_catalogue_members lcm WHERE lcm.source_id=? AND lcm.key=t.key AND (l.media_type='' OR l.media_type=t.type) LIMIT 1 OFFSET 0)"
	if op == "isNot" {
		arrMember = "NOT " + arrMember
		localMember = "NOT " + localMember
	}
	sqlCond := "EXISTS (SELECT 1 FROM libraries l WHERE l.id=? AND ((" + library + " AND " + arrMember + ") OR (l.deleted=0 AND l.source='local-folders' AND " + localMember + ")))"
	return sqlCond, []any{id, localSourceKey}, func(t *core.Title) bool {
		sets := c.libraryMembership.snapshot.Load()
		if sets == nil || t == nil {
			return false
		}
		set, exists := (*sets)[id]
		kind, member := set.keys[t.Key]
		return exists && (member && kind == t.Type) == (op == "is")
	}
}
