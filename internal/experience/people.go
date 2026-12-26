package experience

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const peopleReadBudget = 4 * time.Second

// PeopleRead owns request-local policy and title facts. Finish must reject any
// intervening durable policy change; Close releases the host policy lease.
// Neither callback may publish partial results on failure.
type PeopleRead struct {
	Viewer          *core.User
	SectionFor      func(core.MediaType) (int, bool)
	Policy          AccessPolicy
	FilterAvailable func(context.Context, []core.Title) []core.Title
	Titles          func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	// VisibleTitles is Titles for a visibility decision: the same rows and
	// gates, without credits. Optional.
	VisibleTitles func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	ParentTitles  func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	// PortraitTitles reads fresh policy facts and only the requested credits.
	// Partial titles are used only inside WithPersonCredits; never cached.
	PortraitTitles func(context.Context, []PersonCreditRef) (map[core.RatingKey]core.Title, error)
	// RecheckPortraitTitles may omit portrait metadata, but must read fresh
	// visibility facts and named-credit membership.
	RecheckPortraitTitles func(context.Context, []PersonCreditRef) (map[core.RatingKey]core.Title, error)
	Finish                func(context.Context) error
	Close                 func()
}

func (s *Service) readPeople(ctx context.Context, viewer *core.User, read func(*Service) error) error {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s.d.BeginPeopleRead == nil {
		return core.ErrNotAvailable
	}
	access, err := s.d.BeginPeopleRead(ctx, viewer)
	if err != nil {
		return err
	}
	if access.Close == nil {
		return core.ErrNotAvailable
	}
	defer access.Close()
	if viewer == nil || access.Viewer == nil || access.Viewer.ID != viewer.ID || access.Viewer.ID <= 0 || access.SectionFor == nil || access.Policy == nil || access.Titles == nil || access.Finish == nil {
		return core.ErrNotAvailable
	}
	snapshot := *s
	snapshot.peopleSnapshot = true
	snapshot.d.Active = func(ctx context.Context, id int64) (*core.User, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if id != access.Viewer.ID {
			return nil, core.ErrNotFound
		}
		owned := *access.Viewer
		owned.AllowedLibraries = append([]core.LibraryID(nil), access.Viewer.AllowedLibraries...)
		return &owned, nil
	}
	snapshot.d.Visibility.SectionFor = access.SectionFor
	snapshot.d.Visibility.Policy = access.Policy
	if access.FilterAvailable != nil {
		snapshot.d.Visibility.FilterAvailable = access.FilterAvailable
	}
	snapshot.d.CachedGetMany = access.Titles
	snapshot.d.peopleVisibleTitles = access.VisibleTitles
	snapshot.d.peopleParentTitles = access.ParentTitles
	snapshot.d.peoplePortraitTitles = access.PortraitTitles
	snapshot.d.peopleRecheckPortraitTitles = access.RecheckPortraitTitles
	if err := read(&snapshot); err != nil {
		return err
	}
	return access.Finish(ctx)
}

func (s *Service) People(ctx context.Context, viewer *core.Viewer, device core.Device, query frontend.PeopleQuery) (result []frontend.PersonDetail, err error) {
	ctx = core.WithPublishedAvailability(core.WithCatalogViewer(ctx, viewer))
	ctx, cancel := context.WithTimeout(ctx, peopleReadBudget)
	defer cancel()
	err = s.readPeople(ctx, viewer, func(snapshot *Service) error {
		var readErr error
		result, readErr = snapshot.people(ctx, viewer, device, query)
		return readErr
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
func (s *Service) Person(ctx context.Context, viewer *core.Viewer, device core.Device, id string, options frontend.PersonReadOptions) (result frontend.PersonDetail, err error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	ctx, cancel := context.WithTimeout(ctx, peopleReadBudget)
	defer cancel()
	err = s.readPeople(ctx, viewer, func(snapshot *Service) error {
		var readErr error
		result, readErr = snapshot.person(ctx, viewer, device, id, options)
		if readErr == nil {
			result, readErr = snapshot.enrichPersonDetail(ctx, viewer, result, options.Prefetch)
		}
		return readErr
	})
	if err != nil {
		return frontend.PersonDetail{}, err
	}
	return result, nil
}
func (s *Service) PersonCredit(ctx context.Context, viewer *core.Viewer, device core.Device, item core.RatingKey, tmdb int64) (result frontend.PersonDetail, err error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	ctx, cancel := context.WithTimeout(ctx, peopleReadBudget)
	defer cancel()
	err = s.readPeople(ctx, viewer, func(snapshot *Service) error {
		var readErr error
		result, readErr = snapshot.personCredit(ctx, viewer, device, item, tmdb)
		return readErr
	})
	if err != nil {
		return frontend.PersonDetail{}, err
	}
	return result, nil
}

type visiblePerson struct {
	detail      frontend.PersonDetail
	hasPortrait bool
}

func peopleTypes(scope frontend.PeopleScope) ([]core.MediaType, error) {
	switch scope {
	case frontend.PeopleAll, frontend.PeopleVideoWithEpisodes:
		return []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeEpisode}, nil
	case frontend.PeopleVideo:
		return []core.MediaType{core.TypeMovie, core.TypeShow}, nil
	case frontend.PeopleMovies:
		return []core.MediaType{core.TypeMovie}, nil
	case frontend.PeopleSeries:
		return []core.MediaType{core.TypeShow}, nil
	case frontend.PeopleEpisodes:
		return []core.MediaType{core.TypeEpisode}, nil
	default:
		return nil, frontend.ErrPeopleQuery
	}
}

// Membership comes only from cached credit rows. Current cached title and
// inherited-show policy are checked before any credit is matched or ranked.
func (s *Service) peopleVisibility(ctx context.Context, titles map[core.RatingKey]core.Title) (Visibility, error) {
	parents := []core.RatingKey{}
	seen := map[core.RatingKey]bool{}
	for _, title := range titles {
		if title.ShowKey != 0 && !title.ShowKey.IsPluginKey() && !seen[title.ShowKey] {
			seen[title.ShowKey] = true
			parents = append(parents, title.ShowKey)
		}
	}
	all := make(map[core.RatingKey]core.Title, len(titles)+len(parents))
	for key, title := range titles {
		all[key] = title
	}
	if len(parents) > 0 {
		read := s.d.peopleParentTitles
		if read == nil {
			read = s.d.CachedGetMany
		}
		loaded, err := read(ctx, parents)
		if err != nil {
			return Visibility{}, err
		}
		for key, title := range loaded {
			all[key] = title
		}
	}
	visibility := s.d.Visibility
	visibility.GetTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		title, ok := all[key]
		if !ok {
			return nil, core.ErrNotFound
		}
		return &title, nil
	}
	return visibility, nil
}
func peopleTitleVisible(ctx context.Context, v *core.Viewer, title *core.Title, visibility Visibility) bool {
	if title == nil || visibility.SectionFor == nil {
		return false
	}
	section, ok := visibility.SectionFor(title.Type)
	return ok && SectionAllowed(v, section) && visibility.Visible(ctx, v, title)
}

// peopleVisibleKeys checks a credit batch under one visibility proof.
func peopleVisibleKeys(ctx context.Context, v *core.User, titles map[core.RatingKey]core.Title, visibility Visibility) map[core.RatingKey]bool {
	visible := make(map[core.RatingKey]bool, len(titles))
	if visibility.SectionFor == nil {
		return visible
	}
	candidates := make([]core.Title, 0, len(titles))
	for key, title := range titles {
		if section, ok := visibility.SectionFor(title.Type); ok && key == title.Key && SectionAllowed(v, section) {
			candidates = append(candidates, title)
		}
	}
	for _, title := range visibility.VisibleTitles(ctx, v, candidates) {
		visible[title.Key] = true
	}
	return visible
}

func (s *Service) peopleTitle(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (*core.Title, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if key.IsPluginKey() {
		v, err := s.viewer(ctx, viewer)
		if err != nil {
			return nil, err
		}
		piv, err := s.pluginItem(core.WithNoContainerExpand(ctx), v, key)
		if err != nil {
			return nil, err
		}
		t := piv.Title
		return &t, nil
	}
	if s.d.CachedGetMany == nil {
		return nil, core.ErrNotAvailable
	}
	titles, err := s.d.CachedGetMany(ctx, []core.RatingKey{key})
	if err != nil {
		return nil, err
	}
	title, ok := titles[key]
	if !ok || title.Key != key {
		return nil, core.ErrNotFound
	}
	visibility, err := s.peopleVisibility(ctx, titles)
	if err != nil {
		return nil, err
	}
	if !peopleTitleVisible(ctx, viewer, &title, visibility) {
		return nil, core.ErrNotFound
	}
	return &title, nil
}

func (s *Service) visitPeople(ctx context.Context, viewer *core.Viewer, device core.Device, scope frontend.PeopleScope, includeSeasons bool, visit func(core.Person, core.RatingKey) error) error {
	ctx = core.WithCatalogViewer(ctx, viewer)
	types, err := peopleTypes(scope)
	if err != nil {
		return err
	}
	if includeSeasons {
		types = append(types, core.TypeSeason)
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return err
	}
	if s.d.CreditItems == nil || s.d.CachedGetMany == nil {
		return core.ErrNotAvailable
	}
	for after := core.RatingKey(0); ; {
		keys, err := s.d.CreditItems(ctx, after, 128)
		if err != nil {
			return err
		}
		if len(keys) > 128 {
			return core.ErrNotAvailable
		}
		previous := after
		selected := make([]core.RatingKey, 0, len(keys))
		for _, key := range keys {
			if key <= previous {
				return core.ErrNotAvailable
			}
			previous = key
			wanted := false
			for _, kind := range types {
				if (kind == core.TypeMovie && key.Kind() == core.KindMovie) || (kind == core.TypeShow && key.Kind() == core.KindShow) || (kind == core.TypeEpisode && key.Kind() == core.KindEpisode) || (kind == core.TypeSeason && key.Kind() == core.KindSeason) {
					wanted = true
					break
				}
			}
			if wanted {
				selected = append(selected, key)
			}
		}
		titles, err := s.d.CachedGetMany(ctx, selected)
		if err != nil {
			return err
		}
		visibility, err := s.peopleVisibility(ctx, titles)
		if err != nil {
			return err
		}
		visible := peopleVisibleKeys(ctx, v, titles, visibility)
		for _, key := range keys {
			if err = ctx.Err(); err != nil {
				return err
			}
			title, ok := titles[key]
			if !ok || title.Key != key {
				continue
			}
			include := false
			for _, kind := range types {
				if title.Type == kind {
					include = true
					break
				}
			}
			if !include || !visible[key] {
				continue
			}
			for _, group := range [][]core.Person{title.Cast, title.Directors, title.Writers, title.Crew} {
				for _, person := range group {
					if person.TMDB <= 0 || strings.TrimSpace(person.Name) == "" {
						continue
					}
					if err = visit(person, title.Key); err != nil {
						return err
					}
				}
			}
		}
		if len(keys) < 128 {
			return nil
		}
		after = keys[len(keys)-1]
	}
}

func mergeVisiblePerson(old visiblePerson, person core.Person, item core.RatingKey) (visiblePerson, error) {
	id := personFacetID(person.TMDB)
	if old.detail.ID != "" && old.detail.TMDB != person.TMDB {
		return old, core.ErrNotAvailable
	}
	candidate := visiblePerson{detail: frontend.PersonDetail{ID: id, Name: person.Name, TMDB: person.TMDB, IMDB: person.IMDB, ArtworkItem: item}, hasPortrait: person.ThumbPath != ""}
	if old.detail.ID == "" {
		return candidate, nil
	}
	// Keep displayed facts and the artwork owner on the same visible credit.
	left, right := strings.Join(peopleWords(person.Name), " "), strings.Join(peopleWords(old.detail.Name), " ")
	better := left < right || (left == right && ((candidate.hasPortrait && !old.hasPortrait) || (candidate.hasPortrait == old.hasPortrait && item < old.detail.ArtworkItem)))
	if better {
		return candidate, nil
	}
	return old, nil
}

func peopleWords(value string) []string {
	return strings.FieldsFunc(strings.ToLower(value), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

func peopleFoldedWords(value string) []string {
	if value == "" {
		return nil
	}
	var b strings.Builder
	b.Grow(len(value))
	for _, r := range norm.NFD.String(strings.ToLower(value)) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		switch r {
		case 'ł':
			b.WriteByte('l')
		case 'ø':
			b.WriteByte('o')
		case 'đ':
			b.WriteByte('d')
		case 'ß':
			b.WriteString("ss")
		case 'æ':
			b.WriteString("ae")
		case 'œ':
			b.WriteString("oe")
		default:
			b.WriteRune(r)
		}
	}
	return strings.FieldsFunc(b.String(), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

func peopleTerms(value string) []string {
	seen := map[string]bool{}
	terms := []string{}
	for _, word := range peopleFoldedWords(value) {
		if !seen[word] {
			seen[word] = true
			terms = append(terms, word)
			if len(terms) == 8 {
				break
			}
		}
	}
	return terms
}
func personMatches(name string, terms []string) bool {
	words := peopleFoldedWords(name)
	for _, term := range terms {
		found := false
		for _, word := range words {
			if strings.HasPrefix(word, term) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
func personBefore(a, b frontend.PersonDetail, exact string) bool {
	left, right := strings.Join(peopleFoldedWords(a.Name), " "), strings.Join(peopleFoldedWords(b.Name), " ")
	if (left == exact) != (right == exact) {
		return left == exact
	}
	if left != right {
		return left < right
	}
	rawLeft, rawRight := strings.Join(peopleWords(a.Name), " "), strings.Join(peopleWords(b.Name), " ")
	if rawLeft != rawRight {
		return rawLeft < rawRight
	}
	return a.ID < b.ID
}

// Recheck the chosen visible credit before returning metadata; optional facts
// are read from that same current credit rather than a stale aggregate.
func (s *Service) currentPerson(ctx context.Context, viewer *core.Viewer, person frontend.PersonDetail) (frontend.PersonDetail, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.PersonDetail{}, err
	}
	title, err := s.peopleTitle(ctx, v, person.ArtworkItem)
	if err != nil {
		return frontend.PersonDetail{}, err
	}
	var current visiblePerson
	for _, group := range [][]core.Person{title.Cast, title.Directors, title.Writers, title.Crew} {
		for _, credit := range group {
			if credit.TMDB == person.TMDB && credit.Name != "" {
				current, err = mergeVisiblePerson(current, credit, title.Key)
				if err != nil {
					return frontend.PersonDetail{}, err
				}
			}
		}
	}
	if current.detail.ID != person.ID {
		return frontend.PersonDetail{}, core.ErrNotFound
	}
	return current.detail, nil
}

func (s *Service) people(ctx context.Context, viewer *core.Viewer, device core.Device, q frontend.PeopleQuery) ([]frontend.PersonDetail, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	ctx, cancel := context.WithTimeout(ctx, peopleReadBudget)
	defer cancel()
	if utf8.RuneCountInString(q.Query) > 200 || q.Limit < 0 || q.Limit > 100 {
		return nil, frontend.ErrPeopleQuery
	}
	if q.Limit == 0 {
		q.Limit = 20
	}
	if _, err := peopleTypes(q.Scope); err != nil {
		return nil, err
	}
	terms := peopleTerms(q.Query)
	exact := strings.Join(peopleFoldedWords(q.Query), " ")
	if q.ItemKeys != nil {
		return s.libraryPeople(ctx, viewer, q, terms, exact)
	}

	pluginMatches, pluginErr := s.pluginPeopleForScope(ctx, viewer, q)
	if pluginErr != nil {
		return nil, pluginErr
	}
	if q.PluginResultsOnly && len(pluginMatches) == 0 {
		return nil, nil
	}

	if q.ViewID != "" {
		catalogue, err := s.libraryPeople(ctx, viewer, q, terms, exact)
		if err != nil {
			return nil, err
		}
		return mergePeopleLists(catalogue, pluginMatches, exact, q.Limit), nil
	}

	var result []frontend.PersonDetail
	var err error
	if (len(terms) > 0 || strings.TrimSpace(q.Query) == "") && s.d.PeopleIndex != nil && s.d.PersonCreditsMany != nil && s.d.peopleVisibleTitles != nil {
		result, err = s.pagedPeople(ctx, viewer, q, terms, exact)
	} else if (len(terms) > 0 || strings.TrimSpace(q.Query) == "") && s.d.PeopleIndex != nil && s.d.PersonCredits != nil {
		// A query with no name lists the most credited people the viewer can
		// see, from the same index, instead of walking every credited title.
		result, err = s.indexedPeople(ctx, viewer, q, terms, exact)
	} else if !q.IndexedOnly {
		// Keep only the requested best people while scanning authorized credits.
		// No persistent/global mapping or unbounded result set is accumulated here.
		best := make(map[string]visiblePerson, q.Limit)
		err = s.visitPeople(ctx, viewer, device, q.Scope, false, func(person core.Person, item core.RatingKey) error {
			if !personMatches(person.Name, terms) {
				return nil
			}
			id := facetID("person", strconv.FormatInt(person.TMDB, 10))
			candidate, mErr := mergeVisiblePerson(best[id], person, item)
			if mErr != nil {
				return mErr
			}
			if _, exists := best[id]; exists || len(best) < q.Limit {
				best[id] = candidate
				return nil
			}
			worst := ""
			for key, value := range best {
				if worst == "" || personBefore(best[worst].detail, value.detail, exact) {
					worst = key
				}
			}
			if personBefore(candidate.detail, best[worst].detail, exact) {
				delete(best, worst)
				best[id] = candidate
			}
			return nil
		})
		if err == nil {
			result = make([]frontend.PersonDetail, 0, len(best))
			for _, person := range best {
				current, cErr := s.currentPerson(ctx, viewer, person.detail)
				if cErr != nil {
					return nil, cErr
				}
				if personMatches(current.Name, terms) {
					result = append(result, current)
				}
			}
			sort.Slice(result, func(a, b int) bool { return personBefore(result[a], result[b], exact) })
		} else if errors.Is(err, core.ErrNotAvailable) && s.d.CreditItems == nil && s.d.PeopleIndex == nil && s.d.PluginLibraries != nil {
			if _, ok := s.d.PluginLibraries.(PluginPeopleLibraries); ok {
				err = nil
			}
		}
	}
	if err != nil {
		return nil, err
	}
	result = mergePeopleLists(result, pluginMatches, exact, q.Limit)
	if q.PluginResultsOnly {
		result = slices.DeleteFunc(result, func(person frontend.PersonDetail) bool { return !core.IsPluginPersonID(person.TMDB) })
	}
	return result, nil
}

// PersonCandidate is a credited person whose name a people search matched.
type PersonCandidate struct {
	TMDB int64
	Name string
}

// People searches look at the most credited matching people and, for each,
// their most popular credited titles. Both bounds keep a search's cost
// independent of the library and the credits table.
const (
	peopleCandidateLimit = 500
	personCreditLimit    = 12
	listCreditLimit      = 3
)

// indexedPeople answers a people search from the name index: candidates in
// the search's own order (an exact name first, then by name), each kept when
// one of its most popular credited titles is visible to the viewer, until
// the limit is reached.
func (s *Service) indexedPeople(ctx context.Context, viewer *core.Viewer, q frontend.PeopleQuery, terms []string, exact string) ([]frontend.PersonDetail, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	types, err := peopleTypes(q.Scope)
	if err != nil {
		return nil, err
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	if s.d.CachedGetMany == nil {
		return nil, core.ErrNotAvailable
	}
	candidateCap := peopleCandidateLimit
	if len(terms) > 0 {
		candidateCap = min(max(q.Limit*8, 64), 256)
	}
	found, err := s.d.PeopleIndex(ctx, terms, candidateCap)
	if err != nil {
		return nil, err
	}
	candidates := make([]frontend.PersonDetail, 0, len(found))
	for _, c := range found {
		if c.TMDB > 0 && personMatches(c.Name, terms) {
			candidates = append(candidates, frontend.PersonDetail{ID: personFacetID(c.TMDB), Name: c.Name, TMDB: c.TMDB})
		}
	}
	sort.Slice(candidates, func(a, b int) bool { return personBefore(candidates[a], candidates[b], exact) })
	result := make([]frontend.PersonDetail, 0, q.Limit)
	for _, candidate := range candidates {
		if len(result) == q.Limit {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A name search proves each match on its 12 most popular credits; a
		// list of the most credited people proves each on its top three.
		limit := personCreditLimit
		if len(terms) == 0 {
			limit = listCreditLimit
		}
		best, err := s.visibleCredit(ctx, v, types, candidate.TMDB, limit)
		if err != nil {
			return nil, err
		}
		if best.detail.ID == "" {
			continue
		}
		current, err := s.currentPerson(ctx, viewer, best.detail)
		if err != nil {
			return nil, err
		}
		if personMatches(current.Name, terms) {
			result = append(result, current)
		}
	}
	sort.Slice(result, func(a, b int) bool { return personBefore(result[a], result[b], exact) })
	return result, nil
}

// peoplePage is how many matching people one round checks, and
// peopleProof how many of each person's most popular credited titles the
// first round reads; a person none of whose first titles this viewer may
// see is checked again over personCreditLimit titles.
const (
	peoplePage  = 40
	peopleProof = 3
)

// pagedPeople checks candidates in result order and stops once the requested
// page is full. A failed proof leaves its place for the next candidate.
func (s *Service) pagedPeople(ctx context.Context, viewer *core.Viewer, q frontend.PeopleQuery, terms []string, exact string) ([]frontend.PersonDetail, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	types, err := peopleTypes(q.Scope)
	if err != nil {
		return nil, err
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	candidateCap := peopleCandidateLimit
	if len(terms) > 0 {
		candidateCap = min(max(q.Limit*8, 64), 256)
	}
	found, err := s.d.PeopleIndex(ctx, terms, candidateCap)
	if err != nil {
		return nil, err
	}
	candidates := make([]frontend.PersonDetail, 0, len(found))
	for _, c := range found {
		if c.TMDB > 0 && personMatches(c.Name, terms) {
			candidates = append(candidates, frontend.PersonDetail{ID: facetID("person", strconv.FormatInt(c.TMDB, 10)), Name: c.Name, TMDB: c.TMDB})
		}
	}
	sort.Slice(candidates, func(a, b int) bool { return personBefore(candidates[a], candidates[b], exact) })
	result := make([]frontend.PersonDetail, 0, q.Limit)
	// check returns the people of ids who have a visible credited title,
	// best credit first, reading at most limit titles per person.
	check := func(ids []int64, limit int) (map[int64]frontend.PersonDetail, error) {
		credits, err := s.d.PersonCreditsMany(ctx, ids, types, limit)
		if err != nil {
			return nil, err
		}
		var keys []core.RatingKey
		seen := map[core.RatingKey]bool{}
		for _, cs := range credits {
			for _, cr := range cs {
				if !seen[cr.Key] {
					seen[cr.Key] = true
					keys = append(keys, cr.Key)
				}
			}
		}
		out := map[int64]frontend.PersonDetail{}
		if len(keys) == 0 {
			return out, nil
		}
		titles, err := s.d.peopleVisibleTitles(ctx, keys)
		if err != nil {
			return nil, err
		}
		visibility, err := s.peopleVisibility(ctx, titles)
		if err != nil {
			return nil, err
		}
		list := make([]core.Title, 0, len(titles))
		for _, k := range keys {
			if t, ok := titles[k]; ok {
				list = append(list, t)
			}
		}
		ctx := s.preparePageVisibility(ctx, v, list)
		available := map[core.RatingKey]bool{}
		for _, t := range visibility.Available(ctx, v, list) {
			available[t.Key] = true
		}
		for person, cs := range credits {
			var best visiblePerson
			var prev core.RatingKey
			var position int
			for _, cr := range cs {
				if cr.Key != prev {
					prev = cr.Key
					position++
					// Once the first proof window supplied a visible credit,
					// later credits cannot change the selected person.
					if position == peopleProof+1 && best.detail.ID != "" {
						break
					}
				}
				title, ok := titles[cr.Key]
				if !ok || !available[cr.Key] || strings.TrimSpace(cr.Person.Name) == "" {
					continue
				}
				section, ok := visibility.SectionFor(title.Type)
				if !ok || !SectionAllowed(v, section) || !visibility.Playable(ctx, v, &title) {
					continue
				}
				if best, err = mergeVisiblePerson(best, cr.Person, cr.Key); err != nil {
					return nil, err
				}
			}
			if best.detail.ID != "" {
				out[person] = best.detail
			}
		}
		return out, nil
	}
	for start := 0; start < len(candidates) && len(result) < q.Limit; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remaining := q.Limit - len(result)
		n := remaining
		if len(terms) == 0 {
			n = min(peoplePage, max(8, 2*remaining))
		}
		end := min(start+n, len(candidates))
		page := candidates[start:end]
		start = end
		ids := make([]int64, len(page))
		for i, c := range page {
			ids[i] = c.TMDB
		}
		proofLimit := peopleProof
		if len(terms) > 0 {
			// The same statement supplies both proof windows, so the
			// presence of a candidate that needs the fallback adds no read.
			proofLimit = personCreditLimit
		}
		visible, err := check(ids, proofLimit)
		if err != nil {
			return nil, err
		}
		for _, c := range page {
			if len(result) == q.Limit {
				break
			}
			if d, ok := visible[c.TMDB]; ok && personMatches(d.Name, terms) {
				result = append(result, d)
			}
		}
	}
	sort.Slice(result, func(a, b int) bool { return personBefore(result[a], result[b], exact) })
	return result, nil
}

// visibleCredit is a person's credit on the most popular of their credited
// titles the viewer may see, from the credit index; empty when none is.
func (s *Service) visibleCredit(ctx context.Context, v *core.User, types []core.MediaType, tmdb int64, limit int) (visiblePerson, error) {
	var best visiblePerson
	keys, err := s.d.PersonCredits(ctx, tmdb, types, limit)
	if err != nil || len(keys) == 0 {
		return best, err
	}
	titles, err := s.d.CachedGetMany(ctx, keys)
	if err != nil {
		return best, err
	}
	visibility, err := s.peopleVisibility(ctx, titles)
	if err != nil {
		return best, err
	}
	visible := peopleVisibleKeys(ctx, v, titles, visibility)
	for _, key := range keys {
		title := titles[key]
		if !visible[key] {
			continue
		}
		for _, group := range [][]core.Person{title.Cast, title.Directors, title.Writers, title.Crew} {
			for _, person := range group {
				if person.TMDB != tmdb || strings.TrimSpace(person.Name) == "" {
					continue
				}
				if best, err = mergeVisiblePerson(best, person, title.Key); err != nil {
					return best, err
				}
			}
		}
	}
	return best, nil
}

func (s *Service) person(ctx context.Context, viewer *core.Viewer, device core.Device, id string, _ frontend.PersonReadOptions) (frontend.PersonDetail, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	ctx, cancel := context.WithTimeout(ctx, peopleReadBudget)
	defer cancel()
	if id == "" || len(id) > 128 {
		return frontend.PersonDetail{}, core.ErrNotFound
	}
	tmdb, known, err := s.personFacetTMDB(ctx, id)
	if err != nil {
		return frontend.PersonDetail{}, err
	}
	if known && core.IsPluginPersonID(tmdb) {
		return s.pluginPerson(ctx, viewer, tmdb)
	}
	if s.d.PersonCredits != nil && s.d.CachedGetMany != nil {
		if known {
			return s.indexedPerson(ctx, viewer, tmdb)
		}
		if s.d.PersonByFacetID != nil {
			return frontend.PersonDetail{}, core.ErrNotFound
		}
	}
	var found visiblePerson
	err = s.visitPeople(ctx, viewer, device, frontend.PeopleAll, true, func(person core.Person, item core.RatingKey) error {
		if facetID("person", strconv.FormatInt(person.TMDB, 10)) != id {
			return nil
		}
		var err error
		found, err = mergeVisiblePerson(found, person, item)
		return err
	})
	if err != nil {
		if errors.Is(err, core.ErrNotAvailable) && s.d.CreditItems == nil {
			if pid, ok, pErr := s.pluginPersonByFacetID(ctx, id); pErr == nil && ok {
				return s.pluginPerson(ctx, viewer, pid)
			}
		}
		return frontend.PersonDetail{}, err
	}
	if found.detail.ID == "" {
		if pid, ok, pErr := s.pluginPersonByFacetID(ctx, id); pErr == nil && ok {
			return s.pluginPerson(ctx, viewer, pid)
		}
		return frontend.PersonDetail{}, core.ErrNotFound
	}
	return s.currentPerson(ctx, viewer, found.detail)
}

// personPageCredits bounds the credits a person page reads; it is far above
// any person's credit count, so the choice below sees all of them.
const personPageCredits = 5000

// personPageTypes are the titles a person page chooses its credit among.
var personPageTypes = []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeEpisode, core.TypeSeason}

// formPerson checks personFormPage credited titles first and doubles the
// batch up to personFormPageMax: the first title usually decides, and a
// viewer who may see few of the titles still reads them in few statements.
const (
	personFormPage    = 8
	personFormPageMax = 64
)

// formPerson makes indexedPerson's choice, the visible credit with the
// least name, then a portrait, then the least title key, by reading the
// person's credited titles in that order: each form of their credited
// name (portrait first), and its titles by key. The first title the viewer
// may see holds the chosen credit, so a page reads one batch of titles
// with policy facts and this person's credits, not every credited title in
// full. currentPerson then reads the chosen credit as indexedPerson does.
func (s *Service) formPerson(ctx context.Context, viewer *core.Viewer, v *core.User, tmdb int64) (frontend.PersonDetail, error) {
	forms, err := s.d.PersonCreditForms(ctx, tmdb, personPageTypes)
	if err != nil {
		return frontend.PersonDetail{}, err
	}
	type group struct {
		name     string
		portrait bool
		forms    []core.PersonCreditForm
	}
	var groups []group
	for _, form := range forms {
		if strings.TrimSpace(form.Name) == "" {
			continue
		}
		name := strings.Join(peopleWords(form.Name), " ")
		n := slices.IndexFunc(groups, func(g group) bool { return g.name == name && g.portrait == form.Portrait })
		if n < 0 {
			groups = append(groups, group{name: name, portrait: form.Portrait})
			n = len(groups) - 1
		}
		groups[n].forms = append(groups[n].forms, form)
	}
	sort.Slice(groups, func(a, b int) bool {
		if groups[a].name != groups[b].name {
			return groups[a].name < groups[b].name
		}
		return groups[a].portrait && !groups[b].portrait
	})
	page := personFormPage
	for _, g := range groups {
		for after := core.RatingKey(0); ; page = min(page*2, personFormPageMax) {
			keys, err := s.d.PersonFormKeys(ctx, tmdb, personPageTypes, g.forms, after, page)
			if err != nil {
				return frontend.PersonDetail{}, err
			}
			if len(keys) == 0 {
				break
			}
			refs := make([]PersonCreditRef, len(keys))
			for n, key := range keys {
				refs[n] = PersonCreditRef{Item: key, TMDB: tmdb}
			}
			titles, err := s.d.peoplePortraitTitles(ctx, refs)
			if err != nil {
				return frontend.PersonDetail{}, err
			}
			visibility, err := s.peopleVisibility(ctx, titles)
			if err != nil {
				return frontend.PersonDetail{}, err
			}
			for _, key := range keys {
				title, ok := titles[key]
				if !ok || title.Key != key || !peopleTitleVisible(ctx, v, &title, visibility) {
					continue
				}
				for _, people := range [][]core.Person{title.Cast, title.Directors, title.Writers, title.Crew} {
					for _, person := range people {
						if person.TMDB == tmdb && strings.TrimSpace(person.Name) != "" && (person.ThumbPath != "") == g.portrait && strings.Join(peopleWords(person.Name), " ") == g.name {
							return s.currentPerson(ctx, viewer, frontend.PersonDetail{ID: personFacetID(tmdb), TMDB: tmdb, ArtworkItem: key})
						}
					}
				}
			}
			if len(keys) < page {
				break
			}
			after = keys[len(keys)-1]
		}
	}
	return frontend.PersonDetail{}, core.ErrNotFound
}

// indexedPerson is person for a known TMDB id: the same choice among the
// person's visible credits as the walk makes, read from the credits index.
func (s *Service) indexedPerson(ctx context.Context, viewer *core.Viewer, tmdb int64) (frontend.PersonDetail, error) {
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.PersonDetail{}, err
	}
	if s.d.PersonCreditForms != nil && s.d.PersonFormKeys != nil && s.d.peoplePortraitTitles != nil {
		return s.formPerson(ctx, viewer, v, tmdb)
	}
	keys, err := s.d.PersonCredits(ctx, tmdb, personPageTypes, personPageCredits)
	if err != nil {
		return frontend.PersonDetail{}, err
	}
	var found visiblePerson
	for start := 0; start < len(keys); start += 128 {
		titles, err := s.d.CachedGetMany(ctx, keys[start:min(start+128, len(keys))])
		if err != nil {
			return frontend.PersonDetail{}, err
		}
		visibility, err := s.peopleVisibility(ctx, titles)
		if err != nil {
			return frontend.PersonDetail{}, err
		}
		for _, key := range keys[start:min(start+128, len(keys))] {
			title, ok := titles[key]
			if !ok || title.Key != key || !peopleTitleVisible(ctx, v, &title, visibility) {
				continue
			}
			for _, group := range [][]core.Person{title.Cast, title.Directors, title.Writers, title.Crew} {
				for _, person := range group {
					if person.TMDB != tmdb || strings.TrimSpace(person.Name) == "" {
						continue
					}
					if found, err = mergeVisiblePerson(found, person, title.Key); err != nil {
						return frontend.PersonDetail{}, err
					}
				}
			}
		}
	}
	if found.detail.ID == "" {
		return frontend.PersonDetail{}, core.ErrNotFound
	}
	return s.currentPerson(ctx, viewer, found.detail)
}

// PersonCredit revalidates one cached, title-bound person without playback,
// provider refresh, or an unfiltered catalogue fallback.
func (s *Service) personCredit(ctx context.Context, viewer *core.Viewer, _ core.Device, item core.RatingKey, tmdb int64) (frontend.PersonDetail, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	ctx, cancel := context.WithTimeout(ctx, peopleReadBudget)
	defer cancel()
	if tmdb <= 0 {
		return frontend.PersonDetail{}, core.ErrNotFound
	}
	return s.currentPerson(ctx, viewer, frontend.PersonDetail{ID: personFacetID(tmdb), TMDB: tmdb, ArtworkItem: item})
}

var _ frontend.PeopleReader = (*Service)(nil)

// PersonCreditRef names one person's credit on one title.
type PersonCreditRef struct {
	Item core.RatingKey
	TMDB int64
}

// WithPersonCredits is WithPersonCredit for several credits in one policy
// proof: one people read, the credited titles read in one batch before and
// once after the callbacks (the same recheck WithPersonCredit makes per
// credit). read is called for each credit that is current and visible, in
// order; a credit that is not is skipped (skip reports which). The callback
// title may contain only policy facts and the requested portrait credits; it
// must not be cached or used as a complete title response.
func (s *Service) WithPersonCredits(ctx context.Context, viewer *core.Viewer, device core.Device, refs []PersonCreditRef, read func(i int, current *core.User, person frontend.PersonDetail, title core.Title) error) (skipped []bool, err error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	ctx, cancel := context.WithTimeout(ctx, peopleReadBudget)
	defer cancel()
	if read == nil {
		return nil, core.ErrNotAvailable
	}
	skipped = make([]bool, len(refs))
	err = s.readPeople(ctx, viewer, func(snapshot *Service) error {
		current, err := snapshot.viewer(ctx, viewer)
		if err != nil {
			return err
		}
		resolve := func(recheck bool) (map[core.RatingKey]core.Title, map[core.RatingKey]bool, error) {
			catKeys := make([]core.RatingKey, 0, len(refs))
			catRefs := make([]PersonCreditRef, 0, len(refs))
			pluginKeys := make([]core.RatingKey, 0)
			seen := map[core.RatingKey]bool{}
			for _, r := range refs {
				if r.Item.IsPluginKey() {
					if !seen[r.Item] {
						seen[r.Item] = true
						pluginKeys = append(pluginKeys, r.Item)
					}
					continue
				}
				catRefs = append(catRefs, r)
				if !seen[r.Item] {
					seen[r.Item] = true
					catKeys = append(catKeys, r.Item)
				}
			}
			titles := make(map[core.RatingKey]core.Title, len(seen))
			var visible map[core.RatingKey]bool
			if len(catKeys) > 0 {
				var catTitles map[core.RatingKey]core.Title
				if recheck && snapshot.d.peopleRecheckPortraitTitles != nil {
					catTitles, err = snapshot.d.peopleRecheckPortraitTitles(ctx, catRefs)
				} else if snapshot.d.peoplePortraitTitles != nil {
					catTitles, err = snapshot.d.peoplePortraitTitles(ctx, catRefs)
				} else {
					catTitles, err = snapshot.d.CachedGetMany(ctx, catKeys)
				}
				if err != nil {
					return nil, nil, err
				}
				visibility, err := snapshot.peopleVisibility(ctx, catTitles)
				if err != nil {
					return nil, nil, err
				}
				visible = peopleVisibleKeys(ctx, current, catTitles, visibility)
				for k, t := range catTitles {
					titles[k] = t
				}
			}
			if len(pluginKeys) > 0 && snapshot.d.PluginLibraries != nil {
				views, err := snapshot.d.PluginLibraries.ItemsMany(ctx, pluginKeys)
				if err != nil {
					return nil, nil, err
				}
				for k, piv := range views {
					if snapshot.pluginItemAllowed(ctx, current, piv) {
						titles[k] = piv.Title
					}
				}
			}
			return titles, visible, nil
		}
		credit := func(titles map[core.RatingKey]core.Title, visible map[core.RatingKey]bool, r PersonCreditRef) (frontend.PersonDetail, core.Title, bool, error) {
			title, ok := titles[r.Item]
			if !ok || title.Key != r.Item || r.TMDB <= 0 {
				return frontend.PersonDetail{}, core.Title{}, false, nil
			}
			if !r.Item.IsPluginKey() && !visible[r.Item] {
				return frontend.PersonDetail{}, core.Title{}, false, nil
			}
			var best visiblePerson
			for _, group := range [][]core.Person{title.Cast, title.Directors, title.Writers, title.Crew} {
				for _, c := range group {
					if c.TMDB == r.TMDB && c.Name != "" {
						if best, err = mergeVisiblePerson(best, c, title.Key); err != nil {
							return frontend.PersonDetail{}, core.Title{}, false, err
						}
					}
				}
			}
			if best.detail.ID != facetID("person", strconv.FormatInt(r.TMDB, 10)) {
				return frontend.PersonDetail{}, core.Title{}, false, nil
			}
			return best.detail, title, true, nil
		}
		titles, visible, err := resolve(false)
		if err != nil {
			return err
		}
		ids := make([]string, len(refs))
		for i, r := range refs {
			person, title, ok, err := credit(titles, visible, r)
			if err != nil {
				return err
			}
			if !ok {
				skipped[i] = true
				continue
			}
			ids[i] = person.ID
			if err := read(i, current, person, title); err != nil {
				return err
			}
		}
		// The recheck: every credit read is still current.
		titles, visible, err = resolve(true)
		if err != nil {
			return err
		}
		for i, r := range refs {
			if skipped[i] {
				continue
			}
			person, _, ok, err := credit(titles, visible, r)
			if err != nil {
				return err
			}
			if !ok || person.ID != ids[i] {
				return core.ErrNotFound
			}
		}
		return nil
	})
	return skipped, err
}

// WithPersonCredit keeps a host's cache-only descriptor read in the same
// durable policy proof as the exact current credit. The callback must not
// publish data; its output is valid only after this method returns success.
func (s *Service) WithPersonCredit(ctx context.Context, viewer *core.Viewer, device core.Device, item core.RatingKey, tmdb int64, read func(*core.User, frontend.PersonDetail, core.Title) error) error {
	ctx = core.WithCatalogViewer(ctx, viewer)
	ctx, cancel := context.WithTimeout(ctx, peopleReadBudget)
	defer cancel()
	if read == nil {
		return core.ErrNotAvailable
	}
	return s.readPeople(ctx, viewer, func(snapshot *Service) error {
		person, err := snapshot.personCredit(ctx, viewer, device, item, tmdb)
		if err != nil {
			return err
		}
		current, err := snapshot.viewer(ctx, viewer)
		if err != nil {
			return err
		}
		title, err := snapshot.peopleTitle(ctx, current, item)
		if err != nil {
			return err
		}
		if err := read(current, person, *title); err != nil {
			return err
		}
		_, err = snapshot.personCredit(ctx, current, device, item, tmdb)
		return err
	})
}
