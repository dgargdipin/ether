// Package migrate performs read-only PMS discovery and reviewed, idempotent local imports.
package migrate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/watchlist"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

func init() {
	store.Register("migrate", 1, `CREATE TABLE migrate_plans(id TEXT PRIMARY KEY, document TEXT NOT NULL, created INTEGER NOT NULL, imported INTEGER NOT NULL DEFAULT 0); CREATE TABLE migrate_objects(source TEXT NOT NULL, viewer INTEGER NOT NULL, kind TEXT NOT NULL, external TEXT NOT NULL, local_id INTEGER NOT NULL, PRIMARY KEY(source,viewer,kind,external)); CREATE TABLE migrate_watchlist(viewer INTEGER NOT NULL,key INTEGER NOT NULL,PRIMARY KEY(viewer,key));`)
	// v2: plan retention finds old plans by age.
	store.Register("migrate", 2, `CREATE INDEX migrate_plans_created ON migrate_plans(created);`)
}

// PlanRetention is how long a previewed plan stays importable. The owner
// imports from the preview they just ran (the UI keeps a preview job for
// 30 minutes); a day-old scan is stale. An imported plan's effects are
// already applied and migrate_objects keeps list re-imports idempotent.
const PlanRetention = 24 * time.Hour

// Prune deletes plans older than PlanRetention, imported or not.
func (s *Service) Prune(ctx context.Context) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	return store.PruneBatched(ctx, s.db,
		`DELETE FROM migrate_plans WHERE id IN (SELECT id FROM migrate_plans WHERE created<? ORDER BY created LIMIT ?)`,
		time.Now().Add(-PlanRetention).Unix())
}

type Service struct {
	db      *sql.DB
	catalog core.Catalog
	client  *http.Client
	state   *state.State
	users   interface {
		User(context.Context, int64) (*core.User, error)
	}
	logger *slog.Logger
	jobsMu sync.Mutex
	jobs   map[string]*previewJob
}

type Options struct {
	State *state.State
	Users interface {
		User(context.Context, int64) (*core.User, error)
	}
	Logger *slog.Logger
}

func (s *Service) viewer(ctx context.Context, id int64) (*core.User, error) {
	if s.users != nil {
		return s.users.User(ctx, id)
	}
	return auth.StoredIdentity(ctx, s.db, id)
}

func New(db *sql.DB, catalog core.Catalog, opts ...Options) *Service {
	o := Options{}
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.State == nil {
		o.State = state.New(db, state.Options{})
	}
	return &Service{db: db, catalog: catalog, state: o.State, users: o.Users, logger: o.Logger, client: &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}
}

type Viewer struct {
	LocalUserID     int64  `json:"localUserId"`
	PlexID          int64  `json:"plexId"`
	Name            string `json:"name"`
	Token           string `json:"token,omitempty"`
	SourceAccountID int64  `json:"sourceAccountId,omitempty"`
}
type Request struct {
	URL         string   `json:"url"`
	Token       string   `json:"token"`
	Viewers     []Viewer `json:"viewers"`
	HistoryOnly bool     `json:"historyOnly,omitempty"`
}
type Item struct {
	External  string         `json:"external"`
	Key       core.RatingKey `json:"key"`
	Title     string         `json:"title"`
	Viewer    int64          `json:"viewer"`
	Views     int            `json:"views"`
	Offset    int64          `json:"offsetMs"`
	Duration  int64          `json:"durationMs"`
	Rating    float64        `json:"rating"`
	ViewedAt  int64          `json:"viewedAt"`
	WatchedAt *time.Time     `json:"watchedAt,omitempty"`
	RatedAt   *time.Time     `json:"ratedAt,omitempty"`
	HasRating bool           `json:"hasRating,omitempty"`
	Watchlist bool           `json:"watchlist,omitempty"`
}
type List struct {
	External  string           `json:"external"`
	Name      string           `json:"name"`
	Kind      string           `json:"kind"`
	Viewer    int64            `json:"viewer"`
	Keys      []core.RatingKey `json:"keys"`
	Unmatched int              `json:"unmatched,omitempty"`
	Clear     bool             `json:"clear,omitempty"`
}
type Plan struct {
	ID       string   `json:"id"`
	Source   string   `json:"source"`
	Items    []Item   `json:"items"`
	History  []Item   `json:"history"`
	Lists    []List   `json:"lists"`
	Viewers  []Viewer `json:"viewers"`
	Warnings []string `json:"warnings"`
	Imported bool     `json:"imported"`
}
type media struct {
	XMLName   xml.Name
	PathKey   string `xml:"key,attr"`
	Key       string `xml:"ratingKey,attr"`
	Type      string `xml:"type,attr"`
	Title     string `xml:"title,attr"`
	OrigTitle string `xml:"originalTitle,attr"`
	Year      int    `xml:"year,attr"`
	AirDate   string `xml:"originallyAvailableAt,attr"`
	GUID      string `xml:"guid,attr"`
	GUIDs     []struct {
		ID string `xml:"id,attr"`
	} `xml:"Guid"`
	Views                         int     `xml:"viewCount,attr"`
	Offset                        int64   `xml:"viewOffset,attr"`
	Duration                      int64   `xml:"duration,attr"`
	Rating                        float64 `xml:"userRating,attr"`
	ViewedAt                      int64   `xml:"lastViewedAt,attr"`
	HistoryAt                     int64   `xml:"viewedAt,attr"`
	AccountID                     int64   `xml:"accountID,attr"`
	Grandparent                   string  `xml:"grandparentRatingKey,attr"`
	GrandparentKey                string  `xml:"grandparentKey,attr"`
	GrandparentTitle              string  `xml:"grandparentTitle,attr"`
	ParentKey                     string  `xml:"parentKey,attr"`
	Season                        int     `xml:"-"`
	Episode                       int     `xml:"-"`
	seasonPresent, episodePresent bool
}

// PMS can omit either index. Keep explicit zeroes, including season-zero specials.
func (m *media) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	type Fields media
	row := struct {
		*Fields
		Season  *int `xml:"parentIndex,attr"`
		Episode *int `xml:"index,attr"`
	}{Fields: (*Fields)(m)}
	if err := d.DecodeElement(&row, &start); err != nil {
		return err
	}
	m.XMLName = start.Name
	if row.Season != nil {
		m.Season, m.seasonPresent = *row.Season, true
	}
	if row.Episode != nil {
		m.Episode, m.episodePresent = *row.Episode, true
	}
	return nil
}

func (m media) hasSeason() bool  { return m.seasonPresent || m.Season != 0 }
func (m media) hasEpisode() bool { return m.episodePresent || m.Episode != 0 }

func (m media) hasEpisodeCoordinates() bool {
	return m.hasSeason() && m.hasEpisode() && episodeKeyFits(m.Season, m.Episode)
}

func (m media) episodeCoordinates(guidSeason, guidEpisode int) (int, int) {
	if m.hasEpisodeCoordinates() {
		return m.Season, m.Episode
	}
	return guidSeason, guidEpisode
}

type container struct {
	XMLName  xml.Name `xml:"MediaContainer"`
	Accounts []struct {
		ID   int64  `xml:"id,attr"`
		Name string `xml:"name,attr"`
	} `xml:"Account"`
	Machine string  `xml:"machineIdentifier,attr"`
	Total   *int    `xml:"totalSize,attr"`
	Offset  *int    `xml:"offset,attr"`
	Size    int     `xml:"size,attr"`
	Items   []media `xml:",any"`
}

func (c *container) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	type wire container
	if err := d.DecodeElement((*wire)(c), &start); err != nil {
		return err
	}
	items := c.Items[:0]
	for _, item := range c.Items {
		switch item.XMLName.Local {
		case "Directory":
			if item.Key == "" {
				item.Key = item.PathKey
			}
		case "Video", "Metadata", "Playlist", "Track", "Photo", "PhotoAlbum":
		default:
			continue
		}
		items = append(items, item)
	}
	c.Items = items
	return nil
}

func (m media) isMetadata() bool {
	switch m.XMLName.Local {
	case "Directory", "Video", "Metadata":
		return true
	default:
		return false
	}
}

func (m media) effectiveYear() int {
	if m.Year >= 1900 && m.Year <= 2099 {
		return m.Year
	}
	if y := parseLeadingYear(m.AirDate); y > 0 {
		return y
	}
	if _, y := splitTitleYear(m.Title); y > 0 {
		return y
	}
	return 0
}

func (m media) grandparentID() string {
	if m.Grandparent != "" {
		return m.Grandparent
	}
	if m.GrandparentKey != "" {
		s := strings.TrimPrefix(m.GrandparentKey, "/library/metadata/")
		s = strings.TrimSuffix(s, "/children")
		if s != "" && !strings.Contains(s, "/") {
			return s
		}
	}
	return ""
}

func parseLeadingYear(s string) int {
	s = strings.TrimSpace(s)
	if len(s) < 4 {
		return 0
	}
	y, err := strconv.Atoi(s[:4])
	if err != nil || y < 1900 || y > 2099 {
		return 0
	}
	return y
}

func episodeKeyFits(season, episode int) bool {
	return season >= 0 && season < 1000 && episode >= 0 && episode < 10_000
}

// pmsEpisodeKey derives an episode only from a TMDB show identity.
func pmsEpisodeKey(show core.RatingKey, season, episode int) core.RatingKey {
	if show.Kind() != core.KindShow || show.TMDB() <= 0 || show.TMDB() >= pmsTMDBIDLimit ||
		!episodeKeyFits(season, episode) {
		return 0
	}
	return core.EpisodeKey(show.TMDB(), season, episode)
}

// Episode packing reserves eight decimal digits for a TMDB show ID. Apply
// the same TMDB ID bound to every identifier received from PMS.
const pmsTMDBIDLimit = 100_000_000

func (s *Service) get(ctx context.Context, base, token, path string) (container, error) {
	load := func() (container, error) { return s.getOnce(ctx, base, token, path) }
	if m := memoFrom(ctx); m != nil {
		// The key stays in memory only. It is never logged.
		return m.httpGet(token+"\n"+path, load)
	}
	return load()
}

func pmsErr(err error, fallback string) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return errors.New(fallback)
}

func (s *Service) getOnce(ctx context.Context, base, token, path string) (container, error) {
	var c container
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if e != nil {
		return c, e
	}
	req.Header.Set("X-Plex-Token", token)
	req.Header.Set("Accept", "application/xml")
	// PMS accepts these pagination controls as headers. Some versions silently
	// ignore the identically named query parameters and return the whole library.
	for _, name := range []string{"X-Plex-Container-Start", "X-Plex-Container-Size"} {
		if value := req.URL.Query().Get(name); value != "" {
			req.Header.Set(name, value)
		}
	}
	resp, e := s.client.Do(req)
	if e != nil {
		return c, pmsErr(e, "PMS connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return c, fmt.Errorf("PMS returned HTTP %d", resp.StatusCode)
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, 32<<20+1))
	if e != nil {
		return c, pmsErr(e, "PMS response read failed")
	}
	if len(b) > 32<<20 {
		return c, errors.New("PMS response too large")
	}
	if err := xml.Unmarshal(b, &c); err != nil {
		return c, errors.New("Plex returned an unreadable response")
	}
	return c, nil
}

func (s *Service) mapMedia(ctx context.Context, m media) (core.RatingKey, error) {
	if k, err := s.mapMediaGUIDs(ctx, m); err == nil && k != 0 {
		return k, nil
	} else if errors.Is(err, context.Canceled) {
		return 0, err
	}
	return s.mapMediaSearch(ctx, m)
}

func (s *Service) mapMediaGUIDs(ctx context.Context, m media) (core.RatingKey, error) {
	guids := []string{m.GUID}
	for _, g := range m.GUIDs {
		guids = append(guids, g.ID)
	}
	// Prefer TMDB identifiers over IMDb/TVDB regardless of XML attribute order.
	for _, prefix := range []string{"tmdb://", "com.plexapp.agents.themoviedb://", "imdb://", "com.plexapp.agents.imdb://", "tvdb://", "com.plexapp.agents.thetvdb://"} {
		for _, g := range guids {
			if !strings.HasPrefix(g, prefix) {
				continue
			}
			id := strings.Split(strings.TrimPrefix(g, prefix), "?")[0]
			if strings.Contains(prefix, "tmdb") || strings.Contains(prefix, "themoviedb") {
				if m.Type == "episode" && strings.Count(id, "/") >= 2 {
					parts := strings.Split(id, "/")
					showID, e1 := strconv.ParseInt(parts[0], 10, 64)
					sNum, e2 := strconv.Atoi(parts[1])
					eNum, e3 := strconv.Atoi(parts[2])
					if e1 == nil && showID > 0 && showID < pmsTMDBIDLimit && e2 == nil && e3 == nil {
						season, ep := m.episodeCoordinates(sNum, eNum)
						if episodeKeyFits(season, ep) {
							showKey := core.ShowKey(showID)
							if s.catalog != nil {
								if ce := s.checkPMSTMDBTitle(ctx, showKey, core.TypeShow); ce != nil {
									if errors.Is(ce, context.Canceled) {
										return 0, ce
									}
									continue
								}
							}
							return pmsEpisodeKey(showKey, season, ep), nil
						}
					}
					continue
				}
				n, e := strconv.ParseInt(id, 10, 64)
				if e != nil || n <= 0 || n >= pmsTMDBIDLimit {
					continue
				}
				var k core.RatingKey
				if m.Type == "movie" {
					k = core.MovieKey(n)
				} else if m.Type == "show" {
					k = core.ShowKey(n)
				}
				if k != 0 {
					if s.catalog != nil {
						if e = s.checkPMSTMDBTitle(ctx, k, core.MediaType(m.Type)); e != nil {
							if errors.Is(e, context.Canceled) {
								return 0, e
							}
							continue
						}
					}
					return k, nil
				}
			} else if s.catalog != nil {
				source := "imdb"
				if strings.Contains(prefix, "tvdb") {
					source = "tvdb"
				}
				if m.Type == "episode" && source == "tvdb" && strings.Count(id, "/") >= 2 {
					parts := strings.Split(id, "/")
					sNum, e1 := strconv.Atoi(parts[1])
					eNum, e2 := strconv.Atoi(parts[2])
					if e1 == nil && e2 == nil {
						season, ep := m.episodeCoordinates(sNum, eNum)
						if episodeKeyFits(season, ep) {
							t, e := s.externalTitleForType(ctx, "tvdb", parts[0], "show")
							if errors.Is(e, context.Canceled) {
								return 0, e
							}
							if e == nil && t != nil && t.Type == core.TypeShow {
								if key := pmsEpisodeKey(t.Key, season, ep); key != 0 {
									return key, nil
								}
							}
						}
					}
					continue
				}
				t, e := s.externalTitleForType(ctx, source, id, m.Type)
				if errors.Is(e, context.Canceled) {
					return 0, e
				}
				if e == nil && t != nil && string(t.Type) == m.Type {
					return t.Key, nil
				}
			}
		}
	}
	return 0, core.ErrNotFound
}

func (s *Service) checkPMSTMDBTitle(ctx context.Context, key core.RatingKey, typ core.MediaType) error {
	title, err := s.catalogGet(ctx, key)
	if err != nil {
		return err
	}
	if title == nil || title.Key != key || title.Type != typ || (title.IDs.TMDB != 0 && title.IDs.TMDB != key.TMDB()) {
		return core.ErrNotFound
	}
	return nil
}

func (s *Service) mapMediaSearch(ctx context.Context, m media) (core.RatingKey, error) {
	if s.catalog == nil || m.Title == "" {
		return 0, core.ErrNotFound
	}
	year := m.effectiveYear()
	switch m.Type {
	case "movie":
		if year > 0 {
			if t, e := s.searchTitle(ctx, "movie", m.Title, year, tolerantTitleYear); e == nil && t != nil && t.Key != 0 {
				return t.Key, nil
			} else if errors.Is(e, context.Canceled) || errors.Is(e, errAmbiguousTitle) {
				return 0, e
			}
			if m.OrigTitle != "" && !strings.EqualFold(m.OrigTitle, m.Title) {
				if t, e := s.searchTitle(ctx, "movie", m.OrigTitle, year, tolerantTitleYear); e == nil && t != nil && t.Key != 0 {
					return t.Key, nil
				} else if errors.Is(e, context.Canceled) || errors.Is(e, errAmbiguousTitle) {
					return 0, e
				}
			}
		}
	case "show":
		if year > 0 {
			if t, e := s.searchTitle(ctx, "show", m.Title, year, tolerantTitleYear); e == nil && t != nil && t.Key != 0 {
				return t.Key, nil
			} else if errors.Is(e, context.Canceled) || errors.Is(e, errAmbiguousTitle) {
				return 0, e
			}
			if m.OrigTitle != "" && !strings.EqualFold(m.OrigTitle, m.Title) {
				if t, e := s.searchTitle(ctx, "show", m.OrigTitle, year, tolerantTitleYear); e == nil && t != nil && t.Key != 0 {
					return t.Key, nil
				} else if errors.Is(e, context.Canceled) || errors.Is(e, errAmbiguousTitle) {
					return 0, e
				}
			}
		}
		if t, e := s.searchShow(ctx, m.Title, year, 0); e == nil && t != nil && t.Key != 0 {
			return t.Key, nil
		} else if errors.Is(e, context.Canceled) || errors.Is(e, errAmbiguousTitle) {
			return 0, e
		}
		if m.OrigTitle != "" && !strings.EqualFold(m.OrigTitle, m.Title) {
			if t, e := s.searchShow(ctx, m.OrigTitle, year, 0); e == nil && t != nil && t.Key != 0 {
				return t.Key, nil
			} else if errors.Is(e, context.Canceled) || errors.Is(e, errAmbiguousTitle) {
				return 0, e
			}
		}
	}
	return 0, core.ErrNotFound
}

func (s *Service) pages(ctx context.Context, base, token, path string) ([]media, error) {
	const pageSize = 500
	const itemLimit = 1000000
	out := []media{}
	total := -1
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	for len(out) < itemLimit {
		start := len(out)
		c, err := s.get(ctx, base, token, path+sep+"includeGuids=1&X-Plex-Container-Start="+strconv.Itoa(start)+"&X-Plex-Container-Size="+strconv.Itoa(pageSize))
		if err != nil {
			return nil, err
		}
		if c.Offset != nil && *c.Offset != start {
			return nil, errors.New("Plex returned items out of order")
		}
		if c.Total != nil {
			if *c.Total < 0 || (total >= 0 && *c.Total != total) {
				return nil, errors.New("Plex changed the reported number of items")
			}
			total = *c.Total
		}
		n := len(c.Items)
		end := start + n
		if end > itemLimit {
			break
		}
		if (total >= 0 && (end > total || (n == 0 && end < total))) || (n == 0 && c.Size > 0) {
			return nil, errors.New("Plex returned an incomplete list of items")
		}
		out = append(out, c.Items...)
		addProgress(ctx, func(pr *PreviewProgress) { pr.Pages++ })
		if end == total || (total < 0 && n < pageSize) {
			return out, nil
		}
	}
	return nil, errors.New("Plex returned too many items")
}
func (s *Service) Preview(ctx context.Context, q Request) (Plan, error) {
	ctx = withPreviewState(ctx)
	addProgress(ctx, func(pr *PreviewProgress) { pr.Phase = "connecting" })
	p := Plan{Items: []Item{}, Lists: []List{}, Warnings: []string{}, Viewers: []Viewer{}}
	if e := validatePreviewRequest(q); e != nil {
		return p, e
	}
	u, _ := url.Parse(q.URL)
	base := strings.TrimRight(u.String(), "/")
	ident, e := s.get(ctx, base, q.Token, "/identity")
	if e != nil {
		return p, e
	}
	if ident.Machine == "" {
		return p, errors.New("PMS identity missing machine identifier")
	}
	p.Source = ident.Machine
	sections, e := s.get(ctx, base, q.Token, "/library/sections")
	if e != nil {
		return p, e
	}
	for _, v := range q.Viewers {
		if v.LocalUserID <= 0 {
			return p, errors.New("viewer localUserId required")
		}
		if _, err := s.viewer(ctx, v.LocalUserID); err != nil {
			return p, errors.New("viewer does not exist locally; sync Plex sharing first")
		}
		token := v.Token
		if token == "" {
			if len(q.Viewers) > 1 {
				return p, errors.New("each viewer needs their own PMS access token")
			}
			token = q.Token
		}
		v.Token = ""
		// Account discovery requires the owner token. Use it for explicitly
		// account-scoped detailed history too; PMS permissions vary by version.
		// Personal library state must still use the selected viewer's token.
		accountID, accountErr := s.sourceAccount(ctx, base, q.Token, v)
		if accountErr != nil && q.HistoryOnly {
			return p, accountErr
		}
		v.SourceAccountID = accountID
		p.Viewers = append(p.Viewers, v)
		keyMap := map[string]core.RatingKey{}
		mapper := sourceMapper{service: s, base: base, token: token, keys: keyMap, parents: map[string]core.RatingKey{}}
		itemIdxByKey := map[core.RatingKey]int{}
		addProgress(ctx, func(pr *PreviewProgress) { pr.Phase = "library" })
		for _, section := range sections.Items {
			if section.XMLName.Local != "Directory" || (section.Type != "movie" && section.Type != "show") {
				continue
			}
			typ := "1"
			if section.Type == "show" {
				typ = "4"
			}
			sectionPath := "/library/sections/" + url.PathEscape(section.Key) + "/all?type=" + typ
			if q.HistoryOnly {
				sectionPath += "&unwatched=0"
			}
			ms, e := s.pages(ctx, base, token, sectionPath)
			if e != nil {
				return p, e
			}
			mapper.indexLibrary(ms)
			mapped := make([]mappedRow, len(ms))
			if e = s.eachMedia(ctx, ms, func(i int, m media) {
				addProgress(ctx, func(pr *PreviewProgress) { pr.Scanned++ })
				if q.HistoryOnly && m.Views == 0 {
					return
				}
				if m.Views == 0 && m.Offset == 0 && m.Rating == 0 {
					return
				}
				k, me := mapper.resolve(ctx, m, false)
				if me != nil {
					if errors.Is(me, context.Canceled) {
						return
					}
					mapped[i].warn = "Unmatched: " + m.Title
					addProgress(ctx, func(pr *PreviewProgress) { pr.Unmatched++ })
					return
				}
				addProgress(ctx, func(pr *PreviewProgress) { pr.Matched++ })
				mapped[i].keep = true
				mapped[i].item = Item{External: m.Key, Key: k, Title: m.Title, Viewer: v.LocalUserID, Views: m.Views, Offset: m.Offset, Duration: m.Duration, Rating: m.Rating, ViewedAt: m.ViewedAt}
			}); e != nil {
				return p, e
			}
			for _, row := range mapped {
				if row.warn != "" {
					p.Warnings = append(p.Warnings, row.warn)
				}
				if row.keep {
					itemIdxByKey[row.item.Key] = len(p.Items)
					p.Items = append(p.Items, row.item)
				}
			}
			s.logProgress(ctx, "plex preview progress")
			if q.HistoryOnly {
				continue
			}
			cs, ce := s.pages(ctx, base, token, "/library/sections/"+url.PathEscape(section.Key)+"/collections")
			if ce != nil {
				p.Warnings = append(p.Warnings, "Collections unavailable for section "+section.Title)
			} else {
				for _, c := range cs {
					if err := s.previewList(ctx, &p, &mapper, c, "collection", v.LocalUserID); err != nil {
						return p, err
					}
				}
			}
		}
		var history []media
		he := accountErr
		if he == nil {
			addProgress(ctx, func(pr *PreviewProgress) { pr.Phase = "history" })
			history, he = s.pages(ctx, base, q.Token, "/status/sessions/history/all?sort=viewedAt:asc&accountID="+strconv.FormatInt(accountID, 10))
		}
		if he != nil {
			p.Warnings = append(p.Warnings, "Detailed watch history unavailable for "+v.Name+"; last-viewed summaries will be imported")
		} else {
			mapper.indexHistory(history, accountID)
			mapped := make([]mappedRow, len(history))
			if e = s.eachMedia(ctx, history, func(i int, h media) {
				addProgress(ctx, func(pr *PreviewProgress) { pr.Scanned++ })
				// Defend against a server ignoring the account filter.
				if h.AccountID != accountID {
					return
				}
				k := mapper.cached(h.Key)
				var me error
				if k == 0 {
					k, me = mapper.resolve(ctx, h, false)
				}
				if errors.Is(me, context.Canceled) {
					return
				}
				at := h.HistoryAt
				if at == 0 {
					at = h.ViewedAt
				}
				if k == 0 {
					mapped[i].warn = "Unmatched history: " + h.Title
					addProgress(ctx, func(pr *PreviewProgress) { pr.Unmatched++ })
				}
				if k != 0 && at > 0 {
					mapped[i].keep = true
					mapped[i].item = Item{Key: k, Viewer: v.LocalUserID, ViewedAt: at, Views: 1, Title: h.Title}
					addProgress(ctx, func(pr *PreviewProgress) { pr.Matched++ })
				}
			}); e != nil {
				return p, e
			}
			for _, row := range mapped {
				if row.warn != "" {
					p.Warnings = append(p.Warnings, row.warn)
				}
				if row.keep {
					p.History = append(p.History, row.item)
					if idx, ok := itemIdxByKey[row.item.Key]; !ok {
						itemIdxByKey[row.item.Key] = len(p.Items)
						p.Items = append(p.Items, row.item)
					} else {
						if p.Items[idx].External == "" {
							p.Items[idx].Views++
						}
						if row.item.ViewedAt > p.Items[idx].ViewedAt {
							p.Items[idx].ViewedAt = row.item.ViewedAt
						}
					}
				}
			}
			s.logProgress(ctx, "plex preview progress")
		}
		if q.HistoryOnly {
			continue
		}
		pls, pe := s.pages(ctx, base, token, "/playlists")
		if pe != nil {
			p.Warnings = append(p.Warnings, "Playlists unavailable for "+v.Name)
		} else {
			for _, pl := range pls {
				if err := s.previewList(ctx, &p, &mapper, pl, "playlist", v.LocalUserID); err != nil {
					return p, err
				}
			}
		}
	}
	p.Warnings = append(p.Warnings, "PMS exposes state only for supplied viewer access tokens. Existing Ether users are mapped; sharing must be granted through plex.tv.")
	addProgress(ctx, func(pr *PreviewProgress) { pr.Phase = "saving" })
	return s.savePlan(ctx, p)
}

const listMappingQuery = `SELECT local_id FROM migrate_objects WHERE source=? AND viewer=? AND kind=? AND external=?`

func (s *Service) previewList(ctx context.Context, p *Plan, mapper *sourceMapper, m media, kind string, viewer int64) error {
	list, err := s.readList(ctx, mapper, m, kind, viewer)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		label := "Playlist unavailable: "
		if kind == "collection" {
			label = "Collection unavailable: "
		}
		p.Warnings = append(p.Warnings, label+m.Title)
		return nil
	}
	if len(list.Keys) == 0 && list.Unmatched == 0 {
		var id int64
		err := s.db.QueryRowContext(ctx, listMappingQuery, p.Source, viewer, kind, m.Key).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // A new empty list has nothing to import.
		}
		if err != nil {
			return err
		}
		list.Clear = true
	}
	p.Lists = append(p.Lists, list)
	return nil
}

func (s *Service) readList(ctx context.Context, mapper *sourceMapper, m media, kind string, viewer int64) (List, error) {
	path := "/library/collections/" + url.PathEscape(m.Key) + "/children"
	if kind == "playlist" {
		path = "/playlists/" + url.PathEscape(m.Key) + "/items"
	}
	items, e := s.pages(ctx, mapper.base, mapper.token, path)
	l := List{External: m.Key, Name: m.Title, Kind: kind, Viewer: viewer, Keys: []core.RatingKey{}}
	if e != nil {
		return l, e
	}
	for _, item := range items {
		k := mapper.cached(item.Key)
		var err error
		if k == 0 {
			k, err = mapper.resolve(ctx, item, false)
			if ctx.Err() != nil {
				return l, ctx.Err()
			}
		}
		if err != nil || k == 0 {
			l.Unmatched++
			continue
		}
		l.Keys = append(l.Keys, k)
	}
	return l, nil
}
func (s *Service) savePlan(ctx context.Context, p Plan) (Plan, error) {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return p, e
	}
	p.ID = hex.EncodeToString(b)
	doc, e := json.Marshal(p)
	if e != nil {
		return p, e
	}
	_, e = s.db.ExecContext(ctx, `INSERT INTO migrate_plans(id,document,created) VALUES(?,?,?)`, p.ID, string(doc), time.Now().Unix())
	return p, e
}
func (s *Service) Import(ctx context.Context, id string) (Plan, error) {
	var p Plan
	var document string
	var imported bool
	if err := s.db.QueryRowContext(ctx, `SELECT document,imported FROM migrate_plans WHERE id=?`, id).Scan(&document, &imported); err != nil {
		return p, err
	}
	if err := json.Unmarshal([]byte(document), &p); err != nil {
		return p, err
	}
	if imported {
		p.Imported = true
		return p, nil
	}
	// Resolve snapshots before taking the write transaction: Catalog.Get may
	// use the same database connection or fetch remote metadata.
	titles, err := s.watchlistTitles(ctx, p.Items, strings.HasPrefix(p.Source, "csv:") && strings.HasSuffix(p.Source, ":watchlist"))
	if err != nil {
		return p, err
	}
	err = s.state.ImportTransaction(ctx, func(tx *sql.Tx) (state.ImportBatch, error) {
		var batch state.ImportBatch
		// A State's write mutex belongs to one node. Serialize the import
		// transaction in the shared database too: both the plan's imported
		// flag and source-to-list mappings use read-then-write decisions.
		if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "migrate:import"); err != nil {
			return batch, err
		}
		var doc string
		var imported bool
		if err := tx.QueryRowContext(ctx, `SELECT document,imported FROM migrate_plans WHERE id=?`, id).Scan(&doc, &imported); err != nil {
			return batch, err
		}
		if err := json.Unmarshal([]byte(doc), &p); err != nil {
			return batch, err
		}
		if imported {
			p.Imported = true
			return batch, nil
		}
		watchlistOnly := strings.HasPrefix(p.Source, "csv:") && strings.HasSuffix(p.Source, ":watchlist")
		ratingsOnly := strings.HasPrefix(p.Source, "csv:") && strings.HasSuffix(p.Source, ":ratings")
		csvHistory := strings.HasPrefix(p.Source, "csv:") && strings.HasSuffix(p.Source, ":history")
		for _, it := range p.Items {
			if watchlistOnly || it.Watchlist {
				if err := watchlist.ImportTitleTx(ctx, tx, it.Viewer, titles[it.Key], time.Now().Unix()); err != nil {
					return batch, err
				}
			}
			if !watchlistOnly {
				r := stateImportRecord(it)
				switch {
				case csvHistory:
					if !r.ViewedAt.IsZero() {
						batch.History = append(batch.History, r)
					}
					if r.HasRating || r.Rating > 0 {
						r.RatingsOnly = true
						batch.Records = append(batch.Records, r)
					}
				case !ratingsOnly || r.HasRating || r.Rating > 0:
					r.RatingsOnly = ratingsOnly
					batch.Records = append(batch.Records, r)
				}
			}
		}
		for _, it := range p.History {
			batch.History = append(batch.History, stateImportRecord(it))
		}
		for _, l := range p.Lists {
			if err := importList(ctx, tx, p.Source, l, time.Now()); err != nil {
				return batch, err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE migrate_plans SET imported=1 WHERE id=?`, id)
		return batch, err
	})
	p.Imported = err == nil
	return p, err
}

func stateImportRecord(it Item) state.ImportRecord {
	r := state.ImportRecord{UserID: it.Viewer, Key: it.Key, Views: it.Views, Offset: time.Duration(it.Offset) * time.Millisecond, Duration: time.Duration(it.Duration) * time.Millisecond, Rating: it.Rating, HasRating: it.HasRating}
	if it.RatedAt != nil {
		r.RatedAt = *it.RatedAt
	}
	if it.WatchedAt != nil {
		r.ViewedAt = *it.WatchedAt
	} else if it.ViewedAt != 0 {
		r.ViewedAt = time.Unix(it.ViewedAt, 0)
	}
	return r
}

func importList(ctx context.Context, tx *sql.Tx, source string, l List, now time.Time) error {
	if l.Kind != "playlist" && l.Kind != "collection" {
		return errors.New("invalid imported list kind")
	}
	if l.Unmatched > 0 || (len(l.Keys) == 0 && !l.Clear) {
		return nil
	}
	var id int64
	err := tx.QueryRowContext(ctx, listMappingQuery, source, l.Viewer, l.Kind, l.External).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if id == 0 && l.Clear {
		return nil
	}
	switch l.Kind {
	case "playlist":
		id, err = state.ImportPlaylistTx(ctx, tx, id, l.Viewer, l.Name, l.Keys, now)
	case "collection":
		id, err = collections.ImportTitlesTx(ctx, tx, id, l.Viewer, l.Name, l.Keys, now)
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO migrate_objects(source,viewer,kind,external,local_id) VALUES(?,?,?,?,?) ON CONFLICT(source,viewer,kind,external) DO UPDATE SET local_id=excluded.local_id`, source, l.Viewer, l.Kind, l.External, id)
	return err
}
func fingerprint(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
