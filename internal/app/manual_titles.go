package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (a *App) CreateManualTitle(ctx context.Context, input catalog.ManualTitleInput, source *core.ManualTitleSource) (*core.Title, error) {
	if len(input.Collections) > 16 || len(input.Seasons) > 100 || input.Type == "show" && source != nil {
		return nil, core.ErrUnsupported
	}
	typ := core.TypeMovie
	if input.Type == "show" {
		typ = core.TypeShow
	}
	if input.LibraryID != 0 {
		lib, err := a.libraries.Get(ctx, input.LibraryID)
		if err != nil {
			return nil, err
		}
		if lib.ArrBacked() || lib.MediaType != typ || (lib.Source != core.LibraryBuiltin && lib.Source != core.LibraryCatalog && lib.Source != core.LibraryCollection) {
			return nil, core.ErrUnsupported
		}
		if lib.Source == core.LibraryCollection {
			id := strconv.FormatInt(lib.CollectionID, 10)
			if !slices.Contains(input.Collections, id) {
				input.Collections = append(input.Collections, id)
			}
		}
	}
	var attached *core.ManualTitleSource
	if source != nil {
		ss := a.streamSources()
		if ss == nil {
			return nil, core.ErrUnsupported
		}
		normalized, err := ss.NormalizeManualSource(ctx, *source)
		if err != nil {
			return nil, err
		}
		attached = &normalized
	}
	total := 0
	for si := range input.Seasons {
		total += len(input.Seasons[si].Episodes)
	}
	if total > catalog.MaxManualEpisodes {
		return nil, core.ErrUnsupported
	}
	for _, season := range input.Seasons {
		for i, ep := range season.Episodes {
			if ep.Source == nil {
				continue
			}
			ss := a.streamSources()
			if ss == nil || ep.Source.Kind != "file" {
				return nil, core.ErrUnsupported
			}
			normalized, err := ss.NormalizeManualSource(ctx, *ep.Source)
			if err != nil {
				return nil, err
			}
			season.Episodes[i].Source = &normalized
		}
	}
	var changed []int64
	sortIDs := slices.Clone(input.Collections)
	slices.Sort(sortIDs)
	title, err := a.catalog.CreateManualTitle(ctx, input, func(tx *sql.Tx, key core.RatingKey) error {
		for _, id := range slices.Compact(sortIDs) {
			changedID, err := collections.AddExplicitTitle(ctx, tx, id, key)
			if err != nil {
				return err
			}
			changed = append(changed, changedID)
		}
		return nil
	}, attached)
	if err == nil && len(changed) != 0 && a.collections != nil {
		a.collections.TitleMatchesChanged(changed)
	}
	return title, err
}

func (a *App) EditTitle(ctx context.Context, key core.RatingKey, edit catalog.TitleEdit) error {
	if err := a.catalog.EditTitle(ctx, key, edit); err != nil {
		return err
	}
	if a.resolver != nil {
		a.resolver.InvalidateDetailVariants()
	}
	return nil
}

func (a *App) EditOwnerTitle(ctx context.Context, key core.RatingKey, fields map[string]json.RawMessage, lock, unlock []string) error {
	return a.EditTitle(ctx, key, catalog.TitleEdit{Fields: fields, Lock: lock, Unlock: unlock})
}

func (a *App) TitleLocks(ctx context.Context, key core.RatingKey) ([]string, error) {
	return a.catalog.TitleLocks(ctx, key)
}

func (a *App) EditableTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	return a.catalog.StoredTitle(ctx, key)
}

func (a *App) OwnerTitlePage(ctx context.Context, edited bool, after core.RatingKey, limit int) ([]core.Title, error) {
	return a.catalog.OwnerTitlePage(ctx, edited, after, limit)
}

func (a *App) ManualTitleSuggestions(ctx context.Context, t core.Title) ([]frontend.TitleMatchCandidate, error) {
	refs := []core.ProviderRef{}
	if t.IDs.TMDB != 0 {
		refs = append(refs, core.ProviderRef{Source: core.MetadataTMDB, ID: strconv.FormatInt(t.IDs.TMDB, 10), Type: t.Type})
	} else if t.IDs.IMDB != "" {
		refs = append(refs, core.ProviderRef{Source: "imdb", ID: t.IDs.IMDB, Type: t.Type})
	}
	if len(refs) > 0 {
		source, err := a.matchSource(core.MetadataTMDB, t.Type)
		if err != nil {
			return nil, err
		}
		return a.lookupMetadataMatches(ctx, source, t.Type, refs)
	}
	hits, err := a.SearchMetadataMatches(ctx, core.MetadataTMDB, core.MetadataSearch{Title: t.Title, Year: t.Year, Type: t.Type})
	if err != nil {
		return nil, err
	}
	exact := hits[:0]
	for _, hit := range hits {
		if core.EffectiveSortTitle(hit.Title.Title, "") == core.EffectiveSortTitle(t.Title, "") &&
			(t.Year == 0 || t.Year == hit.Title.Year) {
			exact = append(exact, hit)
		}
	}
	return exact, nil
}

// AttachFileMatch materializes the selected provider record and binds the file
// using the same grant checks as the Create title drawer.
func (a *App) AttachFileMatch(ctx context.Context, ref core.ProviderRef, source core.ManualTitleSource) (core.RatingKey, error) {
	var attached core.ManualTitleSource
	if source != (core.ManualTitleSource{}) {
		if source.Kind != "file" || a.streamSources() == nil {
			return 0, core.ErrUnsupported
		}
		var err error
		attached, err = a.streamSources().NormalizeManualSource(ctx, source)
		if err != nil {
			return 0, err
		}
	}
	if _, err := a.matchSource(ref.Source, ref.Type); err != nil {
		return 0, err
	}
	title, err := a.catalog.MaterializeSourceTitle(ctx, ref)
	if err != nil {
		return 0, err
	}
	if attached == (core.ManualTitleSource{}) {
		return title.Key, nil
	}
	if err := a.catalog.AttachManualSources(ctx, map[core.RatingKey]core.ManualTitleSource{title.Key: attached}); err != nil {
		return 0, err
	}
	return title.Key, nil
}

func (a *App) ManualHierarchy(ctx context.Context, key core.RatingKey) (catalog.EpisodeLayout, error) {
	title, err := a.catalog.StoredTitle(ctx, key)
	if err != nil {
		return catalog.EpisodeLayout{}, err
	}
	if title.ManualType != "show" {
		return catalog.EpisodeLayout{}, core.ErrUnsupported
	}
	layout, _, err := a.catalog.CachedEpisodeLayout(ctx, key)
	return layout, err
}

func (a *App) AttachManualShowMatch(ctx context.Context, ref core.ProviderRef, seasons []catalog.ManualSeasonInput) (core.RatingKey, error) {
	if _, err := a.matchSource(ref.Source, ref.Type); err != nil {
		return 0, err
	}
	title, err := a.catalog.MaterializeSourceTitle(ctx, ref)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, season := range seasons {
		total += len(season.Episodes)
	}
	if len(seasons) > 100 || total > catalog.MaxManualEpisodes {
		return 0, core.ErrUnsupported
	}
	bindings := map[core.RatingKey]core.ManualTitleSource{}
	for _, season := range seasons {
		for _, ep := range season.Episodes {
			if ep.Source == nil {
				continue
			}
			ss := a.streamSources()
			if ss == nil || ep.Source.Kind != "file" {
				return 0, core.ErrUnsupported
			}
			file, err := ss.NormalizeManualSource(ctx, *ep.Source)
			if err != nil {
				return 0, err
			}
			target, err := a.catalog.ResolveEpisodeAt(ctx, title.Key, season.Number, ep.Number)
			if err != nil {
				return 0, err
			}
			if _, exists := bindings[target.Key]; exists {
				return 0, core.ErrUnsupported
			}
			bindings[target.Key] = file
		}
	}
	if err := a.catalog.AttachManualSources(ctx, bindings); err != nil {
		return 0, err
	}
	return title.Key, nil
}
