package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

const maxLibrarySourceIDBytes = 16384

// List source IDs carry the media type and the same source parameters used by
// collection specs. The ID is reusable in library creation, preview and edits.
func decodeLibrarySource(id string) (string, core.CollectionSource, error) {
	var source core.CollectionSource
	media, raw, ok := strings.Cut(strings.TrimPrefix(id, core.ListCatalogueSourcePrefix), ":")
	if !ok || len(id) > maxLibrarySourceIDBytes || json.Unmarshal([]byte(raw), &source) != nil {
		return "", source, fmt.Errorf("invalid list source")
	}
	return media, source, collections.ValidateLibrarySource(source, media)
}

func libraryCatalogueSources(libs []core.Library, picker bool) []catalogueSource {
	descriptors := collections.LibrarySourceDescriptors()
	out := []catalogueSource{}
	if picker {
		out = append(out, catalogueSource{ID: "collection", Name: "From a collection", Group: "collection", Enabled: true, Health: "ok", Libraries: []catalogueLibrary{}})
	}
	byKind := make(map[string]catalogueSource, len(descriptors))
	for _, desc := range descriptors {
		row := catalogueSource{
			ID: desc.ID, Name: desc.Label.Source, Group: "list", Descriptor: &desc,
			MediaTypes: collections.LibrarySourceMediaTypes(desc.ID), Enabled: true,
			Health: "unknown", Libraries: []catalogueLibrary{},
		}
		byKind[desc.ID] = row
		if picker {
			out = append(out, row)
		}
	}
	seen := map[string]bool{}
	for _, lib := range libs {
		for _, id := range lib.Sources {
			if !strings.HasPrefix(id, core.ListCatalogueSourcePrefix) || seen[id] {
				continue
			}
			seen[id] = true
			media, source, err := decodeLibrarySource(id)
			if err != nil {
				continue
			}
			row := byKind[source.Kind]
			row.ID, row.MediaTypes, row.Parameters = id, []string{media}, &source
			out = append(out, row)
		}
	}
	return out
}

func scheduledCatalogueSource(id string) bool {
	return core.IsArrCatalogueSource(id) || strings.HasPrefix(id, core.ListCatalogueSourcePrefix)
}

// Mark the source due. Membership stays readable while the scheduler works.
func (a *App) queueCatalogueSync(ctx context.Context, id string) error {
	key := core.CatalogueSourceStorageKey(id)
	var err error
	if core.IsArrCatalogueSource(id) {
		_, err = a.db.ExecContext(ctx, `INSERT INTO libraries_catalogue_state(source_id,refreshed) VALUES(?,?)
			ON CONFLICT(source_id) DO UPDATE SET refreshed=excluded.refreshed,listed=0,last_error=''
			WHERE libraries_catalogue_state.refreshed<>excluded.refreshed`, key, arrCatalogueSyncing)
	} else {
		_, err = a.db.ExecContext(ctx, `UPDATE libraries_catalogue_state SET refreshed=0,last_error='' WHERE source_id=?`, key)
	}
	if err == nil {
		a.wakeCatalogueSync()
	}
	return err
}

func (a *App) wakeCatalogueSync() {
	select {
	case a.catalogueWake <- struct{}{}:
	default:
	}
}

func (a *App) runCatalogueSync(ctx context.Context) {
	if a.catalog == nil || a.collections == nil {
		return
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	a.reconcileArrWebhooks(ctx, true)
	for ctx.Err() == nil {
		a.refreshArrDownloadClients(ctx)
		a.refreshDueCatalogueSources(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			a.reconcileArrWebhooks(ctx, false)
		case <-a.catalogueWake:
		}
	}
}

func (a *App) refreshDueCatalogueSources(ctx context.Context) {
	if a.libraries == nil {
		return
	}
	libs, err := a.libraries.ListCurrent(ctx)
	if err != nil {
		return
	}
	seen := map[string]bool{}
	var due []string
	consider := func(id string, queuedOnly bool) {
		if !scheduledCatalogueSource(id) || seen[id] {
			return
		}
		seen[id] = true
		if core.IsArrCatalogueSource(id) {
			if _, ok := a.arrConnection(id); !ok {
				return
			}
		}
		var refreshed int64
		_ = a.db.QueryRowContext(ctx, `SELECT refreshed FROM libraries_catalogue_state WHERE source_id=?`, core.CatalogueSourceStorageKey(id)).Scan(&refreshed)
		if queuedOnly && refreshed != arrCatalogueSyncing {
			delete(seen, id)
			return
		}
		if time.Since(time.Unix(refreshed, 0)) >= time.Hour {
			due = append(due, id)
		}
	}
	for _, row := range a.cfg.Read().ArrIntegrations {
		consider(core.ArrCatalogueSourcePrefix+row.ID, row.Mode != "full" && row.ArrPath == "")
	}
	for _, lib := range libs {
		for _, id := range lib.Sources {
			consider(id, false)
		}
	}
	for batch := range slices.Chunk(due, catalogueSyncSlots) {
		if ctx.Err() != nil {
			return
		}
		_ = a.catalog.BrowseSourceLibrary(withForceCatalogueSync(ctx), batch)
	}
}
