package cardigann

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/PuerkitoBio/goquery"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// Reserver reserves one unit of an indexer's daily budget ("hit" or
// "grab") before a request that counts against it.
type Reserver func(ctx context.Context, kind string) error

func noReserve(context.Context, string) error { return nil }

// query is one search attempt.
type query struct {
	mode            string // search, movie-search, tv-search
	q               string // title (and year for movies)
	keywords        string // q plus the episode string for TV
	season          int
	ep              int
	year            int
	matchIDs        core.IDs
	imdb            string // "tt0133093"
	tmdb            int64
	tvdb            int64
	wanted          []int // Newznab categories wanted
	exactCategories bool  // explicit plugin categories keep subcategory boundaries
	idSearch        bool
	broadcast       bool
	test            bool
}

// sanitizeTitle prepares a title for a site search: apostrophes are
// dropped and other punctuation becomes spaces.
func sanitizeTitle(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\'' || r == '’':
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func (r *Runner) modeParams(mode string) ([]string, bool) {
	p, ok := r.def.Caps.Modes[mode]
	return p, ok
}

func hasParam(params []string, p string) bool {
	for _, x := range params {
		if x == p {
			return true
		}
	}
	return false
}

// attempts builds the ordered queries for a request: an identifier search
// when the definition supports one, then a keyword search.
func (r *Runner) attempts(req core.SearchRequest, movieCats, tvCats []int) []query {
	if req.Category != "" {
		cats, err := core.SearchCategories(req.Category)
		if err != nil {
			return nil
		}
		return []query{{mode: "search", wanted: cats, exactCategories: true, q: strings.TrimSpace(req.Title), keywords: strings.TrimSpace(req.Title)}}
	}
	isTV := req.Type == core.TypeEpisode || req.Type == core.TypeShow || req.Season > 0
	base := query{wanted: movieCats, year: req.Year, mode: "movie-search"}
	if isTV {
		base = query{wanted: tvCats, year: req.Year, mode: "tv-search", season: req.Season, ep: req.Episode}
	}
	base.matchIDs = req.IDs
	base.matchIDs.IMDB = normalizeIMDb(base.matchIDs.IMDB)
	if len(base.wanted) == 0 {
		base.wanted = []int{2000}
		if isTV {
			base.wanted = []int{5000}
		}
	}
	if req.ManualQuery != "" {
		return []query{{mode: "search", wanted: base.wanted, q: req.ManualQuery, keywords: req.ManualQuery}}
	}
	params, ok := r.modeParams(base.mode)
	if !ok {
		base.mode = "search"
		params, _ = r.modeParams("search")
	}
	var broadcast []query
	if req.Daily && req.CanSearchByAirDate() {
		if title := sanitizeTitle(req.Title); title != "" {
			dated := base
			dated.q = title + " " + req.Released.UTC().Format("2006.01.02")
			dated.keywords = dated.q
			dated.season, dated.ep, dated.broadcast = 0, 0, true
			broadcast = append(broadcast, dated)
		}
	}
	epString := ""
	if isTV && (req.Season > 0 || (req.Season == 0 && req.Episode > 0)) {
		epString = fmt.Sprintf("S%02d", req.Season)
		if req.Episode > 0 {
			epString += fmt.Sprintf("E%02d", req.Episode)
		}
	}
	var out []query
	idq := base
	idq.idSearch = true
	if hasParam(params, "imdbid") {
		idq.imdb = base.matchIDs.IMDB
	}
	if req.IDs.TMDB > 0 && hasParam(params, "tmdbid") {
		idq.tmdb = req.IDs.TMDB
	}
	if req.IDs.TVDB > 0 && hasParam(params, "tvdbid") {
		idq.tvdb = req.IDs.TVDB
	}
	if idq.imdb != "" || idq.tmdb > 0 || idq.tvdb > 0 {
		idq.keywords = epString
		out = append(out, idq)
	}
	if title := sanitizeTitle(req.Title); title != "" {
		kq := base
		kq.q = title
		// Episode release names normally omit the series premiere year.
		// Keep Year as an explicit query variable and retain the canonical
		// IDs for validation, but do not AND an absent year into keywords.
		if req.Year > 0 && !isTV {
			kq.q = fmt.Sprintf("%s %d", title, req.Year)
		}
		kq.keywords = strings.TrimSpace(kq.q + " " + epString)
		out = append(out, kq)
	}
	if req.Category == "" && req.Type == core.TypeEpisode {
		var lists [][]query
		for _, n := range core.EpisodeSearchNumbers(req) {
			if n.Season == req.Season && n.Episode == req.Episode {
				lists = append(lists, out)
			} else {
				lists = append(lists, r.attempts(core.AliasSearchRequest(req, n), movieCats, tvCats))
			}
		}
		var combined []query
		for i := 0; ; i++ {
			any := false
			for _, list := range lists {
				if i < len(list) {
					any = true
					combined = append(combined, list[i])
				}
			}
			if !any {
				break
			}
		}
		if req.EpisodeCrosswalk != nil && len(broadcast) > 0 {
			first := min(len(lists), len(combined))
			return slices.Concat(combined[:first], broadcast, combined[first:])
		}
		out = combined
	}
	return append(broadcast, out...)
}

// searchVars builds the variables for one query.
func (r *Runner) searchVars(q query, cats []string) (vars, error) {
	v := r.vars()
	itoa := func(n int) string {
		if n <= 0 {
			return ""
		}
		return strconv.Itoa(n)
	}
	i64 := func(n int64) string {
		if n <= 0 {
			return ""
		}
		return strconv.FormatInt(n, 10)
	}
	qtype := "search"
	switch q.mode {
	case "movie-search":
		qtype = "movie"
	case "tv-search":
		qtype = "tvsearch"
	}
	season := itoa(q.season)
	if q.season == 0 && q.ep > 0 {
		season = "0"
	}
	qm := map[string]string{
		"Type": qtype, "Q": q.q, "Keywords": q.keywords, "Season": season, "Ep": itoa(q.ep),
		"Episode": itoa(q.ep), "Year": itoa(q.year), "IMDBID": q.imdb, "IMDBIDShort": strings.TrimPrefix(q.imdb, "tt"),
		"TMDBID": i64(q.tmdb), "TVDBID": i64(q.tvdb), "Limit": "100", "Offset": "0", "Extended": "1",
		"Categories": strings.Join(cats, ","),
	}
	v["Query"] = qm
	kw, err := applyFilters(q.keywords, r.def.Search.KeywordsFilters, r.env(v))
	if err != nil {
		return nil, fmt.Errorf("keywords filters: %w", err)
	}
	v["Keywords"] = kw
	v["Categories"] = cats
	return v, nil
}

// pathApplies reports whether a search path serves the requested site
// categories ("!" as the first entry inverts the list).
func pathApplies(pathCats, cats []string) bool {
	if len(pathCats) == 0 {
		return true
	}
	invert := pathCats[0] == "!"
	list := pathCats
	if invert {
		list = pathCats[1:]
	}
	hit := false
	for _, c := range cats {
		for _, p := range list {
			if c == p {
				hit = true
			}
		}
	}
	if invert {
		return !hit
	}
	return hit
}

// fallbackAttempts builds secondary queries tried only when the primary
// attempts return no results (without error): OriginalTitle, structural
// aliases, and season-pack / complete-series queries for TV episodes on
// torrent trackers.
func (r *Runner) fallbackAttempts(req core.SearchRequest, movieCats, tvCats []int) []query {
	if req.Category != "" || req.ManualQuery != "" {
		return nil
	}
	isTV := req.Type == core.TypeEpisode || req.Type == core.TypeShow || req.Season > 0
	base := query{wanted: movieCats, year: req.Year, mode: "movie-search"}
	if isTV {
		base = query{wanted: tvCats, year: req.Year, mode: "tv-search", season: req.Season, ep: req.Episode}
	}
	base.matchIDs = req.IDs
	base.matchIDs.IMDB = normalizeIMDb(base.matchIDs.IMDB)
	if len(base.wanted) == 0 {
		base.wanted = []int{2000}
		if isTV {
			base.wanted = []int{5000}
		}
	}
	if _, ok := r.modeParams(base.mode); !ok {
		base.mode = "search"
	}
	epString := ""
	if isTV && (req.Season > 0 || (req.Season == 0 && req.Episode > 0)) {
		epString = fmt.Sprintf("S%02d", req.Season)
		if req.Episode > 0 {
			epString += fmt.Sprintf("E%02d", req.Episode)
		}
	}
	primarySanitized := strings.ToLower(sanitizeTitle(req.Title))
	seenTitle := map[string]bool{primarySanitized: true}
	var altTitles []string
	addOne := func(raw string) {
		s := sanitizeTitle(raw)
		k := strings.ToLower(s)
		if s == "" || seenTitle[k] {
			return
		}
		seenTitle[k] = true
		altTitles = append(altTitles, s)
	}
	addTitle := func(raw string) {
		addOne(raw)
		if folded := newznab.FoldSearchTitle(raw); folded != raw {
			addOne(folded)
		}
	}
	if folded := newznab.FoldSearchTitle(req.Title); folded != req.Title {
		addOne(folded)
	}
	if req.OriginalTitle != "" {
		addTitle(req.OriginalTitle)
	}
	if req.EnglishTitle != "" {
		addTitle(req.EnglishTitle)
	}
	for _, a := range releaseparse.TitleAliases(req.Title) {
		addTitle(a)
	}
	if req.OriginalTitle != "" {
		for _, a := range releaseparse.TitleAliases(req.OriginalTitle) {
			addTitle(a)
		}
	}
	if req.EnglishTitle != "" {
		for _, a := range releaseparse.TitleAliases(req.EnglishTitle) {
			addTitle(a)
		}
	}
	for _, a := range releaseparse.SubtitleAliases(req.Title, req.AlternativeTitles) {
		addTitle(a)
	}
	if req.OriginalTitle != "" {
		for _, a := range releaseparse.SubtitleAliases(req.OriginalTitle, req.AlternativeTitles) {
			addTitle(a)
		}
	}
	if req.EnglishTitle != "" {
		for _, a := range releaseparse.SubtitleAliases(req.EnglishTitle, req.AlternativeTitles) {
			addTitle(a)
		}
	}
	var out []query
	for _, t := range altTitles {
		kq := base
		kq.q = t
		if req.Year > 0 && !isTV {
			kq.q = fmt.Sprintf("%s %d", t, req.Year)
		}
		kq.keywords = strings.TrimSpace(kq.q + " " + epString)
		out = append(out, kq)
	}
	// Anime releases are numbered from the series start ("Show - 1071").
	if tokens := releaseparse.AnimeSearchEpisodeTokens(req); len(tokens) > 0 && isTV {
		var allTitles []string
		if primary := sanitizeTitle(req.Title); primary != "" {
			allTitles = append(allTitles, primary)
		}
		allTitles = append(allTitles, altTitles...)
		for _, token := range tokens {
			for _, t := range allTitles {
				aq := base
				aq.season, aq.ep = 0, 0
				aq.q = t
				aq.keywords = t + " " + token
				out = append(out, aq)
			}
		}
	}
	// Season-pack rescue when an episode search returned 0 single-episode rows.
	if isTV && req.Season > 0 && req.Episode > 0 {
		allTitles := []string{}
		if primary := sanitizeTitle(req.Title); primary != "" {
			allTitles = append(allTitles, primary)
		}
		allTitles = append(allTitles, altTitles...)
		seasonStr := fmt.Sprintf("S%02d", req.Season)
		isUsenet := strings.EqualFold(r.def.Protocol, "usenet")
		for _, t := range allTitles {
			sq := base
			sq.ep = 0
			sq.q = t
			sq.keywords = strings.TrimSpace(t + " " + seasonStr)
			out = append(out, sq)
			if !isUsenet {
				sqWord := sq
				sqWord.keywords = strings.TrimSpace(fmt.Sprintf("%s Season %d", t, req.Season))
				out = append(out, sqWord)
			}
		}
	}
	if req.Type == core.TypeEpisode {
		if req.ReleaseAliasesOnly {
			out = nil
		}
		for _, n := range core.EpisodeAliases(req) {
			out = append(out, r.fallbackAttempts(core.AliasSearchRequest(req, n), movieCats, tvCats)...)
		}
	}
	return out
}

// Search runs a request's attempts in order and returns the first
// non-empty result set.
func (r *Runner) Search(ctx context.Context, req core.SearchRequest, movieCats, tvCats []int, reserve Reserver) ([]core.Release, error) {
	if s := r.http; s != nil && lane.Of(ctx).Lane == lane.Play {
		s.mu.Lock()
		s.playing++
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.playing--
			s.mu.Unlock()
		}()
	}
	if _, err := core.SearchCategories(req.Category); err != nil {
		return nil, err
	}
	if reserve == nil {
		reserve = noReserve
	}
	attempts := r.attempts(req, movieCats, tvCats)
	if len(attempts) == 0 {
		return nil, errors.New("search request has no title or supported identifier")
	}
	fallbackCat := config.DefaultCategoryForIdentityMedia(config.IdentityMediaTypeForSearch(req))
	stampMissing := func(res []core.Release) []core.Release {
		if fallbackCat == 0 {
			return res
		}
		for i := range res {
			if res[i].Category == 0 {
				res[i].Category = fallbackCat
			}
		}
		return res
	}
	out := newznab.AttemptResult{}
	seen := map[string]bool{}
	run := func(queries []query, width, required int) {
		for base := 0; base < len(queries) && ctx.Err() == nil; base += width {
			batch := queries[base:min(base+width, len(queries))]
			results := make([]newznab.AttemptResult, len(batch))
			if len(batch) == 1 {
				results[0] = r.search(ctx, batch[0], reserve)
			} else {
				var wg sync.WaitGroup
				for i, q := range batch {
					wg.Go(func() {
						results[i] = r.search(ctx, q, reserve)
					})
				}
				wg.Wait()
			}
			stop := false
			for i, result := range results {
				if result.Err != nil {
					if out.Err == nil {
						out.Err = result.Err
					}
					stop = stop || stopsAttempts(result.Err) || core.KeepWork(ctx) && errors.Is(result.Err, ErrLogin)
					r.log.Debug("cardigann search attempt failed", "indexer", r.id, "mode", batch[i].mode, "err", result.Err)
				}
				for _, rel := range result.Releases {
					key := rel.GUID
					if rel.InfoHash != "" {
						key = rel.InfoHash
					}
					if !seen[key] {
						seen[key] = true
						out.Releases = append(out.Releases, rel)
					}
				}
			}
			if stop || (base+len(batch) >= required && len(out.Releases) > 0) {
				return
			}
		}
	}
	required := 1
	if attempts[0].broadcast {
		required = 2 // date and numbered searches both contribute candidates
	}
	if req.EpisodeCrosswalk != nil && req.Category == "" && req.ManualQuery == "" {
		required = len(core.EpisodeSearchNumbers(req))
		if slices.ContainsFunc(attempts, func(q query) bool { return q.broadcast }) {
			required++
		}
	}
	run(attempts, 1, required)
	if out.Err == nil && len(out.Releases) == 0 && ctx.Err() == nil {
		fallbacks := r.fallbackAttempts(req, movieCats, tvCats)
		width := 1
		// Only a viewer waiting for results can burst the fallback queries.
		if len(fallbacks) > 0 && r.def.RequestDelay <= 0 && burstAllowed(ctx) {
			width = 4
		}
		run(fallbacks, width, 1)
	}
	// Missing or rejected sessions exclude the site for this pass.
	if core.KeepWork(ctx) && ctx.Err() == nil && errors.Is(out.Err, ErrLogin) {
		core.NoteKeepPolicy(ctx, core.KeepCoverageSignedOut)
		return nil, nil
	}
	out.Releases = stampMissing(out.Releases)
	return out.Finish(ctx)
}

func stopsAttempts(err error) bool {
	return errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, core.ErrIndexerHostBusy)
}

// Recent lists the site's latest releases in the movie and TV categories:
// one keywordless search, which is how Prowlarr builds an RSS feed for a
// site without one. It never pages and never retries.
func (r *Runner) Recent(ctx context.Context, movieCats, tvCats []int, reserve Reserver) ([]core.Release, error) {
	if reserve == nil {
		reserve = noReserve
	}
	if len(movieCats) == 0 {
		movieCats = []int{2000}
	}
	if len(tvCats) == 0 {
		tvCats = []int{5000}
	}
	wanted := append(append([]int{}, movieCats...), tvCats...)
	out := r.search(ctx, query{mode: "search", wanted: wanted}, reserve)
	if core.KeepWork(ctx) && ctx.Err() == nil && errors.Is(out.Err, ErrLogin) {
		return nil, nil
	}
	return out.Finish(ctx)
}

// found is one parsed row before conversion.
type found struct {
	rel  core.Release
	cats []int
	imdb string
	tmdb int64
	tvdb int64
}

func (r *Runner) search(ctx context.Context, q query, reserve Reserver) newznab.AttemptResult {
	var cats []string
	if q.test {
		for _, m := range r.def.Caps.CategoryMappings {
			if m.Default {
				cats = append(cats, m.ID)
			}
		}
	} else if len(r.def.Caps.CategoryMappings) > 0 {
		cats = r.def.trackerCategories(q.wanted)
		if len(cats) == 0 {
			// The site carries nothing in the wanted categories.
			return newznab.AttemptResult{}
		}
	}
	ctx, err := r.searchSession(ctx)
	if err != nil {
		return newznab.AttemptResult{Err: err}
	}
	v, err := r.searchVars(q, cats)
	if err != nil {
		return newznab.AttemptResult{Err: err}
	}
	var rows []found
	var firstErr error
	for _, p := range r.def.Search.Paths {
		if err := ctx.Err(); err != nil {
			break
		}
		if !pathApplies(p.Categories, cats) {
			continue
		}
		got, err := r.searchPath(ctx, p, v, reserve)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			var rateLimit *newznab.RateLimitError
			if errors.As(err, &rateLimit) {
				newznab.NoteBackendRateLimit(ctx, rateLimit)
				break
			}
			if stopsAttempts(err) || core.KeepWork(ctx) && errors.Is(err, ErrLogin) {
				break
			}
		}
		// Every private row counts before the filters below drop any.
		for _, f := range got {
			core.NotePrivate(ctx, []core.Release{f.rel})
		}
		rows = append(rows, got...)
	}
	if firstErr == nil {
		firstErr = ctx.Err()
	}
	return newznab.AttemptResult{Releases: r.finish(rows, q), Err: firstErr}
}

// finish applies row filters and request matching, de-duplicating.
func (r *Runner) finish(rows []found, q query) []core.Release {
	seen := map[string]bool{}
	var out []core.Release
	for _, f := range rows {
		if !q.test && !q.idSearch {
			skip := false
			for _, flt := range r.def.Search.Rows.Filters {
				if flt.Name == "andmatch" {
					limit, _ := strconv.Atoi(arg(flt, 0))
					if !andMatch(f.rel.Name, q.keywords, limit) {
						skip = true
					}
				}
			}
			if skip {
				continue
			}
		}
		if !q.test && len(f.cats) > 0 && len(q.wanted) > 0 {
			ok := false
			for _, c := range f.cats {
				for _, w := range q.wanted {
					if c == w || (family(c) == family(w) && (!q.exactCategories || w%1000 == 0)) {
						ok = true
					}
				}
			}
			if !ok {
				continue
			}
		}
		if q.matchIDs.IMDB != "" && f.imdb != "" && q.matchIDs.IMDB != f.imdb {
			continue
		}
		if q.matchIDs.TMDB > 0 && f.tmdb > 0 && q.matchIDs.TMDB != f.tmdb {
			continue
		}
		if q.matchIDs.TVDB > 0 && f.tvdb > 0 && q.matchIDs.TVDB != f.tvdb {
			continue
		}
		key := f.rel.GUID
		if f.rel.InfoHash != "" {
			key = f.rel.InfoHash
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, f.rel)
	}
	return out
}

// searchPath issues one search request and parses its rows.
func (r *Runner) searchPath(ctx context.Context, p SearchPath, v vars, reserve Reserver) ([]found, error) {
	inputs := p.Inputs
	if p.InheritInputs {
		inputs = mergeInputs(r.def.Search.Inputs, p.Inputs)
	}
	form, raw, err := r.renderInputs(inputs, v, !r.def.Search.AllowEmptyInputs)
	if err != nil {
		return nil, err
	}
	path, err := render(p.Path, v, url.QueryEscape)
	if err != nil {
		return nil, err
	}
	target, err := r.resolve(path, nil)
	if err != nil {
		return nil, err
	}
	// The method may be templated ("{{ if .Keywords }}post{{ else }}get{{ end }}").
	m := p.Method
	if strings.Contains(m, "{{") {
		if m, err = render(m, v, nil); err != nil {
			return nil, err
		}
		m = strings.ToLower(strings.TrimSpace(m))
	}
	method := http.MethodGet
	switch m {
	case "", "get":
	case "post":
		method = http.MethodPost
	default:
		return nil, fmt.Errorf("%s: search method %q is not supported", r.def.Name, m)
	}
	req := request{method: method, url: target.String(), form: form, raw: raw, headers: r.headers(r.def.Search.Headers, v), follow: r.def.FollowRedirect || p.FollowRedirect}
	if core.KeepWork(ctx) {
		// Charge only at departure, once across redirects and challenge retries.
		req.hit = &newznab.PendingHit{}
		req.chargeHit = sync.OnceValue(func() error { return reserve(req.hit.Context(ctx), "hit") })
	} else if err := reserve(ctx, "hit"); err != nil {
		return nil, err
	}
	_, version := r.session()
	resp, err := r.http.do(ctx, req)
	if req.hit != nil {
		if settleErr := req.hit.Settle(); err == nil {
			err = settleErr
		}
	}
	if err != nil {
		return nil, err
	}
	if r.def.Login != nil {
		if needed, hard := r.loginNeeded(resp, p.Response.Type); needed {
			if !hard {
				// The page lacks the signed-in marker but may still list
				// results (some sites omit it on search pages): only sign in
				// again when nothing could be read.
				if rows, err := r.readResponse(resp, p, v); err == nil && len(rows) > 0 {
					return rows, nil
				}
			}
			if err := r.reauth(ctx, version); err != nil {
				return nil, err
			}
			if resp, err = r.http.do(ctx, req); err != nil {
				return nil, err
			}
			if needed, hard := r.loginNeeded(resp, p.Response.Type); needed && hard {
				return nil, fmt.Errorf("%s: %w: the site did not accept the session after signing in", r.def.Name, ErrLogin)
			}
		}
	}
	if resp.redirected() {
		// Not a login redirect: follow it once more by hand.
		if strings.HasPrefix(resp.location, "magnet:") {
			return nil, fmt.Errorf("%s: search redirected to a magnet link", r.def.Name)
		}
		next := req
		next.anonymous = resp.anonymous
		next.url, next.method, next.form, next.raw, next.follow = resp.location, http.MethodGet, nil, "", true
		if resp, err = r.http.do(ctx, next); err != nil {
			return nil, err
		}
	}
	return r.readResponse(resp, p, v)
}

// readResponse checks a search response's status and parses its rows.
func (r *Runner) readResponse(resp *response, p SearchPath, v vars) ([]found, error) {
	switch {
	case resp.status == http.StatusTooManyRequests:
		// The indexer client pauses the site until Retry-After.
		return nil, &newznab.RateLimitError{RetryAfter: resp.header.Get("Retry-After"), Err: fmt.Errorf("%s: the site is rate limiting requests (HTTP 429)", r.def.Name)}
	case resp.status == http.StatusUnauthorized || resp.status == http.StatusForbidden:
		return nil, fmt.Errorf("%s: %w: HTTP %d", r.def.Name, ErrLogin, resp.status)
	case resp.redirected():
		return nil, fmt.Errorf("%s: search was redirected", r.def.Name)
	case resp.status/100 == 5:
		return nil, unavailable{fmt.Errorf("%s: search returned HTTP %d", r.def.Name, resp.status)}
	case resp.status/100 != 2:
		return nil, fmt.Errorf("%s: search returned HTTP %d", r.def.Name, resp.status)
	}
	body := r.http.text(resp)
	if len(r.def.Search.PreprocessingFilters) > 0 {
		var err error
		if body, err = applyFilters(body, r.def.Search.PreprocessingFilters, r.env(v)); err != nil {
			return nil, err
		}
	}
	if msg := p.Response.NoResultsMessage; msg != "" && strings.TrimSpace(body) == strings.TrimSpace(msg) {
		return nil, nil
	}
	if strings.TrimSpace(body) == "" && p.Response.Type == "json" {
		return nil, nil
	}
	switch p.Response.Type {
	case "json":
		return r.parseJSON(body, resp.url, v)
	case "xml":
		doc, err := parseXMLDocument([]byte(body))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.def.Name, err)
		}
		return r.parseDocument(doc, resp.url, v)
	default:
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("%s: parse page: %w", r.def.Name, err)
		}
		if msg := p.Response.NoResultsMessage; msg != "" && strings.Contains(doc.Text(), msg) {
			return nil, nil
		}
		return r.parseDocument(doc, resp.url, v)
	}
}

// loginNeeded reports a response that shows the session is gone. hard
// marks an unfollowed redirect or an auth status; a soft sign is an HTML
// page lacking the login test selector.
func (r *Runner) loginNeeded(resp *response, respType string) (needed, hard bool) {
	if resp.redirected() && !strings.HasPrefix(resp.location, "magnet:") {
		return true, true
	}
	if resp.status == http.StatusUnauthorized || resp.status == http.StatusForbidden {
		return true, true
	}
	// Non-2xx error pages (e.g. 429 rate limit or 5xx maintenance) lack the
	// logged-in selector but do not indicate an expired session.
	if resp.status/100 != 2 {
		return false, false
	}
	t := r.def.Login.Test
	if t == nil || t.Selector == "" || respType == "json" || respType == "xml" {
		return false, false
	}
	ct := strings.ToLower(resp.header.Get("Content-Type"))
	if ct != "" && !strings.Contains(ct, "html") {
		return false, false
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(r.http.text(resp)))
	if err != nil {
		return false, false
	}
	m, err := compileCSS(mustRender(t.Selector, r.vars()))
	if err != nil {
		return false, false
	}
	return doc.FindMatcher(m).Length() == 0, false
}

// parseDocument reads rows from an HTML or XML document.
func (r *Runner) parseDocument(doc *goquery.Document, base *url.URL, v vars) ([]found, error) {
	if err := r.checkDocErrors(doc, v); err != nil {
		return nil, err
	}
	rowsSel := r.def.Search.Rows
	sel, err := render(rowsSel.Selector, v, nil)
	if err != nil {
		return nil, err
	}
	m, err := compileCSS(sel)
	if err != nil {
		return nil, err
	}
	rows := doc.FindMatcher(m)
	if rowsSel.Remove != "" {
		rm, err := compileCSS(rowsSel.Remove)
		if err != nil {
			return nil, err
		}
		rows.FindMatcher(rm).Remove()
	}
	list := make([]*goquery.Selection, 0, rows.Length())
	rows.Each(func(_ int, s *goquery.Selection) { list = append(list, s) })
	if rowsSel.After > 0 {
		// Clamped: a huge "after" (an int converted from a float the
		// definition gave) would overflow i below and index out of range.
		after := min(rowsSel.After, len(list))
		var merged []*goquery.Selection
		for i := 0; i < len(list); i++ {
			cur := list[i]
			for j := 1; j <= after && i+j < len(list); j++ {
				cur.AppendSelection(list[i+j].Contents())
			}
			merged = append(merged, cur)
			i += after
		}
		list = merged
	}
	var out []found
	var firstErr error
	for _, row := range list {
		rv := v.clone()
		rv["Result"] = map[string]string{}
		f, err := r.parseRow(rv, base, func(s Selector, env filterEnv) (string, bool, error) {
			return htmlValue(s, row, env)
		})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			r.log.Debug("cardigann: skipped row", "indexer", r.id, "err", err)
			continue
		}
		if rowsSel.DateHeaders != nil && f.rel.PubDate.IsZero() {
			if d, ok := r.dateHeader(row, *rowsSel.DateHeaders, rv); ok {
				f.rel.PubDate = d
			}
		}
		out = append(out, f)
	}
	if len(out) == 0 && firstErr != nil {
		return nil, fmt.Errorf("%s: no result row could be read: %w", r.def.Name, firstErr)
	}
	return out, nil
}

func (r *Runner) checkDocErrors(doc *goquery.Document, v vars) error {
	env := r.env(v)
	for _, e := range r.def.Search.Error {
		m, err := compileCSS(mustRender(e.Selector, v))
		if err != nil {
			return err
		}
		hit := doc.FindMatcher(m).First()
		if hit.Length() == 0 {
			continue
		}
		msg := normalizeSpace(hit.Text())
		if e.Message != nil {
			if val, ok, err := htmlValue(*e.Message, doc.Selection, env); err == nil && ok {
				msg = val
			}
		}
		return fmt.Errorf("%s: the site reported an error: %s", r.def.Name, abbreviate(msg))
	}
	return nil
}

// dateHeader finds the nearest preceding row matching the dateheaders
// selector (walking up to the parent's previous siblings when needed).
func (r *Runner) dateHeader(row *goquery.Selection, sel Selector, v vars) (time.Time, bool) {
	env := r.env(v)
	prev := row.Prev()
	if prev.Length() == 0 {
		prev = row.Parent().Prev()
	}
	for guard := 0; prev.Length() > 0 && guard < 500; guard++ {
		if val, ok, err := htmlValue(sel, prev, env); err == nil && ok && val != "" {
			if t, err := fuzzyTime(val, r.now()); err == nil {
				return t, true
			}
		}
		next := prev.Prev()
		if next.Length() == 0 {
			next = prev.Parent().Prev()
		}
		prev = next
	}
	return time.Time{}, false
}

// parseJSON reads rows from a JSON response.
func (r *Runner) parseJSON(body string, base *url.URL, v vars) ([]found, error) {
	root, err := decodeJSON([]byte(body))
	if err != nil {
		return nil, fmt.Errorf("%s: response is not JSON: %w", r.def.Name, err)
	}
	rowsSel := r.def.Search.Rows
	env := r.env(v)
	if rowsSel.Count != nil {
		if val, ok, err := jsonValue(*rowsSel.Count, root, nil, env); err == nil && ok {
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n < 1 {
				return nil, nil
			}
		}
	}
	sel, err := render(rowsSel.Selector, v, nil)
	if err != nil {
		return nil, err
	}
	rows, ok, err := jsonRows(root, sel)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.def.Name, err)
	}
	if !ok {
		if rowsSel.MissingAttributeEqualsNoResults {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: the response has no %q", r.def.Name, sel)
	}
	var out []found
	var firstErr error
	for _, row := range rows {
		items := []any{row}
		var parent any
		if rowsSel.Attribute != "" || rowsSel.Multiple {
			node := row
			if rowsSel.Attribute != "" {
				var has bool
				if node, has = jsonPath(row, rowsSel.Attribute); !has {
					continue
				}
			}
			if rowsSel.Multiple {
				parent = row
				switch x := node.(type) {
				case []any:
					items = x
				case map[string]any:
					items = objectValues(x)
				default:
					items = nil
				}
			} else {
				items = []any{node}
			}
		}
		for _, item := range items {
			rv := v.clone()
			rv["Result"] = map[string]string{}
			it, par := item, parent
			f, err := r.parseRow(rv, base, func(s Selector, env filterEnv) (string, bool, error) {
				return jsonValue(s, it, par, env)
			})
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			out = append(out, f)
		}
	}
	if len(out) == 0 && firstErr != nil {
		return nil, fmt.Errorf("%s: no result row could be read: %w", r.def.Name, firstErr)
	}
	return out, nil
}

// optionalFields never fail a row when missing.
var optionalFields = map[string]bool{
	"imdb": true, "imdbid": true, "tmdbid": true, "rageid": true, "tvdbid": true, "tvmazeid": true,
	"traktid": true, "doubanid": true, "poster": true, "banner": true, "description": true, "genre": true,
}

type rowData struct {
	title, details, download, magnet, infohash string
	size                                       int64
	seeders, leechers, grabs                   int
	date                                       time.Time
	cats                                       []int
	imdb                                       string
	tmdb, tvdb                                 int64
}

// parseRow evaluates the fields of one row in order; each value is visible
// to later fields as .Result.<name>.
func (r *Runner) parseRow(v vars, base *url.URL, eval func(Selector, filterEnv) (string, bool, error)) (found, error) {
	res := v.result()
	env := r.env(v)
	var d rowData
	for _, f := range r.def.Search.Fields {
		optional := f.Selector.Optional || optionalFields[f.Name] || hasMod(f.Modifiers, "optional")
		val, ok, err := eval(f.Selector, env)
		if err != nil {
			if optional {
				res[f.Name] = ""
				continue
			}
			return found{}, fmt.Errorf("field %s: %w", f.Name, err)
		}
		if !ok || strings.TrimSpace(val) == "" {
			if f.Selector.HasDefault {
				val = mustRender(f.Selector.Default, v)
			}
			if !ok && val == "" && !optional {
				return found{}, fmt.Errorf("field %s: %w", f.Name, errNotFound)
			}
			if val == "" {
				res[f.Name] = ""
				continue
			}
		}
		val, err = r.applyField(&d, f, val, base)
		if err != nil {
			if optional {
				continue
			}
			return found{}, fmt.Errorf("field %s: %w", f.Name, err)
		}
		res[f.Name] = val
	}
	return r.toFound(d)
}

func hasMod(mods []string, m string) bool {
	for _, x := range mods {
		if strings.EqualFold(x, m) {
			return true
		}
	}
	return false
}

var digitsRE = regexp.MustCompile(`\d+`)
var imdbRE = regexp.MustCompile(`(?i)tt([0-9]+)|([0-9]{5,})`)

func normalizeIMDb(value string) string {
	digits := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "tt")
	if strings.Trim(digits, "0123456789") != "" {
		m := imdbRE.FindStringSubmatch(value)
		if m == nil {
			return ""
		}
		digits = m[1] + m[2]
	}
	if id, err := strconv.ParseInt(digits, 10, 64); err == nil && id > 0 && len(digits) <= 10 {
		return fmt.Sprintf("tt%07d", id)
	}
	return ""
}

func (r *Runner) applyField(d *rowData, f Field, val string, base *url.URL) (string, error) {
	switch f.Name {
	case "title":
		if hasMod(f.Modifiers, "append") {
			d.title += val
		} else {
			d.title = val
		}
		return d.title, nil
	case "download":
		if strings.HasPrefix(strings.ToLower(val), "magnet:") {
			d.magnet = val
			return val, nil
		}
		u, err := r.resolve(val, base)
		if err != nil {
			return val, err
		}
		d.download = u.String()
		return d.download, nil
	case "magnet":
		d.magnet = val
	case "infohash":
		d.infohash = val
	case "details", "comments":
		u, err := r.resolve(val, base)
		if err != nil {
			return val, err
		}
		if f.Name == "details" || d.details == "" {
			d.details = u.String()
		}
		return u.String(), nil
	case "category":
		cats := r.def.mapSiteCategory(val)
		if hasMod(f.Modifiers, "noappend") {
			d.cats = cats
		} else {
			d.cats = appendUnique(d.cats, cats)
		}
	case "categorydesc":
		cats := r.def.mapSiteCategoryDesc(val)
		if hasMod(f.Modifiers, "noappend") {
			d.cats = cats
		} else {
			d.cats = appendUnique(d.cats, cats)
		}
	case "size":
		d.size = parseSize(val)
	case "seeders":
		d.seeders = coerceInt(val)
	case "leechers":
		d.leechers = coerceInt(val)
	case "grabs":
		d.grabs = coerceInt(val)
	case "date":
		t, err := fuzzyTime(val, r.now())
		if err != nil {
			r.log.Debug("cardigann: unreadable date", "indexer", r.id, "value", abbreviate(val))
		} else {
			d.date = t
		}
	case "imdb", "imdbid":
		if imdb := normalizeIMDb(val); imdb != "" {
			d.imdb = imdb
		}
	case "tmdbid":
		if m := digitsRE.FindString(val); m != "" {
			d.tmdb, _ = strconv.ParseInt(m, 10, 64)
		}
	case "tvdbid":
		if m := digitsRE.FindString(val); m != "" {
			d.tvdb, _ = strconv.ParseInt(m, 10, 64)
		}
	case "poster":
		if u, err := r.resolve(val, base); err == nil {
			return u.String(), nil
		}
	}
	return val, nil
}

func appendUnique(list, add []int) []int {
	for _, a := range add {
		dup := false
		for _, x := range list {
			if x == a {
				dup = true
			}
		}
		if !dup {
			list = append(list, a)
		}
	}
	return list
}

// toFound converts row data into a release.
func (r *Runner) toFound(d rowData) (found, error) {
	title := strings.TrimSpace(d.title)
	if title == "" {
		return found{}, errors.New("row has no title")
	}
	rel := core.Release{Name: title, Size: d.size, PubDate: d.date, Grabs: d.grabs, Category: bestCategory(d.cats), TitleIDs: core.IDs{IMDB: d.imdb, TMDB: d.tmdb, TVDB: d.tvdb}}
	rel.SourceLanguage = r.language
	if r.def.Protocol == "usenet" {
		if d.download == "" {
			return found{}, errors.New("row has no NZB download link")
		}
		rel.NZBURL = d.download
	} else {
		rel.Protocol = core.ProtocolTorrent
		rel.Private = r.def.IsPrivate()
		rel.Seeders, rel.Peers = d.seeders, d.seeders+d.leechers
		rel.NZBURL = d.download
		rel.MagnetURL = d.magnet
		if strings.HasPrefix(strings.ToLower(rel.NZBURL), "magnet:") {
			if rel.MagnetURL == "" {
				rel.MagnetURL = rel.NZBURL
			}
			rel.NZBURL = ""
		}
		rel.InfoHash = newznab.NormalizeInfoHash(d.infohash)
		if rel.InfoHash == "" && rel.MagnetURL != "" {
			rel.InfoHash = newznab.InfoHashFromMagnet(rel.MagnetURL)
		}
		if rel.Private {
			rel.SetTorrentSource(rel.MagnetURL, nil)
		} else if rel.MagnetURL == "" && rel.InfoHash != "" {
			rel.MagnetURL = newznab.MagnetFor(rel.InfoHash, title, nil)
		}
		if rel.NZBURL == "" && rel.MagnetURL == "" {
			return found{}, errors.New("row has no download link, magnet or info hash")
		}
	}
	switch {
	case d.details != "":
		rel.GUID = d.details
	case rel.NZBURL != "":
		rel.GUID = rel.NZBURL
	case rel.InfoHash != "":
		rel.GUID = rel.InfoHash
	default:
		rel.GUID = rel.MagnetURL
	}
	return found{rel: rel, cats: d.cats, imdb: d.imdb, tmdb: d.tmdb, tvdb: d.tvdb}, nil
}

// burstAllowed is whether someone waits on the search, reported to the
// lane shadow.
func burstAllowed(ctx context.Context) bool {
	allowed := !core.IsUnattendedSearch(ctx) && !core.IsBackgroundCheck(ctx)
	lane.Shadow(lane.SiteBurst, lane.Of(ctx), lane.Burst, lane.Indexer, lane.Bool(allowed))
	return allowed
}
