package mediabrowser

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

const (
	searchPeoplePool        = 100
	searchPeopleSuggestions = 4
	searchTitleWindow       = 1000
)

// A mixed result has four consecutive sections: live, exact titles, people,
// and remaining titles. The two title sections share one contiguous source
// range, so there is only one title page to render.
type searchSequencePage struct {
	live   []any
	titles []frontend.Title
	people []frontend.PersonDetail
	exact  int
	total  int
}

func (i *instance) writeSearchSequence(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, token, term string, q frontend.ItemQuery, hints, personsEndpoint bool) {
	page, err := i.searchSequence(r, v, token, term, q, hints, personsEndpoint)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	people := i.renderSearchPeople(r, page.people, hints)
	if hints {
		for _, raw := range page.live {
			if dto, ok := raw.(map[string]any); ok {
				dto["ItemId"] = dto["Id"]
			}
		}
		titles := i.titleSearchHints(r, page.titles)
		items := append([]any{}, page.live...)
		items = append(items, titles[:page.exact]...)
		items = append(items, people...)
		items = append(items, titles[page.exact:]...)
		i.replyItems(w, r, map[string]any{"SearchHints": items, "TotalRecordCount": page.total})
		return
	}
	titles := i.renderTitlePage(r, v, page.titles, 0, "", page.exact, people)
	items := append(page.live, titles...)
	i.replyItems(w, r, i.queryResult(items, page.total+len(titles)-len(page.titles)-len(people), q.Offset))
}

func (i *instance) searchSequence(r *http.Request, v *frontend.Viewer, token, term string, q frontend.ItemQuery, hints, personsEndpoint bool) (searchSequencePage, error) {
	var page searchSequencePage
	start, end := paging.Bounds(maxPageOffset+maxPageSize, q.Offset, q.Limit)
	term = strings.TrimSpace(term)
	if term == "" && !personsEndpoint {
		return page, nil
	}
	onlyPeople, _ := personTypesOnly(q)
	explicitPeople := personsEndpoint || slices.Contains(q.UnservedTypes, "person")
	implicitPeople := hints && len(q.Types) == 0 && len(q.UnservedTypes) == 0
	wantPeople := (explicitPeople || implicitPeople) && !personExcluded(q) &&
		(q.Favorite == nil || !*q.Favorite) && (!hints || queryBool(r, "IncludePeople", true))
	var people []frontend.PersonDetail
	if reader, ok := i.host.Experience.(frontend.PeopleReader); ok && wantPeople && utf8.RuneCountInString(term) <= 200 {
		pool := searchPeopleSuggestions
		if explicitPeople {
			pool = searchPeoplePool
		}
		peopleQuery := i.peopleQuery(r, v, term, pool)
		peopleQuery.IndexedOnly = true
		found, err := reader.People(r.Context(), v, device(r), peopleQuery)
		if err != nil {
			i.logFacetFailure("person", err)
		} else {
			for _, person := range found {
				// Jellyfin clients decode both IDs in hints as UUIDs.
				if hints && i.protocol == "jellyfin" && !guidLike(person.ID) {
					continue
				}
				people = append(people, person)
				if len(people) == pool {
					break
				}
			}
		}
	}
	if personsEndpoint || onlyPeople {
		page.people = peopleInSearchRange(people, 0, start, end)
		page.total = len(people)
		return page, nil
	}

	var live []any
	includeMedia := !hints || queryBool(r, "IncludeMedia", true)
	if includeMedia {
		live = i.liveSearchItems(r, v, token, term, planLiveSearch(r, q))
	}
	if !includeMedia || liveSearchTypesOnly(r) {
		page.live = paging.Slice(live, start, end-start)
		page.people = peopleInSearchRange(people, len(live), start, end)
		page.total = len(live) + len(people)
		return page, nil
	}

	q.Filter.Query = ""
	box := searchesBoxSets(r, q)
	titlesWithBoxSets := box && searchesTitlesWithBoxSets(r, q)
	read := func(query frontend.ItemQuery, request *http.Request) (frontend.SearchPage, error) {
		result, err := i.searchPage(request, v, term, query, box, titlesWithBoxSets)
		if errors.Is(err, frontend.ErrNotFound) {
			return frontend.SearchPage{}, nil
		}
		return result, err
	}

	exact := 0
	if len(people) > 0 && q.Limit > 0 {
		// Find the insertion point in the same authorized rank order on every
		// page, using summary facts for the single-row read.
		probe := q
		probe.Offset, probe.Limit = 0, 1
		request := r.WithContext(frontend.WithSearchSummaryFacts(r.Context()))
		head, err := read(probe, request)
		if err != nil {
			return page, err
		}
		for _, match := range head.Rank {
			if !match.ExactTitle {
				break
			}
			exact++
		}
	}

	// Translate the requested sequence range into its source ranges. Title
	// positions after the people section shift back by its full reserved size.
	personStart := len(live) + exact
	titlePosition := func(position int) int {
		return max(0, position-len(live)-min(len(people), max(0, position-personStart)))
	}
	titleStart, titleEnd := titlePosition(start), titlePosition(end)
	titleQuery := q
	titleQuery.Offset, titleQuery.Limit = titleStart, titleEnd-titleStart
	titleWindow := searchTitleWindow
	if box && !titlesWithBoxSets {
		titleWindow = maxPageOffset + maxPageSize
	}
	if titleQuery.Limit == 0 || titleQuery.Offset >= titleWindow {
		// The service needs a positive limit to tell us the source count.
		titleQuery.Offset, titleQuery.Limit = 0, 1
	}
	result, err := read(titleQuery, r)
	if err != nil {
		return page, err
	}
	page.live = paging.Slice(live, start, end-start)
	page.people = peopleInSearchRange(people, personStart, start, end)
	if titleStart < titleWindow {
		page.titles = result.Page.Items[:min(len(result.Page.Items), titleEnd-titleStart)]
	}
	page.exact = min(len(page.titles), max(0, exact-titleStart))
	page.total = len(live) + len(people) + result.Page.Total
	return page, nil
}

func peopleInSearchRange(people []frontend.PersonDetail, position, start, end int) []frontend.PersonDetail {
	from := max(0, start-position)
	return paging.Slice(people, from, max(0, end-position-from))
}
