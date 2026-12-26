package app

import (
	"context"
	"path"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func (a *App) identifyPluginListing(ctx context.Context, arrFolder string, files []plugins.ListedMediaFile, selected []string) (any, error) {
	ctx = beginLocalSearchScope(ctx)
	listing := make([]identify.Entry, 0, len(files))
	for _, file := range files {
		kind := scan.ListedFileKind(path.Base(file.Path))
		if kind != scan.Video && kind != scan.Subtitle {
			continue
		}
		var modified time.Time
		if file.Modified != 0 {
			modified = time.Unix(file.Modified, 0)
		}
		listing = append(listing, identify.Entry{RelPath: file.Path, Size: file.Size, Kind: identify.Kind(kind), ModTime: modified})
	}
	search := newLocalTMDBSearch(a.tmdb)
	target := make(map[string]bool, len(selected))
	for _, file := range selected {
		target[norm.NFC.String(file)] = true
	}
	options := identify.Options{
		Searcher: search, EpisodeChecker: search.EpisodeExists,
		RefreshMatch: func(rel, _, _ string) bool { return target[rel] },
	}
	if filepath.IsAbs(arrFolder) && len(listing) > 0 {
		inventory := make([]localmedia.Entry, 0, len(listing))
		for _, entry := range listing {
			inventory = append(inventory, localmedia.Entry{RelPath: norm.NFC.String(entry.RelPath)})
		}
		var err error
		options.Arr, err = a.localArrLookup(ctx, localmedia.Root{Path: filepath.Clean(arrFolder)}, inventory, true, nil)
		if err != nil {
			return nil, err
		}
	}
	proposals, err := identify.Identify(ctx, listing, options)
	if err != nil {
		return nil, err
	}
	proposals = slices.DeleteFunc(proposals, func(proposal identify.Proposal) bool { return !target[proposal.RelPath] })
	type listedProposal struct {
		identify.Proposal
		Coordinates []localmedia.EpisodeRef
	}
	result := make([]listedProposal, 0, len(proposals))
	for _, proposal := range proposals {
		out := listedProposal{Proposal: proposal}
		if proposal.Kind == identify.KindEpisode && !proposal.NeedsLook && len(proposal.Candidates) > 0 &&
			(proposal.Season < 0 || len(proposal.Episodes) == 0) &&
			(len(proposal.Absolute) > 0 || proposal.AirDate != "") {
			out.Coordinates = a.resolveLocalEpisodeCoordinates(ctx, proposal.Candidates[0].IDs, proposal.Absolute, proposal.AirDate)
		}
		result = append(result, out)
	}
	return result, nil
}
