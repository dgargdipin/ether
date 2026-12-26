package silo

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// fillNextUp keeps a show in one of the two Home rows: a show or movie already
// in Continue Watching leaves Next Up, and the viewer's following shows take
// the free places. Next Up is left out when nothing else is waiting. An error
// means only that the free places could not be filled.
func (i *instance) fillNextUp(r *http.Request, v *frontend.Viewer, sections []projectedSection, limit int) ([]projectedSection, error) {
	identity := func(title frontend.Title) frontend.RatingKey {
		if show := title.EpisodeShowKey(); show != 0 {
			return show
		}
		return title.Key
	}
	resume := map[frontend.RatingKey]bool{}
	for _, section := range sections {
		if section.row.Purpose != frontend.RowContinue {
			continue
		}
		titles := rowTitles(section.row)
		if limit > 0 {
			titles = titles[:min(limit, len(titles))]
		}
		for _, title := range titles {
			resume[identity(title)] = true
		}
	}
	if len(resume) == 0 {
		return sections, nil
	}
	var failed error
	out := make([]projectedSection, 0, len(sections))
	for _, section := range sections {
		if section.collection || section.row.Purpose != frontend.RowNextUp {
			out = append(out, section)
			continue
		}
		row := section.row
		if len(row.Entries) == 0 {
			for n := range row.Items {
				row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &row.Items[n]})
			}
		}
		want := len(row.Entries)
		if limit > 0 {
			want = min(want, limit)
		}
		var kept []frontend.RowEntry
		seen := map[frontend.RatingKey]bool{}
		for _, entry := range row.Entries {
			if entry.Kind == frontend.RowEntryTitle && entry.Title != nil {
				id := identity(*entry.Title)
				if resume[id] {
					continue
				}
				seen[id] = true
			}
			kept = append(kept, entry)
		}
		if len(kept) == len(row.Entries) {
			out = append(out, section)
			continue
		}
		if len(kept) < want {
			// The shows in Continue Watching can lead this list again, so read
			// that many more than the row holds.
			rows, err := i.snapshotRows(r, frontend.RowRequest{Viewer: v, Device: device(r), Placement: frontend.PlacementHome, Purpose: frontend.RowNextUp, Limit: want + len(resume)})
			if err != nil {
				failed = err
			}
			for _, more := range rows {
				if more.Purpose != frontend.RowNextUp {
					continue
				}
				row.More = row.More || more.More
				for _, title := range rowTitles(more) {
					id := identity(title)
					if resume[id] || seen[id] {
						continue
					}
					if len(kept) == want {
						row.More = true
						break
					}
					seen[id] = true
					kept = append(kept, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
				}
			}
		}
		if len(kept) == 0 {
			continue
		}
		row.Entries, row.Items = kept, nil
		section.row, section.count = row, len(kept)
		section.metadata["item_limit"] = len(kept)
		out = append(out, section)
	}
	return out, failed
}
