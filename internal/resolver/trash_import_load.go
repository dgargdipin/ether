package resolver

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

type trashImportLoad struct {
	profile   QualityImport
	app       string
	formats   map[string]core.CustomFormat
	parseErr  error
	groupErr  error
	formatErr error
}

// loadTrashImport resolves the source and its formats for both preview and
// refresh. Each caller decides whether it can proceed with partial results.
func (g *TrashGuides) loadTrashImport(ctx context.Context, app, profileID, savedTrashID string, pasted []byte) (trashImportLoad, error) {
	data := pasted
	if profileID != "" {
		var err error
		data, err = g.Profile(ctx, app, profileID)
		if err != nil {
			return trashImportLoad{}, err
		}
	}
	imp, err := ImportQualityProfile(data)
	if err != nil {
		return trashImportLoad{parseErr: err}, nil
	}
	if profileID != "" {
		imp.Source, imp.ProfileID = ImportSourceTrash, profileID
		if imp.TrashID == "" {
			imp.TrashID = savedTrashID
		}
	} else if imp.App != "" {
		app = imp.App
	}
	imp.App = app
	extra, groupErr := g.ProfileGroupFormats(ctx, app, imp.TrashID)
	if errors.Is(groupErr, ErrTrashNotFound) && !errors.Is(groupErr, ErrTrashPartial) {
		groupErr = nil
	}
	if len(extra) > 0 && imp.FormatIDs == nil {
		imp.FormatIDs = make(map[string]string, len(extra))
	}
	for name, id := range extra {
		if _, ok := imp.FormatIDs[name]; !ok {
			imp.FormatIDs[name] = id
		}
	}
	found, formatErr := g.CustomFormats(ctx, app, imp.FormatIDs)
	return trashImportLoad{profile: imp, app: app, formats: found, groupErr: groupErr, formatErr: formatErr}, nil
}
