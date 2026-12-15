package collections

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// maxRemoteLookupsPerRun bounds uncached external-ID and detail lookups in a
// single list resolution pass so multi-hundred-item cold lists resolve in
// bounded batches across refreshes instead of timing out.
const maxRemoteLookupsPerRun = 100

// sourceResult is what one source contributed: titles in the source's own
// order (full titles when they came from TMDB, so they can be joined to the
// catalogue), plus problems worth showing the owner.
type sourceResult struct {
	err         error
	titles      []core.Title
	keys        []core.RatingKey // keys known to be in the catalogue already
	all         bool             // the whole catalogue
	warnings    []string
	incomplete  bool
	partialList string
	// assured lists, per title, the rules TMDB guaranteed when the rules
	// were pushed into this source's discover query.
	assured map[core.RatingKey][]*rule
	// resolved fills in a source's id/name once looked up, so saved specs
	// show what a label resolved to.
	resolvedID    int64
	resolvedLabel string
}

// kindsFor maps a media type to TMDB endpoint kinds.
func kindsFor(mediaType string) []string {
	if isPluginMediaType(mediaType) {
		return nil
	}
	switch mediaType {
	case MediaMovie:
		return []string{"movie"}
	case MediaShow:
		return []string{"tv"}
	}
	return []string{"movie", "tv"}
}

func coreType(kind string) core.MediaType {
	if kind == "tv" {
		return core.TypeShow
	}
	return core.TypeMovie
}

// want is how many candidates to pull from a ranked external source.
func wantFor(sp *core.CollectionSpec) int {
	if sp.Limit > 0 {
		w := sp.Limit * 3
		if w < 60 {
			w = 60
		}
		if w > 400 {
			w = 400
		}
		return w
	}
	return 200
}

func pagesFor(want int) int {
	p := (want + 19) / 20
	if p < 1 {
		p = 1
	}
	if p > 20 {
		p = 20
	}
	return p
}

func (s *Service) region(src string) string {
	if src != "" {
		return strings.ToUpper(src)
	}
	if s.catCfg != nil {
		if r := strings.ToUpper(strings.TrimSpace(s.catCfg().Region)); r != "" {
			return r
		}
	}
	return "US"
}

// discoverInto runs a discover-backed source for one kind. With match
// "all", the spec's rules are added to the query where TMDB can express
// them, so the source returns the titles that match (not just the most
// popular ones) and exact rules are guaranteed for what comes back.
func (s *Service) discoverInto(ctx context.Context, sp *core.CollectionSpec, kind string, q url.Values, rules []*rule, want int, res *sourceResult, what string, now time.Time) {
	var covered []*rule
	if sp.Match == MatchAll {
		for _, r := range rules {
			if what == "upcoming discovery" && r.airDateRule() {
				continue
			}
			extra := url.Values{}
			if ok, exact := s.translateDiscover(ctx, r, kind, extra, now); ok && mergeParams(q, extra) && exact {
				covered = append(covered, r)
			}
		}
	}
	if q.Get("sort_by") == "" {
		q.Set("sort_by", discoverSort(sp.Sort, kind))
	}
	items, total, err := s.api.discover(ctx, kind, q, want, pagesFor(want))
	if err != nil {
		res.incomplete = true
		res.warnings = append(res.warnings, fmt.Sprintf("TMDB %s: %v", what, err))
		var partial *partialListError
		if !errors.As(err, &partial) {
			return
		}
	}
	res.titles = append(res.titles, items...)
	if what == "upcoming discovery" && total > len(items) {
		res.warnings = append(res.warnings, fmt.Sprintf("Upcoming discovery is limited to %d of %d TMDB results", len(items), total))
	}
	if (sp.Sort == "latestEpisode" || sp.Sort == "latestSeasonPremiere") && total > len(items) {
		res.warnings = append(res.warnings, fmt.Sprintf("%s: showing results sorted from %d of %d matching titles", what, len(items), total))
	}
	if len(covered) == 0 {
		return
	}
	if res.assured == nil {
		res.assured = map[core.RatingKey][]*rule{}
	}
	for _, t := range items {
		res.assured[t.Key] = append(res.assured[t.Key], covered...)
	}
}

// mergeParams ANDs extra discover parameters into q. It reports false (and
// changes nothing) when the combination cannot be expressed: an OR list
// meeting another value of the same parameter, or a conflicting scalar.
func mergeParams(q, extra url.Values) bool {
	merged := map[string]string{}
	for k := range extra {
		v := extra.Get(k)
		cur := q.Get(k)
		switch {
		case cur == "" || cur == v:
			merged[k] = v
		case strings.HasSuffix(k, ".gte") || strings.HasSuffix(k, ".lte"):
			merged[k] = stricter(k, cur, v)
		case (strings.HasPrefix(k, "with_") || strings.HasPrefix(k, "without_")) && listParam(k):
			if strings.Contains(cur, "|") || strings.Contains(v, "|") {
				if !strings.HasPrefix(k, "without_") {
					return false
				}
			}
			merged[k] = cur + "," + v
		default:
			return false
		}
	}
	for k, v := range merged {
		q.Set(k, v)
	}
	return true
}

func listParam(k string) bool {
	switch k {
	case "with_genres", "without_genres", "with_keywords", "without_keywords", "with_companies", "without_companies",
		"with_people", "with_cast", "with_crew", "with_networks":
		return true
	}
	return false
}

// stricter keeps the tighter of two bounds (numbers or YYYY-MM-DD dates).
func stricter(k, a, b string) string {
	fa, ea := strconv.ParseFloat(a, 64)
	fb, eb := strconv.ParseFloat(b, 64)
	gte := strings.HasSuffix(k, ".gte")
	if ea == nil && eb == nil {
		if (gte && fb > fa) || (!gte && fb < fa) {
			return b
		}
		return a
	}
	if (gte && b > a) || (!gte && b < a) {
		return b
	}
	return a
}

// gather runs one source through its registered kind. Unknown kinds are
// skipped silently here; Validate rejects them before a spec is saved.
func (s *Service) gather(ctx context.Context, sp *core.CollectionSpec, src core.CollectionSource, rules []*rule, now time.Time) sourceResult {
	kinds := kindsFor(sp.MediaType)
	if src.MediaType == MediaMovie || src.MediaType == MediaShow {
		kinds = kindsFor(src.MediaType)
	}
	g := &Gather{Ctx: ctx, Svc: s, Spec: sp, Src: src, Rules: rules, Want: wantFor(sp), Kinds: kinds, now: now}
	if k, ok := s.kindRegistry().Lookup(src.Kind); ok {
		k.Gather(g)
	} else if strings.HasPrefix(src.Kind, "plugin:") {
		g.Fail(fmt.Errorf("catalogue source %s is no longer available from its add-on", src.Kind))
	}
	return g.Res
}

func sourceName(src core.CollectionSource) string {
	switch src.Kind {
	case "friendsWatchlist":
		return "your friends' watchlists"
	case "tmdbUserList":
		return "the TMDB list"
	case "traktList":
		return "the Trakt list"
	case "letterboxdList":
		return "the Letterboxd list"
	case "mdblist":
		return "the MDBList list"
	case "anilistList":
		return "the AniList list"
	case "stevenlu":
		return "the StevenLu list"
	case "tmdbDiscover":
		return "TMDB discover"
	case "watchProvider":
		return "the streaming service source"
	}
	return src.Kind
}

var idParams = map[string]string{
	"with_keywords": "keyword", "without_keywords": "keyword",
	"with_companies": "company", "without_companies": "company",
	"with_people": "person", "with_cast": "person", "with_crew": "person",
	"with_networks": "network", "with_watch_providers": "watchProvider", "without_watch_providers": "watchProvider",
}

var listSplit = regexp.MustCompile(`([,|])`)

// discoverParams copies raw discover parameters, resolving names where
// TMDB expects ids: with_keywords "christmas|holiday" becomes the keyword
// ids joined the same way, and with_genres accepts genre names.
func (s *Service) discoverParams(ctx context.Context, kind string, params map[string]string) (url.Values, error) {
	q := url.Values{}
	region := s.region(params["watch_region"])
	for k, v := range params {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || v == "" || k == "page" || k == "api_key" || k == "language" {
			continue
		}
		entity, isID := idParams[k]
		if !isID && k != "with_genres" && k != "without_genres" {
			q.Set(k, v)
			continue
		}
		parts := listSplit.Split(v, -1)
		seps := listSplit.FindAllString(v, -1)
		var b strings.Builder
		for i, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			var id int64
			if n, err := strconv.ParseInt(p, 10, 64); err == nil {
				id = n
			} else if !isID {
				g, ok := s.api.genreID(ctx, kind, p)
				if !ok {
					return nil, fmt.Errorf("unknown genre %q", p)
				}
				id = int64(g)
			} else {
				r, err := s.names.resolve(ctx, entity, ref{Name: p}, region)
				if err != nil || r.ID <= 0 {
					return nil, fmt.Errorf("couldn't find the %s %q on TMDB", entity, p)
				}
				id = r.ID
			}
			if b.Len() > 0 && i > 0 {
				b.WriteString(seps[i-1])
			}
			b.WriteString(strconv.FormatInt(id, 10))
		}
		if b.Len() > 0 {
			q.Set(k, b.String())
		}
	}
	if q.Get("with_watch_providers") != "" && q.Get("watch_region") == "" {
		q.Set("watch_region", region)
	}
	return q, nil
}

// resolveExternal maps list items to catalogue titles: by TMDB id, then
// IMDb id, then (Letterboxd) a cached slug, an exact TMDB title+year
// search, or the film page. It returns titles in list order, how many
// could not be matched, and how many were deferred to a later refresh to
// stay polite to Letterboxd and TMDB.
func (s *Service) resolveExternal(ctx context.Context, source string, refs []extRef) ([]core.Title, int, int) {
	titles, unresolved, pending, _ := s.resolveExternalDetailed(ctx, source, refs)
	return titles, unresolved, pending
}
func (s *Service) resolveExternalDetailed(ctx context.Context, source string, refs []extRef) ([]core.Title, int, int, []string) {
	type slot struct {
		key core.RatingKey
	}
	slots := make([]slot, len(refs))
	var mu sync.Mutex
	unresolved, pending := 0, 0
	issues := map[string]int{}
	filmPageBudget := 25
	remoteBudget := maxRemoteLookupsPerRun
	allowPage := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if filmPageBudget <= 0 {
			return false
		}
		filmPageBudget--
		return true
	}
	allowRemote := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if remoteBudget <= 0 {
			return false
		}
		remoteBudget--
		return true
	}
	reportIssue := func(err error) {
		reason := "could not be resolved by the metadata provider"
		if errors.Is(err, core.ErrMetadataIdentity) {
			reason = "have no supported catalogue identity"
		}
		if errors.Is(err, core.ErrMetadataFiltered) {
			reason = "are hidden by catalogue visibility rules"
		}
		mu.Lock()
		issues[reason]++
		mu.Unlock()
	}
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i := range refs {
		r := refs[i]
		i := i
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			key, deferred := s.resolveRef(ctx, source, r, allowPage, allowRemote, reportIssue)
			mu.Lock()
			defer mu.Unlock()
			if key == 0 {
				if deferred {
					pending++
				} else {
					unresolved++
				}
				return
			}
			slots[i].key = key
		}()
	}
	wg.Wait()
	// Several items can name one title (AniList lists each season of a
	// show); it is listed once, where it first appears.
	var keys []core.RatingKey
	listed := map[core.RatingKey]bool{}
	for _, sl := range slots {
		if sl.key != 0 && !listed[sl.key] {
			listed[sl.key] = true
			keys = append(keys, sl.key)
		}
	}
	titles, deferredHydration := s.titlesForBounded(ctx, keys, allowRemote)
	present := make(map[core.RatingKey]core.Title, len(titles))
	for _, t := range titles {
		present[t.Key] = t
	}
	// If an external item supplied an invalid TMDB ID alongside IMDb/TVDB/Title,
	// recover through its secondary identifiers before counting it unresolved.
	var retryKeys []core.RatingKey
	for i, sl := range slots {
		if sl.key == 0 {
			continue
		}
		if _, ok := present[sl.key]; ok || deferredHydration[sl.key] {
			continue
		}
		r := refs[i]
		if r.TMDB <= 0 || r.MetadataProvider != "" || (r.IMDB == "" && r.TVDB <= 0 && r.Title == "") {
			continue
		}
		fallback := r
		fallback.TMDB = 0
		if recovered, def := s.resolveRef(ctx, source, fallback, allowPage, allowRemote, nil); recovered != 0 {
			slots[i].key = recovered
			if _, ok := present[recovered]; !ok && !slicesContainsKey(retryKeys, recovered) {
				retryKeys = append(retryKeys, recovered)
			}
		} else if def {
			slots[i].key = 0
			pending++
		}
	}
	if len(retryKeys) > 0 {
		extraTitles, extraDeferred := s.titlesForBounded(ctx, retryKeys, allowRemote)
		for _, t := range extraTitles {
			present[t.Key] = t
		}
		for k := range extraDeferred {
			deferredHydration[k] = true
		}
	}
	var ordered []core.Title
	seenOut := map[core.RatingKey]bool{}
	for _, sl := range slots {
		if sl.key == 0 || seenOut[sl.key] {
			continue
		}
		seenOut[sl.key] = true
		if t, ok := present[sl.key]; ok {
			ordered = append(ordered, t)
		} else if deferredHydration[sl.key] {
			pending++
		} else {
			unresolved++
		}
	}
	var warnings []string
	for _, reason := range []string{"have no supported catalogue identity", "are hidden by catalogue visibility rules", "could not be resolved by the metadata provider"} {
		if count := issues[reason]; count > 0 {
			warnings = append(warnings, fmt.Sprintf("%d items %s", count, reason))
		}
	}
	return ordered, unresolved, pending, warnings
}

func slicesContainsKey(keys []core.RatingKey, target core.RatingKey) bool {
	for _, k := range keys {
		if k == target {
			return true
		}
	}
	return false
}

func tmdbRatingKey(id int64, typ string) core.RatingKey {
	if id <= 0 {
		return 0
	}
	switch typ {
	case "show":
		return core.ShowKey(id)
	case "movie", "":
		return core.MovieKey(id)
	}
	return 0
}

// localExternalKey resolves an IMDb or TVDB id from the local catalogue mirror
// without spending any remote lookup budget.
func (s *Service) localExternalKey(ctx context.Context, r extRef) core.RatingKey {
	if cat, ok := s.cat.(interface {
		LocalExternalKey(context.Context, string, int64, core.MediaType) core.RatingKey
	}); ok {
		return cat.LocalExternalKey(ctx, r.IMDB, r.TVDB, core.MediaType(r.Type))
	}
	return 0
}

func (s *Service) localFallbackTMDBKey(ctx context.Context, r extRef) core.RatingKey {
	cand := tmdbRatingKey(r.FallbackID, r.Type)
	if cand == 0 {
		return 0
	}
	stored, ok := s.cat.(interface {
		StoredTitle(context.Context, core.RatingKey) (*core.Title, error)
	})
	if !ok {
		return 0
	}
	t, err := stored.StoredTitle(ctx, cand)
	if err != nil || t == nil {
		return 0
	}
	if (r.IMDB != "" && t.IDs.IMDB != "" && !strings.EqualFold(r.IMDB, t.IDs.IMDB)) || (r.TVDB > 0 && t.IDs.TVDB > 0 && r.TVDB != t.IDs.TVDB) {
		return 0
	}
	return cand
}

func (s *Service) lookupEpisodeShow(ctx context.Context, imdbID string) *core.Title {
	if typed, ok := s.cat.(interface {
		ByExternalIDForType(context.Context, string, string, core.MediaType) (*core.Title, error)
	}); ok {
		if show, err := typed.ByExternalIDForType(ctx, "imdb", imdbID, core.TypeShow); err == nil && show != nil {
			return show
		}
		if ep, err := typed.ByExternalIDForType(ctx, "imdb", imdbID, core.TypeEpisode); err == nil && ep != nil && ep.ShowKey.Kind() == core.KindShow {
			if show, gerr := s.cat.Get(ctx, ep.ShowKey); gerr == nil && show != nil {
				return show
			}
		}
	}
	return nil
}

func (s *Service) lookupExternal(ctx context.Context, source, id, wantType string) *core.Title {
	if typed, ok := s.cat.(interface {
		ByExternalIDForType(context.Context, string, string, core.MediaType) (*core.Title, error)
	}); ok && (wantType == "movie" || wantType == "show") {
		if t, err := typed.ByExternalIDForType(ctx, source, id, core.MediaType(wantType)); err == nil && t != nil {
			return t
		}
		if source == "imdb" && wantType == "show" {
			return s.lookupEpisodeShow(ctx, id)
		}
		return nil
	}
	if t, err := s.cat.ByExternalID(ctx, source, id); err == nil && t != nil && (t.Type == core.TypeMovie || t.Type == core.TypeShow) && (wantType == "" || string(t.Type) == wantType) {
		return t
	}
	if source == "imdb" && (wantType == "show" || wantType == "") {
		return s.lookupEpisodeShow(ctx, id)
	}
	return nil
}

// resolveRef maps one external item to a rating key. allowPage reserves a
// Letterboxd film-page fetch and allowRemote reserves an uncached network
// lookup; deferred reports that one was needed but the budget was spent.
func (s *Service) resolveRef(ctx context.Context, source string, r extRef, allowPage func() bool, allowRemote func() bool, report func(error)) (core.RatingKey, bool) {
	if r.MetadataProvider != "" && r.ProviderID != "" {
		typ := core.MediaType(r.Type)
		ids := core.IDs{TMDB: r.TMDB, IMDB: r.IMDB, TVDB: r.TVDB}
		if cat, ok := s.cat.(interface {
			CachedMetadataMatch(context.Context, core.MediaType, core.IDs) core.RatingKey
		}); ok {
			if key := cat.CachedMetadataMatch(ctx, typ, ids); key != 0 {
				return key, false
			}
		}
		if cat, ok := s.cat.(interface {
			MaterializeMetadata(context.Context, string, core.MetadataRequest) (*core.Title, error)
		}); ok {
			hasCached := false
			if refCat, ok := s.cat.(interface {
				HasMetadataRef(context.Context, string, core.MediaType, string) bool
			}); ok {
				hasCached = refCat.HasMetadataRef(ctx, r.MetadataProvider, typ, r.ProviderID)
			}
			if !hasCached && allowRemote != nil && !allowRemote() {
				return 0, true
			}
			title, err := cat.MaterializeMetadata(ctx, r.MetadataProvider, core.MetadataRequest{ID: r.ProviderID, Type: typ, IDs: ids})
			if err == nil && title != nil {
				return title.Key, false
			}
			if err != nil && report != nil {
				report(err)
			}
			// A revoked/mismatched provider must not silently switch to another
			// identity source. The normal unmatched-item warning reports the gap.
			return 0, false
		}
	}
	if key := tmdbRatingKey(r.TMDB, r.Type); key != 0 {
		return key, false
	}
	cacheSrc, cacheID := "", ""
	switch {
	case r.IMDB != "":
		cacheSrc, cacheID = "imdb:"+r.Type, r.IMDB
		if r.Type == "" {
			cacheSrc = "imdb"
		}
	case r.TVDB > 0:
		cacheSrc, cacheID = "tvdb:"+r.Type, strconv.FormatInt(r.TVDB, 10)
		if r.Type == "" {
			cacheSrc = "tvdb"
		}
	case r.Slug != "":
		cacheSrc, cacheID = "letterboxd", r.Slug
	case r.Title != "":
		cacheSrc, cacheID = "title:"+r.Type, strings.ToLower(r.Title)+"|"+strconv.Itoa(r.Year)
	default:
		if key := tmdbRatingKey(r.FallbackID, r.Type); key != 0 {
			return key, false
		}
		return 0, false
	}
	var k int64
	if err := s.db.QueryRowContext(ctx, `SELECT key FROM collections_external WHERE source=? AND ext=?`, cacheSrc, cacheID).Scan(&k); err == nil {
		return core.RatingKey(k), false
	}
	remember := func(key core.RatingKey) core.RatingKey {
		if key != 0 {
			if _, err := s.db.ExecContext(ctx, `INSERT INTO collections_external(source,ext,key,at) VALUES(?,?,?,?)
				ON CONFLICT(source,ext) DO UPDATE SET key=excluded.key, at=excluded.at`, cacheSrc, cacheID, int64(key), s.now().Unix()); err != nil {
				s.log.Debug("collections: remember external key", "err", err)
			}
		}
		return key
	}
	if key := s.localExternalKey(ctx, r); key != 0 {
		return remember(key), false
	}
	if key := s.localFallbackTMDBKey(ctx, r); key != 0 {
		return remember(key), false
	}
	remoteReserved := false
	needRemote := func() bool {
		if remoteReserved {
			return true
		}
		if allowRemote != nil && !allowRemote() {
			return false
		}
		remoteReserved = true
		return true
	}
	if r.IMDB != "" {
		if !needRemote() {
			return 0, true
		}
		if t := s.lookupExternal(ctx, "imdb", r.IMDB, r.Type); t != nil {
			return remember(t.Key), false
		}
	}
	if r.TVDB > 0 {
		if !needRemote() {
			return 0, true
		}
		if t := s.lookupExternal(ctx, "tvdb", strconv.FormatInt(r.TVDB, 10), r.Type); t != nil {
			return remember(t.Key), false
		}
	}
	if r.Title != "" && s.api.configured() {
		if !needRemote() {
			return 0, true
		}
		if key := s.searchExact(ctx, r); key != 0 {
			return remember(key), false
		}
	}
	if r.Slug != "" && source == "letterboxdList" {
		if !allowPage() {
			return 0, true
		}
		id, typ, err := s.letterboxdFilmTMDB(ctx, r.Slug)
		if err == nil && id > 0 {
			if typ == "tv" {
				return remember(core.ShowKey(id)), false
			}
			return remember(core.MovieKey(id)), false
		}
	}
	if key := tmdbRatingKey(r.FallbackID, r.Type); key != 0 {
		return key, false
	}
	return 0, false
}

// searchExact finds a title on TMDB by exact (normalised) title and year.
func (s *Service) searchExact(ctx context.Context, r extRef) core.RatingKey {
	kinds := []string{"movie"}
	switch r.Type {
	case "show":
		kinds = []string{"tv"}
	case "":
		kinds = []string{"movie", "tv"}
	}
	want := normName(r.Title)
	for _, kind := range kinds {
		q := url.Values{"query": {r.Title}, "include_adult": {"false"}}
		if r.Year > 0 {
			if kind == "movie" {
				q.Set("year", strconv.Itoa(r.Year))
			} else {
				q.Set("first_air_date_year", strconv.Itoa(r.Year))
			}
		}
		var res tmdbPage
		if err := s.api.get(ctx, "/search/"+kind, q, &res); err != nil {
			continue
		}
		for _, it := range res.Results {
			name := firstNonEmpty(it.Title, it.Name)
			orig := firstNonEmpty(it.OriginalTitle, it.OriginalName)
			if normName(name) != want && normName(orig) != want {
				continue
			}
			date := firstNonEmpty(it.ReleaseDate, it.FirstAirDate)
			if r.Year > 0 && len(date) >= 4 {
				y, _ := strconv.Atoi(date[:4])
				if y < r.Year-1 || y > r.Year+1 {
					continue
				}
			}
			if kind == "tv" {
				return core.ShowKey(it.ID)
			}
			return core.MovieKey(it.ID)
		}
	}
	return 0
}

// titlesFor returns catalogue titles for keys, from the index, the mirror,
// or (for titles the mirror has never seen) an on-demand TMDB fetch.
func (s *Service) titlesFor(ctx context.Context, keys []core.RatingKey) []core.Title {
	var mu sync.Mutex
	budget := maxRemoteLookupsPerRun
	titles, _ := s.titlesForBounded(ctx, keys, func() bool {
		mu.Lock()
		defer mu.Unlock()
		if budget <= 0 {
			return false
		}
		budget--
		return true
	})
	return titles
}

func (s *Service) titlesForBounded(ctx context.Context, keys []core.RatingKey, allowRemote func() bool) ([]core.Title, map[core.RatingKey]bool) {
	if len(keys) == 0 {
		return nil, nil
	}
	catKeys, plugKeys := splitPluginKeys(keys)
	var loaded []core.Title
	if len(catKeys) > 0 {
		var err error
		loaded, err = loadTitles(ctx, s.db, catKeys)
		if err != nil {
			s.log.Debug("collections: load titles", "err", err)
		}
	}
	have := make(map[core.RatingKey]core.Title, len(loaded)+len(plugKeys))
	for _, t := range loaded {
		have[t.Key] = t
	}
	if len(plugKeys) > 0 {
		if pc := s.pluginCatalog(); pc != nil {
			plugTitles, err := pc.Titles(ctx, plugKeys)
			if err != nil {
				s.log.Debug("collections: load plugin titles", "err", err)
			}
			for _, t := range plugTitles {
				have[t.Key] = t
			}
		}
	}
	digitalGate := s.catCfg != nil && s.catCfg().ReleaseMode == config.ModeDigital
	now := s.now()
	deferred := map[core.RatingKey]bool{}
	var toFetch []core.RatingKey
	var reloadDBKeys []core.RatingKey
	for _, k := range catKeys {
		t, ok := have[k]
		if !ok {
			if allowRemote != nil && !allowRemote() {
				deferred[k] = true
				continue
			}
			toFetch = append(toFetch, k)
			continue
		}
		// Summary rows missing release dates or digital home-release checks are
		// hidden by visibleTitle/homeReleaseSQL in Plex even when present in
		// catalog_titles. Hydrate their details once within the lookup budget.
		needsRelease := t.Released.IsZero()
		needsDigital := digitalGate && t.Type == core.TypeMovie && !t.HomeReleaseChecked && !catalog.HomeReleaseAgeAdmitted(&t, now)
		if needsRelease || needsDigital {
			if allowRemote == nil || allowRemote() {
				toFetch = append(toFetch, k)
				reloadDBKeys = append(reloadDBKeys, k)
			}
		}
	}
	if len(toFetch) > 0 {
		var mu sync.Mutex
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for _, k := range toFetch {
			k := k
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				t, err := s.cat.Get(ctx, k)
				if err != nil || t == nil {
					return
				}
				mu.Lock()
				have[k] = *t
				mu.Unlock()
			}()
		}
		wg.Wait()
		if len(reloadDBKeys) > 0 {
			if refreshed, rerr := loadTitles(ctx, s.db, reloadDBKeys); rerr == nil {
				for _, t := range refreshed {
					if _, ok := have[t.Key]; ok {
						have[t.Key] = t
					}
				}
			}
		}
	}
	out := make([]core.Title, 0, len(keys))
	seen := map[core.RatingKey]bool{}
	for _, k := range keys {
		if t, ok := have[k]; ok && !seen[k] && (k.IsPluginKey() || t.Type == core.TypeMovie || t.Type == core.TypeShow) {
			seen[k] = true
			out = append(out, t)
		}
	}
	return out, deferred
}
