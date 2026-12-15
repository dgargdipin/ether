package silo

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type catalogRule struct {
	Field string          `json:"field"`
	Op    string          `json:"op"`
	Value json.RawMessage `json:"value"`
}

type catalogRuleGroup struct {
	Match string        `json:"match"`
	Rules []catalogRule `json:"rules"`
}

// Both published clients' encoders and the upstream OpenAPI use the same
// fields for the body and query forms. Keep the artwork query parameters.
func catalogBody(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	var body map[string]json.RawMessage
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	if err := dec.Decode(&body); err != nil || body == nil || dec.Decode(new(any)) != io.EOF {
		validationFailure(w, "body", "invalid", "Expected one catalog query object.")
		return nil, false
	}
	q := r.URL.Query()
	for name, value := range body {
		switch name {
		case "source", "scope", "library_id", "collection_id", "person_id", "section_id", "q", "name_prefix", "match", "type", "sort", "order", "group", "cursor":
			var s string
			if json.Unmarshal(value, &s) != nil {
				validationFailure(w, "body."+name, "invalid", "Expected a string.")
				return nil, false
			}
			q.Set(name, s)
		case "groups", "limit", "seek", "query_limit", "skip_total":
			q.Set(name, string(value))
		default:
			validationFailure(w, "body."+name, "invalid", "Unknown catalog query field.")
			return nil, false
		}
	}
	return q, true
}

func (i *instance) queryCatalog(w http.ResponseWriter, r *http.Request) {
	if q, ok := catalogBody(w, r); ok {
		r.URL.RawQuery = q.Encode()
		i.catalog(w, r)
	}
}

func catalogValidation(w http.ResponseWriter, r *http.Request, field, detail string) {
	prefix := "query."
	if r.Method == http.MethodPost {
		prefix = "body."
	}
	validationFailure(w, prefix+field, "invalid", detail)
}

func catalogMediaType(media string) string {
	if media == "show" {
		return "series"
	}
	return media
}

func catalogQueryOptions(q url.Values, viewer int64) (frontend.ItemQuery, error) {
	var query frontend.ItemQuery
	query.Filter.NameStartsWith = q.Get("name_prefix")
	query.Filter.Genres = q["genre"]
	query.Filter.ContentRatings = q["content_rating"]
	for field, target := range map[string]*int{"year_min": &query.Filter.YearFrom, "year_max": &query.Filter.YearTo} {
		if q.Has(field) {
			v, err := catalogInt(q, field, 0, 9999)
			if err != nil {
				return query, err
			}
			*target = v
		}
	}
	switch catalogMediaType(q.Get("type")) {
	case "":
	case "video", "video_with_episodes":
		query.Types = []frontend.MediaType{frontend.TypeMovie, frontend.TypeShow}
		query.CatalogueOnly = true
	case "movie":
		query.Types = []frontend.MediaType{frontend.TypeMovie}
	case "series":
		query.Types = []frontend.MediaType{frontend.TypeShow}
	case "episode":
		query.Types, query.Recursive = []frontend.MediaType{frontend.TypeEpisode}, true
	case "audiobook", "ebook", "manga":
		query.UnservedTypes = []string{q.Get("type")}
	default:
		return query, errors.New("unknown catalog media type")
	}
	sort := q.Get("sort")
	desc := strings.HasPrefix(sort, "-")
	switch strings.TrimPrefix(sort, "-") {
	case "":
		if q.Get("source") == "history" {
			query.Sort, desc = frontend.SortPlayed, true
		} else if q.Get("q") == "" {
			query.Sort, desc = frontend.SortAdded, true
		}
	case "relevance":
		if q.Get("q") == "" {
			return query, errors.New("relevance requires search text")
		}
	case "title":
		query.Sort = frontend.SortTitle
	case "year":
		query.Sort = frontend.SortYear
	case "release_date":
		query.Sort = frontend.SortReleased
	case "added_at":
		query.Sort = frontend.SortAdded
	case "rating", "rating_tmdb":
		query.Sort = frontend.SortRating
	case "runtime":
		query.Sort = frontend.SortDuration
	case "date_viewed":
		query.Sort = frontend.SortPlayed
	default:
		return query, errors.New("unsupported catalog sort")
	}
	switch q.Get("order") {
	case "":
	case "asc":
		desc = false
	case "desc":
		desc = true
	default:
		return query, errors.New("unknown catalog sort order")
	}
	query.Desc = desc
	groups, err := parseCatalogGroups(q, viewer)
	if err != nil {
		return query, err
	}
	query.Filter.Group = groups
	return query, nil
}

func catalogInt(q url.Values, field string, lo, hi int) (int, error) {
	if !q.Has(field) {
		return lo, nil
	}
	n, err := strconv.Atoi(q.Get(field))
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%s must be between %d and %d", field, lo, hi)
	}
	return n, nil
}

func catalogOperator(match string) (string, error) {
	switch match {
	case "", "all":
		return "and", nil
	case "any":
		return "or", nil
	}
	return "", errors.New("match must be all or any")
}

func parseCatalogGroups(q url.Values, viewer int64) (*frontend.FilterGroup, error) {
	op, err := catalogOperator(q.Get("match"))
	if err != nil {
		return nil, err
	}
	raw := q.Get("groups")
	if raw == "" {
		return nil, nil
	}
	var groups []catalogRuleGroup
	if json.Unmarshal([]byte(raw), &groups) != nil || groups == nil || len(groups) > 32 {
		return nil, errors.New("expected up to 32 rule groups")
	}
	root := &frontend.FilterGroup{Operator: op}
	rules := 0
	for _, group := range groups {
		op, err := catalogOperator(group.Match)
		if err != nil {
			return nil, err
		}
		parent := frontend.FilterGroup{Operator: op}
		for _, rule := range group.Rules {
			rules++
			if rules > 64 {
				return nil, errors.New("expected at most 64 rules")
			}
			child, err := rule.filter(viewer)
			if err != nil {
				return nil, err
			}
			parent.Children = append(parent.Children, child)
		}
		if len(parent.Children) != 0 {
			root.Children = append(root.Children, parent)
		}
	}
	if len(root.Children) == 0 {
		return nil, nil
	}
	return root, nil
}

func (r catalogRule) filter(viewer int64) (frontend.FilterGroup, error) {
	group := frontend.FilterGroup{UserID: viewer}
	switch r.Field {
	case "watched", "favorited", "in_watchlist", "in_progress":
		var value bool
		switch string(r.Value) {
		case "true", `"true"`:
			value = true
		case "false", `"false"`:
		default:
			return group, fmt.Errorf("%s requires a boolean", r.Field)
		}
		switch r.Op {
		case "is":
		case "is_not":
			value = !value
		default:
			return group, fmt.Errorf("unsupported operator for %s", r.Field)
		}
		switch r.Field {
		case "watched":
			group.Watched = &value
		case "favorited":
			group.Favorite = &value
		case "in_watchlist":
			group.Watchlist = &value
		case "in_progress":
			group.InProgress = &value
		}
		return group, nil
	case "release_date":
		f, err := r.releaseFilter()
		group.Filter = &f
		return group, err
	case "year", "decade", "runtime", "rating_tmdb":
		f, err := r.numberFilter()
		group.Filter = &f
		return group, err
	}

	var values []string
	var single string
	if json.Unmarshal(r.Value, &single) == nil && single != "" {
		values = []string{single}
	} else if json.Unmarshal(r.Value, &values) != nil || len(values) == 0 || len(values) > 32 {
		return group, fmt.Errorf("%s requires a string or a bounded array of strings", r.Field)
	}
	group.Operator = "or"
	if r.Op == "is_not" || r.Op == "not_contains" {
		group.Operator = "and"
	}
	for _, value := range values {
		if strings.TrimSpace(value) == "" || len(value) > 256 {
			return group, fmt.Errorf("invalid %s rule value", r.Field)
		}
		f, err := r.stringFilter(value)
		if err != nil {
			return group, err
		}
		group.Children = append(group.Children, frontend.FilterGroup{Filter: &f})
	}
	if len(group.Children) == 1 {
		return group.Children[0], nil
	}
	return group, nil
}

func (r catalogRule) stringFilter(value string) (frontend.Filter, error) {
	var f frontend.Filter
	switch r.Field + ":" + r.Op {
	case "genre:is", "genre:contains":
		f.Genres = []string{value}
	case "genre:is_not":
		f.ExcludeGenres = []string{value}
	case "country:is":
		f.Countries = []string{value}
	case "country:is_not":
		f.ExcludeCountries = []string{value}
	case "original_language:is":
		f.Languages = []string{value}
	case "content_rating:is":
		f.ContentRatings = []string{value}
	case "content_rating:is_not":
		f.ExcludeContentRatings = []string{value}
	case "type:is":
		switch value {
		case "movie":
			f.Type = frontend.TypeMovie
		case "series", "show":
			f.Type = frontend.TypeShow
		default:
			return f, fmt.Errorf("unsupported grouped media type %s", value)
		}
	case "status:is":
		f.Statuses = []string{value}
	case "actor:is", "actor:is_not", "director:is", "director:is_not", "writer:is", "writer:is_not", "producer:is", "producer:is_not":
		kind := r.Field
		if kind == "actor" {
			kind = "cast"
		}
		f.Credits = []frontend.CreditFilter{{Kind: kind, Names: []string{value}, Exclude: r.Op == "is_not"}}
	case "studio:is", "studio:is_not":
		op := "=="
		if r.Op == "is_not" {
			op = "!=="
		}
		f.StudioFilters = []frontend.StringFilter{{Op: op, Value: value}}
	case "title:is", "title:is_not", "title:contains", "title:not_contains", "title:begins_with", "title:ends_with":
		op := map[string]string{"is": "==", "is_not": "!==", "contains": "=", "not_contains": "!=", "begins_with": "<=", "ends_with": ">="}[r.Op]
		f.TitleFilters = []frontend.StringFilter{{Op: op, Value: value}}
	default:
		return f, fmt.Errorf("unsupported catalog rule %s %s", r.Field, r.Op)
	}
	return f, nil
}

func (r catalogRule) releaseFilter() (frontend.Filter, error) {
	var f frontend.Filter
	var bounds []string
	if r.Op == "between" {
		if json.Unmarshal(r.Value, &bounds) != nil || len(bounds) != 2 {
			return f, errors.New("release_date between requires two dates")
		}
	} else {
		var date string
		if json.Unmarshal(r.Value, &date) != nil {
			return f, errors.New("release_date requires a date")
		}
		bounds = []string{date}
	}
	for i, raw := range bounds {
		stamp, err := time.Parse(time.DateOnly, raw)
		dateOnly := err == nil
		if !dateOnly {
			stamp, err = time.Parse(time.RFC3339, raw)
		}
		if err != nil || stamp.Year() < 1 {
			return f, errors.New("release_date requires a calendar date or timestamp")
		}
		op := ""
		switch r.Op {
		case "gt":
			op = ">>"
		case "lt":
			op = "<<"
		case "between":
			op = ">="
			if i == 1 {
				op = "<="
			}
		default:
			return f, errors.New("unsupported release_date operator")
		}
		f.ReleasedFilters = append(f.ReleasedFilters, frontend.DateFilter{Op: op, Unix: stamp.Unix(), SpanDay: dateOnly})
	}
	return f, nil
}

func (r catalogRule) numberFilter() (frontend.Filter, error) {
	var f frontend.Filter
	var values []json.RawMessage
	if r.Op == "between" {
		if json.Unmarshal(r.Value, &values) != nil || len(values) != 2 {
			return f, errors.New("between requires two bounds")
		}
	} else {
		values = []json.RawMessage{r.Value}
	}
	bounds := make([]float64, len(values))
	for n, raw := range values {
		x, err := strconv.ParseFloat(strings.Trim(string(raw), "\""), 64)
		if err != nil || !(x > 0 && x <= 10000) || (r.Field != "rating_tmdb" && x != float64(int(x))) {
			return f, fmt.Errorf("invalid %s bound", r.Field)
		}
		bounds[n] = x
	}
	lo, hi := 0.0, 0.0
	switch r.Op {
	case "is":
		lo, hi = bounds[0], bounds[0]
	case "is_not":
		if r.Field == "year" {
			f.ExcludeYears = []int{int(bounds[0])}
			return f, nil
		}
		fallthrough
	default:
		return f, fmt.Errorf("unsupported numeric operator %s", r.Op)
	case "between":
		lo, hi = bounds[0], bounds[1]
		if lo > hi {
			return f, errors.New("lower bound exceeds upper bound")
		}
	case "gte", "gt":
		lo = bounds[0]
		if r.Op == "gt" {
			if r.Field == "rating_tmdb" {
				return f, errors.New("exclusive minimum rating is unsupported")
			}
			lo++
		}
	case "lte", "lt":
		hi = bounds[0]
		if r.Op == "lt" && r.Field != "rating_tmdb" {
			if hi <= 1 {
				return f, errors.New("invalid exclusive upper bound")
			}
			hi--
		}
	}
	switch r.Field {
	case "decade":
		if r.Op != "is" || int(lo)%10 != 0 {
			return f, errors.New("decade requires a decade start")
		}
		hi = lo + 9
		fallthrough
	case "year":
		f.YearFrom, f.YearTo = int(lo), int(hi)
	case "runtime":
		f.MinRuntime, f.MaxRuntime = time.Duration(lo)*time.Minute, time.Duration(hi)*time.Minute
	case "rating_tmdb":
		f.MinRating, f.MaxRating, f.MaxRatingExclusive = lo, hi, r.Op == "lt"
	}
	return f, nil
}

const maxCatalogWindowOffset = 10_000_000

type catalogWindow struct {
	Scope  string
	Offset int
	After  frontend.RatingKey
}

func catalogWindowScope(q url.Values, viewer *frontend.Viewer) string {
	options := url.Values{}
	for key, values := range q {
		switch key {
		case "seek", "cursor", "skip_total":
		default:
			options[key] = values
		}
	}
	// Canonicalize GET and POST rule JSON across continuation requests.
	if raw := options.Get("groups"); raw != "" {
		var groups []catalogRuleGroup
		if json.Unmarshal([]byte(raw), &groups) == nil {
			if encoded, err := json.Marshal(groups); err == nil {
				options.Set("groups", string(encoded))
			}
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", viewer.ID, options.Encode())))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

func (c catalogWindow) encode() string {
	data, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeCatalogWindow(raw, scope string) (catalogWindow, bool) {
	var c catalogWindow
	data, err := base64.RawURLEncoding.DecodeString(raw)
	ok := err == nil && len(data) <= 256 && json.Unmarshal(data, &c) == nil && c.Scope == scope && c.Offset >= 0 && c.Offset <= maxCatalogWindowOffset && c.After >= 0
	return c, ok
}
