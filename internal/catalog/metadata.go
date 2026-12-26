package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func init() {
	store.Register("catalog", 25, `CREATE TABLE catalog_metadata_refs (
 provider TEXT NOT NULL, type TEXT NOT NULL, resource_id TEXT NOT NULL,
 key INTEGER NOT NULL, PRIMARY KEY(provider,type,resource_id));`)
}

type metadataRegistration struct{ provider core.MetadataProvider }

// RegisterMetadataProvider replaces one provider atomically. Unregistering also
// prevents an outstanding resolution from materializing after revocation.
func (c *Catalog) RegisterMetadataProvider(id string, provider core.MetadataProvider) {
	c.metadataMu.Lock()
	defer c.metadataMu.Unlock()
	if c.metadataProviders == nil {
		c.metadataProviders = map[string]*metadataRegistration{}
	}
	if provider == nil {
		delete(c.metadataProviders, id)
		return
	}
	c.metadataProviders[id] = &metadataRegistration{provider}
}

// HasMetadataRef reports whether a provider metadata reference is already
// cached locally in catalog_metadata_refs.
func (c *Catalog) HasMetadataRef(ctx context.Context, provider string, typ core.MediaType, resourceID string) bool {
	var cached int64
	return c.db.QueryRowContext(ctx, `SELECT key FROM catalog_metadata_refs WHERE provider=? AND type=? AND resource_id=?`, provider, string(typ), resourceID).Scan(&cached) == nil
}

// CachedMetadataMatch resolves the standard IDs in a list entry against
// Ether's own catalogue before the list asks its add-on for title details.
func (c *Catalog) CachedMetadataMatch(ctx context.Context, typ core.MediaType, ids core.IDs) core.RatingKey {
	if typ != core.TypeMovie && typ != core.TypeShow {
		return 0
	}
	var key core.RatingKey
	if ids.TMDB > 0 {
		key = core.MovieKey(ids.TMDB)
		if typ == core.TypeShow {
			key = core.ShowKey(ids.TMDB)
		}
	} else {
		var match identityMatch
		var err error
		key, match, err = findTitleIdentity(ctx, c.db, typ, ids, 0)
		if err != nil || !match.compatible() {
			return 0
		}
	}
	if key == 0 {
		return 0
	}
	title, err := c.StoredTitle(ctx, key)
	if err == nil && c.visibleTitle(title) && title.Type == typ && metadataMatches(title, ids) {
		return key
	}
	return 0
}

// MaterializeMetadata is called by collection/row builds, not by Get, Browse or
// Search. Existing canonical titles are reused without replacing their data.
// New records are available to the requesting collection but are not admitted
// to the global browse library just because a provider returned them.
func (c *Catalog) MaterializeMetadata(ctx context.Context, provider string, req core.MetadataRequest) (*core.Title, error) {
	if req.ID == "" || len(req.ID) > 2048 || (req.Type != core.TypeMovie && req.Type != core.TypeShow) {
		return nil, fmt.Errorf("metadata: unsupported or missing identity")
	}
	c.metadataMu.RLock()
	reg := c.metadataProviders[provider]
	c.metadataMu.RUnlock()
	if reg == nil {
		return nil, core.ErrNotAvailable
	}
	flightKey := provider + "\x00" + string(req.Type) + "\x00" + req.ID
	title, err := c.metadataFlights.Do(ctx, flightKey, func(ctx context.Context) (*core.Title, error) {
		// Registration is checked even for cached references: disabled providers
		// cannot keep supplying contributions through an old materialization handle.
		c.metadataMu.RLock()
		active := c.metadataProviders[provider] == reg
		c.metadataMu.RUnlock()
		if !active {
			return nil, core.ErrNotAvailable
		}
		var key int64
		err := c.db.QueryRowContext(ctx, `SELECT key FROM catalog_metadata_refs WHERE provider=? AND type=? AND resource_id=?`, provider, string(req.Type), req.ID).Scan(&key)
		if err == nil {
			t, err := c.StoredTitle(ctx, core.RatingKey(key))
			if err == nil {
				if !c.visibleTitle(t) {
					if hydrated := c.hydrateMaterializedRelease(ctx, core.RatingKey(key), t); hydrated != nil {
						t = hydrated
					}
				}
				return c.visibleMetadata(t)
			}
			if !errors.Is(err, core.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		title, err := reg.provider.ResolveMetadata(ctx, core.MetadataRequest{ID: req.ID, Type: req.Type})
		if err != nil {
			return nil, err
		}
		if title != nil && title.IDs.TMDB <= 0 {
			// Many add-ons (Cinemeta among them) name titles only by IMDb or
			// TVDB. Translating the provider's own ID to the canonical TMDB
			// identity is the same title, not a switch of identity source.
			c.adoptCanonicalTMDB(ctx, title)
		}
		if title != nil && title.IDs.TMDB <= 0 {
			return nil, core.ErrMetadataIdentity
		}
		if title == nil || title.Type != req.Type || strings.TrimSpace(title.Title) == "" {
			return nil, fmt.Errorf("metadata: provider must return a matching movie/show with a canonical TMDB identity")
		}
		canonical := core.MovieKey(title.IDs.TMDB)
		if title.Type == core.TypeShow {
			canonical = core.ShowKey(title.IDs.TMDB)
		}
		if canonical.Kind() != sourceTitleKind(title.Type) || canonical.TMDB() != title.IDs.TMDB {
			return nil, fmt.Errorf("metadata: canonical ID is out of range")
		}
		if title.Key != 0 && title.Key != canonical {
			return nil, fmt.Errorf("metadata: returned key is not canonical")
		}
		record := *title
		record.Key = canonical
		var releaseDates *tmdb.ReleaseDates
		if c.needsMaterializedReleaseHydration(&record) {
			releaseDates = c.fetchMaterializedRelease(ctx, &record)
		}
		// Hold registration through the local commit, never through network I/O.
		c.metadataMu.RLock()
		defer c.metadataMu.RUnlock()
		if c.metadataProviders[provider] != reg {
			return nil, core.ErrNotAvailable
		}
		existing, err := c.StoredTitle(ctx, canonical)
		if err == nil {
			if !matchIdentity(existing.IDs, record.IDs).compatible() {
				return nil, core.ErrMetadataIdentity
			}
			if (existing.Released.IsZero() && !record.Released.IsZero()) || (!existing.HomeReleaseChecked && releaseDates != nil) {
				browsable, detail := false, false
				if st, lerr := c.loadByKey(ctx, canonical); lerr == nil {
					browsable, detail = st.browsable, st.detail
				}
				updated := *existing
				if updated.Released.IsZero() && !record.Released.IsZero() {
					updated.Released = record.Released
					if updated.Year == 0 {
						updated.Year = record.Year
					}
				}
				if uerr := c.upsert(ctx, updated, upsertOpts{browsable: browsable, detail: detail, releaseDates: releaseDates, checkIdentity: true}); uerr == nil {
					if reloaded, rerr := c.StoredTitle(ctx, canonical); rerr == nil {
						existing = reloaded
					}
				}
			}
			record = *existing
		} else {
			if !errors.Is(err, core.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			// An add-on's record has no seasons, cast or extras. It is not
			// complete while TMDB can still be asked for them.
			if err = c.upsert(ctx, record, upsertOpts{detail: !c.TMDBConfigured(), releaseDates: releaseDates, checkIdentity: true}); err != nil {
				return nil, err
			}
			if reloaded, rerr := c.StoredTitle(ctx, canonical); rerr == nil {
				record = *reloaded
			}
		}
		err = c.saveMetadataRef(ctx, provider, req, canonical, title.IDs)
		if err != nil {
			return nil, err
		}
		return c.visibleMetadata(&record)
	})
	if err != nil {
		return nil, err
	}
	// Expectations belong to each caller, including cache hits and callers
	// coalesced behind a request with different expected IDs.
	if !metadataMatches(title, req.IDs) {
		return nil, fmt.Errorf("metadata: returned identity does not match the request")
	}
	return title, nil
}

func (c *Catalog) saveMetadataRef(ctx context.Context, provider string, req core.MetadataRequest, key core.RatingKey, ids core.IDs) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, _, err := lockTitleRow(ctx, tx, key, store.DialectOf(c.db) == store.Postgres); err != nil {
		return err
	}
	_, match, err := titleIdentityAt(ctx, tx, key, req.Type, ids)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !match.compatible() {
		return core.ErrMetadataIdentity
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_metadata_refs(provider,type,resource_id,key) VALUES(?,?,?,?)
 ON CONFLICT(provider,type,resource_id) DO UPDATE SET key=excluded.key`, provider, req.Type, req.ID, key); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *Catalog) needsMaterializedReleaseHydration(t *core.Title) bool {
	if t == nil || !c.TMDBConfigured() {
		return false
	}
	if t.Released.IsZero() {
		return true
	}
	return t.Type == core.TypeMovie && c.config().ReleaseMode == config.ModeDigital && !t.HomeReleaseChecked && !HomeReleaseAgeAdmitted(t, c.now())
}

func (c *Catalog) fetchMaterializedRelease(ctx context.Context, record *core.Title) *tmdb.ReleaseDates {
	if record == nil || !c.TMDBConfigured() {
		return nil
	}
	switch record.Type {
	case core.TypeMovie:
		d, err := c.tmdb().MovieDetails(ctx, record.IDs.TMDB)
		if err != nil || d == nil {
			return nil
		}
		if record.Released.IsZero() {
			parsed := c.movieDetailsToTitle(ctx, d)
			record.Released = parsed.Released
			if record.Year == 0 {
				record.Year = parsed.Year
			}
		}
		if d.ReleaseDates != nil {
			return d.ReleaseDates
		}
		return &tmdb.ReleaseDates{}
	case core.TypeShow:
		if !record.Released.IsZero() {
			return nil
		}
		d, err := c.tmdb().TVDetails(ctx, record.IDs.TMDB)
		if err != nil || d == nil {
			return nil
		}
		parsed := c.tvDetailsToTitle(ctx, d)
		record.Released = parsed.Released
		if record.Year == 0 {
			record.Year = parsed.Year
		}
	}
	return nil
}

func (c *Catalog) hydrateMaterializedRelease(ctx context.Context, key core.RatingKey, current *core.Title) *core.Title {
	if !c.needsMaterializedReleaseHydration(current) {
		return nil
	}
	updated := *current
	releaseDates := c.fetchMaterializedRelease(ctx, &updated)
	if releaseDates == nil && updated.Released.Equal(current.Released) {
		return nil
	}
	browsable, detail := false, false
	if st, err := c.loadByKey(ctx, key); err == nil {
		browsable, detail = st.browsable, st.detail
	}
	if err := c.upsert(ctx, updated, upsertOpts{browsable: browsable, detail: detail, releaseDates: releaseDates, checkIdentity: true}); err != nil {
		return nil
	}
	reloaded, err := c.StoredTitle(ctx, key)
	if err != nil {
		return nil
	}
	return reloaded
}

// adoptCanonicalTMDB fills a provider title's TMDB ID from its IMDb or TVDB
// ID through the catalogue's external-ID lookup (local first, then TMDB).
func (c *Catalog) adoptCanonicalTMDB(ctx context.Context, title *core.Title) {
	key, match, err := findTitleIdentity(ctx, c.db, title.Type, title.IDs, 0)
	if err != nil || !match.compatible() {
		return
	}
	if key != 0 {
		ids, match, err := titleIdentityAt(ctx, c.db, key, title.Type, title.IDs)
		if err != nil || !match.compatible() {
			return
		}
		if ids.TMDB > 0 {
			title.IDs.TMDB = ids.TMDB
			return
		}
	}
	var canonical int64
	for _, source := range c.metadataSources.Configured() {
		caps := source.Capabilities()
		if title.Type == core.TypeMovie && !caps.Movies || title.Type == core.TypeShow && !caps.Shows {
			continue
		}
		refs, err := source.FindByExternal(ctx, title.IDs, title.Type)
		if err != nil || len(refs) == 0 {
			continue
		}
		if len(refs) != 1 {
			return
		}
		ref := refs[0]
		if ref.Source != source.ID() || ref.Type != title.Type || ref.ID == "" {
			continue
		}
		found, err := source.Lookup(ctx, ref)
		if err != nil || found == nil || found.Adult || found.Type != title.Type {
			continue
		}
		ids, err := sourceReferenceIDs(ref, found.IDs)
		if err != nil || !matchIdentity(ids, title.IDs).compatible() {
			return
		}
		if ids.TMDB > 0 {
			if canonical != 0 && canonical != ids.TMDB {
				return
			}
			canonical = ids.TMDB
		}
	}
	title.IDs.TMDB = canonical
}

func metadataMatches(t *core.Title, ids core.IDs) bool {
	return t != nil && matchIdentity(t.IDs, ids) == identityExact
}
func (c *Catalog) visibleMetadata(t *core.Title) (*core.Title, error) {
	if !c.visibleTitle(t) {
		return nil, fmt.Errorf("%w: %w", core.ErrNotFound, core.ErrMetadataFiltered)
	}
	return t, nil
}
