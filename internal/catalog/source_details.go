package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type metadataDefaultLoader func(context.Context, *core.Title) (core.MetadataSourceID, error)

func (c *Catalog) SetMetadataSourceDefault(load func(context.Context, *core.Title) (core.MetadataSourceID, error)) {
	if load == nil {
		c.metadataSourceDefault.Store(nil)
		return
	}
	fn := metadataDefaultLoader(load)
	c.metadataSourceDefault.Store(&fn)
}

func (c *Catalog) titleDetailsSource(ctx context.Context, t *core.Title) (core.MetadataSourceID, error) {
	if load := c.metadataSourceDefault.Load(); load != nil && ctx.Value(resolvingEpisodeDefault{}) == nil {
		src, err := (*load)(context.WithValue(ctx, resolvingEpisodeDefault{}, true), t)
		if err != nil || src != "" {
			return src, err
		}
	}
	var source core.MetadataSourceID
	err := c.db.QueryRowContext(ctx, `SELECT provider FROM catalog_title_detail_source WHERE key=?`, t.Key).Scan(&source)
	if err == nil {
		return source, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if t.IDs.TMDB > 0 {
		return core.MetadataTMDB, nil
	}
	if t.IDs.TVDB > 0 {
		return core.MetadataTVDB, nil
	}
	return "", nil
}

// TitleSourceRef resolves title's reference in source's namespace, consulting
// stored identities before falling back to FindByExternal.
func (c *Catalog) TitleSourceRef(ctx context.Context, title *core.Title, source core.MetadataSource) (core.ProviderRef, error) {
	if title == nil || source == nil {
		return core.ProviderRef{}, core.ErrNotFound
	}
	return c.titleSourceRef(ctx, title, source)
}

func (c *Catalog) titleSourceRef(ctx context.Context, title *core.Title, source core.MetadataSource) (core.ProviderRef, error) {
	if title.Type == core.TypeShow {
		return c.providerShow(ctx, title, source)
	}
	ref := core.ProviderRef{Source: source.ID(), Type: title.Type}
	switch source.ID() {
	case core.MetadataTMDB:
		if title.IDs.TMDB > 0 {
			ref.ID = strconv.FormatInt(title.IDs.TMDB, 10)
		}
	case core.MetadataTVDB:
		if title.IDs.TVDB > 0 {
			ref.ID = strconv.FormatInt(title.IDs.TVDB, 10)
		}
	case core.MetadataFanart:
		switch title.Type {
		case core.TypeMovie:
			if title.IDs.TMDB > 0 {
				ref.ID = strconv.FormatInt(title.IDs.TMDB, 10)
			} else if title.IDs.IMDB != "" {
				ref.ID = title.IDs.IMDB
			}
		case core.TypeSeason:
			if title.ShowIDs.TVDB > 0 {
				ref.ID = fmt.Sprintf("%d:%d", title.ShowIDs.TVDB, title.Season)
			}
		}
	}
	if ref.ID != "" {
		return ref, nil
	}
	err := c.db.QueryRowContext(ctx, `SELECT provider_id FROM catalog_identity WHERE key=? AND provider=? AND kind=? ORDER BY seq LIMIT 1`, title.Key, source.ID(), title.Key.Kind()).Scan(&ref.ID)
	if err == nil {
		return ref, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ref, err
	}
	refs, err := source.FindByExternal(ctx, title.IDs, title.Type)
	if err != nil {
		return ref, err
	}
	if len(refs) != 1 || refs[0].Source != source.ID() || refs[0].Type != title.Type || refs[0].ID == "" {
		return ref, core.ErrNotFound
	}
	return refs[0], nil
}

// sourceTitleDetails serves the cached title for an unavailable provider. The
// explicit refresh path instead reports that it cannot load fresh details.
func (c *Catalog) sourceTitleDetails(ctx context.Context, t *core.Title, source core.MetadataSourceID, force bool) (*core.Title, error) {
	src := c.metadataSources.Get(source)
	if src == nil || !src.Configured() {
		if force {
			return nil, core.ErrUnsupported
		}
		return t, nil
	}
	var stored core.MetadataSourceID
	var fetched int64
	err := c.db.QueryRowContext(ctx, `SELECT provider,fetched_at FROM catalog_title_detail_source WHERE key=?`, t.Key).Scan(&stored, &fetched)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if !force && stored == source && c.orderFresh(fetched) {
		return t, nil
	}
	ref, err := c.titleSourceRef(ctx, t, src)
	if err != nil {
		if !force && ctx.Err() == nil {
			return t, nil
		}
		return nil, err
	}
	if !force && noReadWait(ctx) {
		seed := cloneTitle(*t)
		key := fmt.Sprintf("source-detail:%s:%s", source, t.Key)
		var wait time.Duration
		if stored != source && core.ColdDetail(ctx, t.Key) {
			// A first open can still get the provider payload from the
			// shared fill. Stored details never wait for a refresh.
			wait = hydrateWait
			ctx = WithReadWaitBudget(ctx, wait)
		}
		loaded, err := c.hydrateValue(ctx, key, wait, func(bg context.Context) (any, error) {
			return c.fetchSourceTitleDetails(bg, &seed, src, ref, false)
		})
		if err != nil {
			return t, nil
		}
		resolved := cloneTitle(*loaded.(*core.Title))
		return &resolved, nil
	}
	return c.fetchSourceTitleDetails(ctx, t, src, ref, force)
}

func (c *Catalog) fetchSourceTitleDetails(ctx context.Context, t *core.Title, src core.MetadataSource, ref core.ProviderRef, force bool) (*core.Title, error) {
	fresh, err := src.Lookup(ctx, ref)
	if err != nil {
		if !force {
			return t, nil
		}
		return nil, err
	}
	if fresh == nil || fresh.Adult || fresh.Type != t.Type {
		if !force {
			return t, nil
		}
		return nil, core.ErrNotFound
	}
	fresh.IDs, err = sourceReferenceIDs(ref, fresh.IDs)
	if err != nil || !matchIdentity(t.IDs, fresh.IDs).compatible() {
		if !force {
			return t, nil
		}
		return nil, core.ErrMetadataIdentity
	}
	fresh.Key, fresh.IDs = t.Key, mergeSourceIDs(fresh.IDs, t.IDs)
	if err := c.reconcileTitleIdentity(ctx, fresh); err != nil {
		return nil, err
	}
	if err := c.storeSourceDetails(ctx, fresh, src.ID(), true); err != nil {
		return nil, err
	}
	return c.storedTitle(ctx, fresh.Key)
}

func (c *Catalog) refreshSourceTree(ctx context.Context, t *core.Title, source core.MetadataSourceID) (*core.Title, error) {
	refreshCtx := core.WithMetadataRefresh(ctx)
	fresh, err := c.sourceTitleDetails(refreshCtx, t, source, true)
	if err != nil || t.Type != core.TypeShow {
		return fresh, err
	}
	order, err := c.effectiveEpisodeOrder(ctx, fresh)
	if err != nil {
		return nil, err
	}
	provider := c.metadataSources.Get(order.Order.Source)
	if provider == nil || !provider.Configured() {
		return fresh, nil
	}
	ref, err := c.providerShow(ctx, fresh, provider)
	if err != nil {
		return nil, err
	}
	rows, err := provider.Seasons(refreshCtx, ref, order.Order)
	if err != nil {
		return nil, err
	}
	if order.Order.Source == core.MetadataTMDB && strings.HasPrefix(order.Order.Kind, "group:") {
		// Seasons refreshed the shared group payload. Reuse it for all its
		// coordinates instead of re-downloading the same group for each.
		refreshCtx = ctx
	}

	episodes := make(map[int][]core.EpisodeDetail, len(rows))
	for _, season := range rows {
		items, err := provider.Episodes(refreshCtx, ref, order.Order, season.Season)
		if err != nil {
			return nil, err
		}
		episodes[season.Season] = items
	}
	if err := c.storeOrderTree(ctx, fresh, order.Order, rows, episodes); err != nil {
		return nil, err
	}
	c.cacheReleaseCrosswalk(ctx, fresh, order.Order)
	return fresh, nil
}
