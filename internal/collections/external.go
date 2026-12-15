package collections

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	nethtml "golang.org/x/net/html"

	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/mdblist"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

// ExternalBases are the origins external list sources are fetched from.
// Tests point them at httptest servers; the URLs owners paste are always
// validated against the real hosts.
type ExternalBases struct {
	TraktAPI        string // https://api.trakt.tv
	Letterboxd      string // https://letterboxd.com
	MDBList         string // https://mdblist.com
	MDBListAPI      string // https://api.mdblist.com
	MDBListPageSize int    // optional page size override for tests; defaults to 1000
	MDBListMaxItems int    // optional item cap override for tests; defaults to maxMembers (5000)
	AniListAPI      string // https://graphql.anilist.co
	AnimeIDs        string // the anime id mapping document (anilist -> TMDB/TVDB/IMDb)
	StevenLu        string // https://popular-movies-data.stevenlu.com
}

func defaultBases() ExternalBases {
	return ExternalBases{TraktAPI: "https://api.trakt.tv", Letterboxd: "https://letterboxd.com", MDBList: "https://mdblist.com", MDBListAPI: mdblist.EffectiveBaseURL(),
		AniListAPI: "https://graphql.anilist.co",
		AnimeIDs:   "https://raw.githubusercontent.com/Fribb/anime-lists/master/anime-list-mini.json",
		StevenLu:   "https://popular-movies-data.stevenlu.com"}
}

// withDefaults fills origins left empty with the real ones.
func (b ExternalBases) withDefaults() ExternalBases {
	d := defaultBases()
	for _, f := range []struct {
		v *string
		d string
	}{
		{&b.TraktAPI, d.TraktAPI}, {&b.Letterboxd, d.Letterboxd}, {&b.MDBList, d.MDBList}, {&b.MDBListAPI, d.MDBListAPI},
		{&b.AniListAPI, d.AniListAPI}, {&b.AnimeIDs, d.AnimeIDs}, {&b.StevenLu, d.StevenLu},
	} {
		if *f.v == "" {
			*f.v = f.d
		}
	}
	return b
}

// extRef is a title named by an external list.
type extRef struct {
	MetadataProvider string
	ProviderID       string
	TMDB             int64
	FallbackID       int64 // legacy MDBList id when explicit tmdb_id is absent
	IMDB             string
	TVDB             int64
	Type             string // "movie", "show" or "" (unknown)
	Title            string
	Year             int
	Slug             string // Letterboxd film slug
}

// webClient fetches public pages politely: it identifies itself, spaces
// requests per host, and caches responses.
type webClient struct {
	http *http.Client
	ua   string
	now  func() time.Time
	ttl  time.Duration
	gaps map[string]time.Duration // minimum spacing per host

	mu    sync.Mutex
	last  map[string]time.Time
	cache map[string]webEntry
	hostL map[string]*sync.Mutex
}

type webEntry struct {
	body    []byte
	header  http.Header
	expires time.Time
}

func newWebClient(c *http.Client, ua string, now func() time.Time) *webClient {
	if c == nil {
		c = egress.Client(egress.CapMetadata, 30*time.Second)
	}
	return &webClient{http: c, ua: ua, now: now, ttl: 6 * time.Hour,
		gaps: map[string]time.Duration{"letterboxd.com": 1500 * time.Millisecond, "mdblist.com": time.Second, "api.mdblist.com": time.Second, "api.trakt.tv": 500 * time.Millisecond,
			"graphql.anilist.co": 2 * time.Second, "popular-movies-data.stevenlu.com": time.Second, "raw.githubusercontent.com": time.Second},
		last: map[string]time.Time{}, cache: map[string]webEntry{}, hostL: map[string]*sync.Mutex{}}
}

// List services must not redirect a server-side request to another origin.
func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 || len(via) > 0 && (req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host) {
		return fmt.Errorf("external list redirect changes origin")
	}
	return nil
}

type freshListContextKey struct{}

func freshLists(ctx context.Context) bool { return ctx.Value(freshListContextKey{}) == true }

type listHTTPError struct {
	status  int
	message string
}

func (e *listHTTPError) Error() string { return e.message }

var errHTTPNotFound = errors.New("not found")

func (w *webClient) get(ctx context.Context, rawURL string, hdr map[string]string) ([]byte, http.Header, error) {
	return w.do(ctx, http.MethodGet, rawURL, nil, hdr, nil, true)
}

// post sends body (a JSON query) and caches the reply by URL and body.
// APIs such as GraphQL report failures inside an HTTP 200 reply, so check
// vets a fresh reply first: a reply it rejects is returned as an error
// and not cached.
func (w *webClient) post(ctx context.Context, rawURL string, body []byte, hdr map[string]string, check func([]byte) error) ([]byte, http.Header, error) {
	return w.do(ctx, http.MethodPost, rawURL, body, hdr, check, true)
}

func (w *webClient) do(ctx context.Context, method, rawURL string, reqBody []byte, hdr map[string]string, check func([]byte) error, cache bool) ([]byte, http.Header, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	cacheKey := rawURL
	if reqBody != nil {
		cacheKey += "\x00" + string(reqBody)
	}
	w.mu.Lock()
	if e, ok := w.cache[cacheKey]; cache && ok && !freshLists(ctx) && w.now().Before(e.expires) {
		w.mu.Unlock()
		return e.body, e.header, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		w.mu.Unlock()
		return nil, nil, err
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	hl := w.hostL[host]
	if hl == nil {
		hl = &sync.Mutex{}
		w.hostL[host] = hl
	}
	w.mu.Unlock()

	// One request at a time per host, spaced by the host's gap.
	hl.Lock()
	defer hl.Unlock()
	w.mu.Lock()
	gap := w.gaps[host]
	wait := time.Until(w.last[host].Add(gap))
	w.mu.Unlock()
	if wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, nil, ctx.Err()
		case <-t.C:
		}
	}
	var rd io.Reader
	if reqBody != nil {
		rd = bytes.NewReader(reqBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", w.ua)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if !cache || freshLists(ctx) {
		req.Header.Set("Cache-Control", "no-cache")
	}
	client := *w.http
	if host == "graphql.anilist.co" || host == "popular-movies-data.stevenlu.com" || u.Query().Has("apikey") {
		client.CheckRedirect = sameOriginRedirect
	}
	resp, err := client.Do(req)
	w.mu.Lock()
	w.last[host] = time.Now()
	w.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		now := time.Now()
		delay := time.Minute
		if d, ok := retryafter.Parse(resp.Header.Get("Retry-After"), now, 24*time.Hour); ok {
			delay = d
		} else if d, ok := parseRateLimitReset(resp.Header.Get("X-RateLimit-Reset"), now, 24*time.Hour); ok {
			delay = d
		}
		w.mu.Lock()
		w.last[host] = now.Add(delay - gap)
		w.mu.Unlock()
		return nil, nil, &listHTTPError{resp.StatusCode, fmt.Sprintf("%s: rate limited (%s)", u.Host, resp.Status)}
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, nil, fmt.Errorf("%s: %w", u.Host, errHTTPNotFound)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, nil, &listHTTPError{resp.StatusCode, fmt.Sprintf("%s: access denied (%s); is the list public?", u.Host, resp.Status)}
	case resp.StatusCode != http.StatusOK:
		return nil, nil, &listHTTPError{resp.StatusCode, fmt.Sprintf("%s: %s", u.Host, resp.Status)}
	}
	if check != nil {
		if err := check(body); err != nil {
			return nil, nil, err
		}
	}
	if !cache {
		return body, resp.Header, nil
	}
	w.mu.Lock()
	if len(w.cache) > 2000 {
		w.cache = map[string]webEntry{}
	}
	ttl := w.ttl
	if host == "popular-movies-data.stevenlu.com" {
		ttl = 24 * time.Hour
	}
	w.cache[cacheKey] = webEntry{body: body, header: resp.Header.Clone(), expires: w.now().Add(ttl)}
	w.mu.Unlock()
	return body, resp.Header, nil
}

// ---------------------------------------------------------------------------
// URL parsing

func parseListURL(raw string, hosts ...string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("paste the list's URL")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("that is not a URL")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("use an https URL")
	}
	h := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	for _, want := range hosts {
		if h == want {
			return u, nil
		}
	}
	return nil, fmt.Errorf("expected a %s URL", hosts[0])
}

var (
	traktUserList = regexp.MustCompile(`^/users/([^/]+)/lists/([^/]+)/?$`)
	traktList     = regexp.MustCompile(`^/lists/([^/]+)/?$`)
	lbList        = regexp.MustCompile(`^/([^/]+)/list/([^/]+)/?`)
	mdbShare      = regexp.MustCompile(`^/(?:lists/)?share/([A-Za-z0-9_-]+)(?:/(?:items|json))?/?$`)
	mdbToken      = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	mdbList       = regexp.MustCompile(`^/lists/([^/]+)/([^/]+)/?`)
)

// parseTraktURL returns the API path of a public Trakt list's items.
func parseTraktURL(raw string) (string, error) {
	u, err := parseListURL(raw, "trakt.tv", "app.trakt.tv", "api.trakt.tv")
	if err != nil {
		return "", err
	}
	if m := traktUserList.FindStringSubmatch(u.Path); m != nil {
		return "/users/" + url.PathEscape(m[1]) + "/lists/" + url.PathEscape(m[2]) + "/items", nil
	}
	if m := traktList.FindStringSubmatch(u.Path); m != nil {
		return "/lists/" + url.PathEscape(m[1]) + "/items", nil
	}
	return "", fmt.Errorf("use a list URL like https://trakt.tv/users/<user>/lists/<list>")
}

// parseLetterboxdURL returns the canonical path of a Letterboxd list.
func parseLetterboxdURL(raw string) (string, error) {
	u, err := parseListURL(raw, "letterboxd.com")
	if err != nil {
		return "", err
	}
	m := lbList.FindStringSubmatch(u.Path)
	if m == nil {
		return "", fmt.Errorf("use a list URL like https://letterboxd.com/<user>/list/<list>/")
	}
	return "/" + m[1] + "/list/" + m[2] + "/", nil
}

// parseMDBListURL returns the list path and its explicit ordering options.
func parseMDBListURL(raw string) (string, url.Values, error) {
	u, err := parseListURL(raw, "mdblist.com", "api.mdblist.com")
	invalid := errors.New(extend.T("Couldn't read this MDBList link. Paste a list link from MDBList.").Source)
	if err != nil {
		return "", nil, invalid
	}
	query := u.Query()
	order := url.Values{}
	for _, key := range []string{"sort", "sortorder", "order"} {
		if query.Has(key) {
			order.Set(key, query.Get(key))
		}
	}
	if m := mdbShare.FindStringSubmatch(u.Path); m != nil {
		return "/lists/share/" + m[1], order, nil
	}
	m := mdbList.FindStringSubmatch(u.Path)
	if m == nil || m[2] == "json" || m[1] == "share" || strings.EqualFold(u.Hostname(), "api.mdblist.com") {
		return "", nil, invalid
	}
	for _, key := range []string{"share", "token", "share_token"} {
		if query.Has(key) {
			token := query.Get(key)
			if !mdbToken.MatchString(token) {
				return "", nil, invalid
			}
			return "/lists/share/" + token, order, nil
		}
	}
	order.Del("order")
	return "/lists/" + url.PathEscape(m[1]) + "/" + url.PathEscape(m[2]), order, nil
}

// ---------------------------------------------------------------------------
// Trakt

const maxExternalPages = 10

func (s *Service) fetchTrakt(ctx context.Context, rawURL string) ([]extRef, error) {
	path, err := parseTraktURL(rawURL)
	if err != nil {
		return nil, err
	}
	clientID := ""
	if s.traktCfg != nil {
		clientID = strings.TrimSpace(s.traktCfg().ClientID)
	}
	if clientID == "" {
		return nil, fmt.Errorf("Trakt lists need a Trakt client ID (Settings → Trakt)")
	}
	hdr := map[string]string{"trakt-api-version": "2", "trakt-api-key": clientID, "Content-Type": "application/json"}
	var out []extRef
	for page := 1; page <= maxExternalPages; page++ {
		body, h, err := s.web.get(ctx, s.bases.TraktAPI+path+"?page="+strconv.Itoa(page)+"&limit=100", hdr)
		if err != nil {
			if page == 1 || ctx.Err() != nil {
				return nil, fmt.Errorf("trakt: %w", err)
			}
			return out, &partialListError{msg: fmt.Sprintf("Trakt list is incomplete: page %d failed: %v", page, err)}
		}
		var items []struct {
			Type  string `json:"type"`
			Movie *struct {
				Title string `json:"title"`
				Year  int    `json:"year"`
				IDs   struct {
					TMDB int64  `json:"tmdb"`
					IMDB string `json:"imdb"`
					TVDB int64  `json:"tvdb"`
				} `json:"ids"`
			} `json:"movie"`
			Show *struct {
				Title string `json:"title"`
				Year  int    `json:"year"`
				IDs   struct {
					TMDB int64  `json:"tmdb"`
					IMDB string `json:"imdb"`
					TVDB int64  `json:"tvdb"`
				} `json:"ids"`
			} `json:"show"`
		}
		if err := json.Unmarshal(body, &items); err != nil {
			if page > 1 && len(out) > 0 {
				return out, &partialListError{msg: fmt.Sprintf("Trakt list is incomplete: page %d has an invalid response: %v", page, err)}
			}
			return nil, fmt.Errorf("trakt: unexpected response: %w", err)
		}
		for _, it := range items {
			switch {
			case it.Movie != nil && (it.Type == "movie" || it.Type == ""):
				out = append(out, extRef{TMDB: it.Movie.IDs.TMDB, IMDB: it.Movie.IDs.IMDB, Type: "movie", Title: it.Movie.Title, Year: it.Movie.Year})
			case it.Show != nil:
				// Seasons and episodes of a show count as the show.
				out = append(out, extRef{TMDB: it.Show.IDs.TMDB, IMDB: it.Show.IDs.IMDB, TVDB: it.Show.IDs.TVDB, Type: "show", Title: it.Show.Title, Year: it.Show.Year})
			}
		}
		pages, _ := strconv.Atoi(h.Get("X-Pagination-Page-Count"))
		if pages <= page || len(items) == 0 {
			break
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Letterboxd

var (
	lbTagRe  = regexp.MustCompile(`<(?:div|li)\b[^>]*\bdata-(?:film|item)-slug="[^"]*"[^>]*>`)
	lbAttrRe = regexp.MustCompile(`\bdata-([a-z-]+)="([^"]*)"`)
	lbImgAlt = regexp.MustCompile(`<img\b[^>]*\balt="([^"]*)"`)
	lbNextRe = regexp.MustCompile(`<a\b[^>]*class="[^"]*\bnext\b[^"]*"[^>]*href="([^"]+)"`)
	lbYearRe = regexp.MustCompile(`^(.*?)\s*\((\d{4})\)\s*$`)
	lbTMDBRe = regexp.MustCompile(`data-tmdb-id="(\d+)"`)
	lbTypeRe = regexp.MustCompile(`data-tmdb-type="(movie|tv)"`)
	lbLinkRe = regexp.MustCompile(`themoviedb\.org/(movie|tv)/(\d+)`)
)

// parseLetterboxdList extracts films from one list page and the next
// page's path, handling both the classic poster markup and the newer
// LazyPoster components.
func parseLetterboxdList(page []byte) ([]extRef, string) {
	s := string(page)
	var out []extRef
	seen := map[string]bool{}
	locs := lbTagRe.FindAllStringIndex(s, -1)
	for i, loc := range locs {
		tag := s[loc[0]:loc[1]]
		attrs := map[string]string{}
		for _, m := range lbAttrRe.FindAllStringSubmatch(tag, -1) {
			attrs[m[1]] = html.UnescapeString(m[2])
		}
		slug := firstNonEmpty(attrs["film-slug"], attrs["item-slug"])
		if slug == "" || seen[slug] {
			continue
		}
		seen[slug] = true
		ref := extRef{Slug: slug, Type: "movie"}
		name := firstNonEmpty(attrs["item-name"], attrs["film-name"])
		if name == "" {
			end := len(s)
			if i+1 < len(locs) {
				end = locs[i+1][0]
			}
			if m := lbImgAlt.FindStringSubmatch(s[loc[1]:end]); m != nil {
				name = html.UnescapeString(m[1])
			}
		}
		if m := lbYearRe.FindStringSubmatch(name); m != nil {
			name = m[1]
			ref.Year, _ = strconv.Atoi(m[2])
		}
		if y, err := strconv.Atoi(firstNonEmpty(attrs["film-release-year"], attrs["item-release-year"])); err == nil {
			ref.Year = y
		}
		ref.Title = strings.TrimSpace(name)
		out = append(out, ref)
	}
	next := ""
	if m := lbNextRe.FindStringSubmatch(s); m != nil {
		next = html.UnescapeString(m[1])
	}
	return out, next
}

func (s *Service) fetchLetterboxd(ctx context.Context, rawURL string) ([]extRef, error) {
	path, err := parseLetterboxdURL(rawURL)
	if err != nil {
		return nil, err
	}
	var out []extRef
	next := path
	for page := 1; page <= maxExternalPages && next != ""; page++ {
		if !strings.HasPrefix(next, "/") {
			if u, err := url.Parse(next); err == nil {
				next = u.Path
			}
		}
		body, _, err := s.web.get(ctx, s.bases.Letterboxd+next, nil)
		if err != nil {
			if page == 1 || ctx.Err() != nil {
				return nil, fmt.Errorf("letterboxd: %w", err)
			}
			return out, &partialListError{msg: fmt.Sprintf("Letterboxd list is incomplete: page %d failed: %v", page, err)}
		}
		refs, nxt := parseLetterboxdList(body)
		out = append(out, refs...)
		if nxt == next {
			break
		}
		next = nxt
	}
	return out, nil
}

// letterboxdFilmTMDB reads the TMDB id from a Letterboxd film page.
func (s *Service) letterboxdFilmTMDB(ctx context.Context, slug string) (int64, string, error) {
	body, _, err := s.web.get(ctx, s.bases.Letterboxd+"/film/"+url.PathEscape(slug)+"/", nil)
	if err != nil {
		return 0, "", err
	}
	typ := "movie"
	if m := lbTypeRe.FindSubmatch(body); m != nil {
		typ = string(m[1])
	}
	if m := lbTMDBRe.FindSubmatch(body); m != nil {
		id, _ := strconv.ParseInt(string(m[1]), 10, 64)
		return id, typ, nil
	}
	if m := lbLinkRe.FindSubmatch(body); m != nil {
		id, _ := strconv.ParseInt(string(m[2]), 10, 64)
		return id, string(m[1]), nil
	}
	return 0, "", errUnresolved
}

// ---------------------------------------------------------------------------
// MDBList

// mdbListDefaultPageSize matches MDBList's documented 1,000-item page ceiling
// so lists up to maxMembers (5,000) finish in 5 data pages while staying well
// under webClient's response cap and MDBList's rate limit.
const mdbListDefaultPageSize = 1000

func parseRateLimitReset(raw string, now time.Time, maxDelay time.Duration) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	unixSec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || unixSec <= 0 {
		return 0, false
	}
	d := time.Unix(unixSec, 0).Sub(now)
	if d <= 0 {
		return 0, false
	}
	if maxDelay > 0 && d > maxDelay {
		d = maxDelay
	}
	return d, true
}

type mdbListItem struct {
	ID        json.Number `json:"id"`
	TMDBID    json.Number `json:"tmdb_id"`
	TMDBIDAlt json.Number `json:"tmdbid"`
	IDs       struct {
		TMDB json.Number `json:"tmdb"`
	} `json:"ids"`
	IMDB        string      `json:"imdb_id"`
	IMDBAlt     string      `json:"imdb"`
	TVDB        json.Number `json:"tvdb_id"`
	TVDBAlt     json.Number `json:"tvdbid"`
	Title       string      `json:"title"`
	MediaType   string      `json:"mediatype"`
	ReleaseYear json.Number `json:"release_year"`
	YearAlt     json.Number `json:"year"`
}

func parseMDBInt64(nums ...json.Number) int64 {
	for _, num := range nums {
		if n, err := num.Int64(); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func decodeMDBListPage(body []byte) ([]mdbListItem, error) {
	var items []mdbListItem
	if err := json.Unmarshal(body, &items); err == nil && items != nil {
		return items, nil
	}
	var obj struct {
		Movies []mdbListItem `json:"movies"`
		Shows  []mdbListItem `json:"shows"`
		Items  []mdbListItem `json:"items"`
	}
	if err := json.Unmarshal(body, &obj); err != nil || (obj.Items == nil && obj.Movies == nil && obj.Shows == nil) {
		return nil, errors.New(extend.T("Couldn't read this MDBList link. MDBList sent no list data.").Source)
	}
	for i := range obj.Movies {
		obj.Movies[i].MediaType = firstNonEmpty(obj.Movies[i].MediaType, "movie")
	}
	for i := range obj.Shows {
		obj.Shows[i].MediaType = firstNonEmpty(obj.Shows[i].MediaType, "show")
	}
	return append(append(obj.Items, obj.Movies...), obj.Shows...), nil
}

func mdbListExtRef(it mdbListItem) extRef {
	r := extRef{
		IMDB:  firstNonEmpty(it.IMDB, it.IMDBAlt),
		Title: it.Title,
		TVDB:  parseMDBInt64(it.TVDB, it.TVDBAlt),
		Year:  int(parseMDBInt64(it.ReleaseYear, it.YearAlt)),
	}
	if tmdb := parseMDBInt64(it.TMDBID, it.TMDBIDAlt, it.IDs.TMDB); tmdb > 0 {
		r.TMDB = tmdb
	} else if legacyID := parseMDBInt64(it.ID); legacyID > 0 {
		if r.IMDB == "" && r.TVDB == 0 {
			r.TMDB = legacyID
		} else {
			r.FallbackID = legacyID
		}
	}
	switch strings.ToLower(strings.TrimSpace(it.MediaType)) {
	case "movie":
		r.Type = "movie"
	case "show", "tv", "series":
		r.Type = "show"
	}
	return r
}

func mdbListRefKey(r extRef) string {
	return fmt.Sprintf("%s|tmdb:%d|fallback:%d|imdb:%s|tvdb:%d|title:%s|year:%d",
		r.Type, r.TMDB, r.FallbackID, strings.ToLower(strings.TrimSpace(r.IMDB)), r.TVDB,
		strings.ToLower(strings.TrimSpace(r.Title)), r.Year)
}

// mdbListSavedOrder reads the sort the public list page uses. The JSON
// export defaults to list rank when no sort is requested.
func mdbListSavedOrder(body []byte) (sortBy, direction string) {
	z := nethtml.NewTokenizer(bytes.NewReader(body))
	for {
		switch z.Next() {
		case nethtml.ErrorToken:
			return sortBy, direction
		case nethtml.StartTagToken, nethtml.SelfClosingTagToken:
			name, more := z.TagName()
			if string(name) != "input" {
				continue
			}
			var id, value string
			for more {
				var key, val []byte
				key, val, more = z.TagAttr()
				switch string(key) {
				case "id":
					id = string(val)
				case "value":
					value = string(val)
				}
			}
			switch id {
			case "sort":
				sortBy = value
			case "sortorder":
				direction = value
			}
			if sortBy != "" && direction != "" {
				return sortBy, direction
			}
		}
	}
}

func (s *Service) mdbListOwnerKey(ctx context.Context) string {
	if key := strings.TrimSpace(ratings.MDBListAPIKey(ctx, s.db, s.sealer)); key != "" {
		return key
	}
	if auth := s.authDep(); auth != nil {
		if owner, err := auth.Owner(ctx); err == nil && owner != nil {
			tokens := mdblist.TokenStore{DB: s.db, Sealer: s.sealer}
			grant, err := tokens.Load(ctx, owner.ID)
			if err == nil {
				return strings.TrimSpace(grant.APIKey)
			}
		}
	}
	return ""
}

func mdbListRequestError(err error) error {
	if errors.Is(err, errHTTPNotFound) {
		return errors.New(extend.T("Couldn't read this MDBList link. The list is private or the link no longer works.").Source)
	}
	var upstream *listHTTPError
	if errors.As(err, &upstream) {
		switch upstream.status {
		case http.StatusUnauthorized:
			return errors.New(extend.T("Couldn't read this MDBList link. Reconnect your MDBList account and try again.").Source)
		case http.StatusForbidden:
			return errors.New(extend.T("Couldn't read this MDBList link. The list is private or the link no longer works.").Source)
		case http.StatusTooManyRequests:
			return errors.New(extend.T("Couldn't read this MDBList link. MDBList has received too many requests. Try again later.").Source)
		}
	}
	return errors.New(extend.T("Couldn't read this MDBList link. MDBList did not respond as expected. Try again.").Source)
}

func (s *Service) fetchMDBList(ctx context.Context, rawURL string) ([]extRef, error) {
	path, query, err := parseMDBListURL(rawURL)
	if err != nil {
		return nil, err
	}
	// MDBList's CDN can serve stale pages even with Cache-Control: no-cache.
	// Use one fresh token across the web requests for this read.
	token := rand.Text()
	shared := strings.HasPrefix(path, "/lists/share/")
	webQuery := url.Values{}
	for key, values := range query {
		webQuery[key] = values
	}
	if direction := webQuery.Get("order"); direction != "" && !webQuery.Has("sortorder") {
		webQuery.Set("sortorder", direction)
	}
	webQuery.Del("order")
	if shared || len(webQuery) == 0 {
		pageQuery := url.Values{"ether_refresh": {token}}
		for key, values := range webQuery {
			pageQuery[key] = values
		}
		body, _, err := s.web.do(ctx, http.MethodGet, s.bases.MDBList+path+"?"+pageQuery.Encode(), nil, nil, nil, false)
		if err == nil {
			sortBy, direction := mdbListSavedOrder(body)
			if !webQuery.Has("sort") && sortBy != "" {
				webQuery.Set("sort", sortBy)
			}
			if !webQuery.Has("sortorder") && (direction == "desc" || (direction == "asc" && sortBy != "")) {
				webQuery.Set("sortorder", direction)
			}
			if shared {
				if refs, ok := s.mdbListShareCards(ctx, path, body, webQuery, token); ok {
					return refs, nil
				}
			}
		}
	}
	webQuery.Set("ether_refresh", token)
	refs, err := s.fetchMDBListJSON(ctx, s.bases.MDBList, path+"/json", webQuery, false)
	if err == nil || !shared {
		return refs, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	key := s.mdbListOwnerKey(ctx)
	if key == "" {
		return nil, errors.New(extend.T("Couldn't read this MDBList link. Private lists need an MDBList API key.").Source)
	}
	if query.Get("sort") == "srank" {
		query.Set("sort", "rank")
	}
	if direction := query.Get("sortorder"); direction != "" && !query.Has("order") {
		query.Set("order", direction)
	}
	query.Del("sortorder")
	query.Set("unified", "true")
	query.Set("apikey", key)
	return s.fetchMDBListJSON(ctx, s.bases.MDBListAPI, path+"/items", query, true)
}

func (s *Service) fetchMDBListJSON(ctx context.Context, base, path string, query url.Values, api bool) ([]extRef, error) {
	pageSize := s.bases.MDBListPageSize
	if pageSize <= 0 {
		pageSize = mdbListDefaultPageSize
	}
	maxItems := s.bases.MDBListMaxItems
	if maxItems <= 0 {
		maxItems = maxMembers
	}
	// Allow enough pages to collect maxItems plus one overflow check and
	// moderate boundary overlap, while bounding pathological upstreams that
	// drip a single new item per page.
	maxPages := ((maxItems+pageSize-1)/pageSize)*2 + 2
	hdr := map[string]string{"Accept": "application/json"}
	var out []extRef
	seen := make(map[string]struct{})
	offset := 0
	query.Set("limit", strconv.Itoa(pageSize))
	for page := 1; ; page++ {
		query.Set("offset", strconv.Itoa(offset))
		pageURL := strings.TrimRight(base, "/") + path + "?" + query.Encode()
		body, headers, err := s.web.do(ctx, http.MethodGet, pageURL, nil, hdr, nil, false)
		if err != nil {
			if page == 1 || ctx.Err() != nil {
				return nil, mdbListRequestError(err)
			}
			return out, &partialListError{msg: fmt.Sprintf("MDBList list is incomplete: page %d failed: %v", page, mdbListRequestError(err))}
		}
		items, err := decodeMDBListPage(body)
		if err != nil {
			if page > 1 && len(out) > 0 {
				return out, &partialListError{msg: fmt.Sprintf("MDBList list is incomplete: page %d has an invalid response: %v", page, err)}
			}
			return nil, err
		}
		if len(items) == 0 {
			break
		}
		addedOnPage := 0
		for _, it := range items {
			r := mdbListExtRef(it)
			key := mdbListRefKey(r)
			if _, dup := seen[key]; dup {
				continue
			}
			if len(out) >= maxItems {
				return out, &partialListError{msg: fmt.Sprintf("MDBList list is incomplete: list exceeds %d items", maxItems)}
			}
			seen[key] = struct{}{}
			out = append(out, r)
			addedOnPage++
		}
		if api && headers.Get("X-Has-More") == "false" || (headers.Get("X-Has-More") != "true" && len(items) < pageSize) {
			break
		}
		if page > 1 && addedOnPage == 0 {
			return out, &partialListError{msg: fmt.Sprintf("MDBList list is incomplete: page %d repeated prior items without advancing offset", page)}
		}
		if page >= maxPages {
			return out, &partialListError{msg: fmt.Sprintf("MDBList list is incomplete: exceeded %d pages without reaching end", maxPages)}
		}
		offset += len(items)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// StevenLu

// stevenLuLists are the published popular-movie feeds: the plain list and
// the variants filtered by critic or audience score.
var stevenLuLists = map[string]bool{
	"movies": true, "movies-imdb-min7": true, "movies-imdb-min8": true,
	"movies-metacritic-min50": true, "movies-metacritic-min60": true,
	"movies-metacritic-min70": true, "movies-metacritic-min80": true,
	"movies-rottentomatoes-min70": true, "movies-rottentomatoes-min80": true,
}

func stevenLuList(list string) (string, error) {
	if list == "" {
		return "movies", nil
	}
	if !stevenLuLists[list] {
		return "", fmt.Errorf("unknown StevenLu list %q", list)
	}
	return list, nil
}

func (s *Service) fetchStevenLu(ctx context.Context, list string) ([]extRef, error) {
	list, err := stevenLuList(list)
	if err != nil {
		return nil, err
	}
	body, _, err := s.web.get(ctx, s.bases.StevenLu+"/"+list+".json", map[string]string{"Accept": "application/json"})
	if err != nil {
		return nil, fmt.Errorf("stevenlu: %w", err)
	}
	var items []struct {
		Title  string      `json:"title"`
		TMDBID json.Number `json:"tmdb_id"`
		IMDB   string      `json:"imdb_id"`
	}
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("stevenlu: unexpected response: %w", err)
	}
	out := make([]extRef, 0, len(items))
	for _, it := range items {
		r := extRef{IMDB: it.IMDB, Title: it.Title, Type: "movie"}
		if n, err := it.TMDBID.Int64(); err == nil && n > 0 {
			r.TMDB = n
		}
		out = append(out, r)
	}
	return out, nil
}
