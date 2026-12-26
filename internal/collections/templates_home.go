package collections

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
)

// Home quality lists are single-kind templates for Home rows. A row hides
// what a viewer has watched and refills from the whole collection, so each
// one holds a deep pool behind its rating and vote floor. Discover-backed
// sources (tmdbDiscover, watchProvider) get the floors and date windows in
// the TMDB query, so the pool fills to its size; chart sources (tmdbList,
// MDBList) are filtered after the fetch and keep what passes.
const (
	// Trending: TMDB's weekly chart (at most 100 titles), floored after the
	// fetch. New releases trend before many have voted, so the floor is low
	// enough to keep this week's big films and drops one-off curiosities.
	homeTrendFilmRating, homeTrendFilmVotes = 6.0, 200
	// Series trend on smaller audiences than films; 100 votes still drops
	// shows almost nobody has rated.
	homeTrendSeriesRating, homeTrendSeriesVotes = 6.5, 100
	// Trending rows show the top of a 100-title chart.
	homeTrendPool = 60

	// Popular now: TMDB discover by popularity, well liked by a real audience.
	homePopularRating                            = 6.5
	homePopularFilmVotes, homePopularSeriesVotes = 500, 300
	homePopularPool                              = 200

	// New films: released in the last three months.
	homeNewFilmWindow                   = "90d"
	homeNewFilmRating, homeNewFilmVotes = 6.3, 150
	// New series: first aired in the last six months; series gather votes
	// slowly, so the vote floor is lower and the rating floor higher.
	homeNewSeriesWindow                     = "180d"
	homeNewSeriesRating, homeNewSeriesVotes = 6.8, 80
	homeNewPool                             = 100

	// Best of the last 12 months: a rolling window, so no yearly edit.
	homeBestWindow                            = "365d"
	homeBestFilmRating, homeBestFilmVotes     = 7.2, 400
	homeBestSeriesRating, homeBestSeriesVotes = 7.6, 200
	homeBestPool                              = 100

	// Acclaimed: the stock acclaimed templates read only the catalogue
	// mirror, cap at 100 and sort by rating (the same ten on top forever);
	// these ask TMDB discover for every match and order by popularity.
	homeAcclaimedRating                              = 7.8
	homeAcclaimedFilmVotes, homeAcclaimedSeriesVotes = 3000, 1000
	homeAcclaimedPool                                = 300

	// Netflix and HBO Max, in the server's region.
	homeStreamingRating, homeStreamingVotes = 6.5, 300
	homeStreamingPool                       = 200

	// Most popular films of any year: the deep pool behind "100 I have not
	// seen".
	homeDeepRating, homeDeepVotes = 6.5, 1000
	homeDeepPool                  = 300

	// Trakt's trending charts, mirrored on MDBList (250 titles each, public,
	// no key). Floored like TMDB's trending charts.
	homeTraktPool          = 150
	homeTraktFilmsListURL  = "https://mdblist.com/lists/snoak/trending-movies/json"
	homeTraktSeriesListURL = "https://mdblist.com/lists/snoak/trakt-s-trending-shows/json"
)

// homeNotTVGenres are TMDB's TV genre ids for Talk, News, Reality and Soap,
// left out of series discover queries so the pool stays deep (the notTV
// exclude enforces the same after the fetch, for every source).
const homeNotTVGenres = "10767,10763,10764,10766"

func homeFloor(rating float64, votes int) []core.CollectionRule {
	return []core.CollectionRule{mkRule("rating", "gte", rating), mkRule("votes", "gte", votes)}
}

func homeDiscover(media, sortBy string) []core.CollectionSource {
	params := map[string]string{"sort_by": sortBy}
	if media == MediaShow {
		params["without_genres"] = homeNotTVGenres
	}
	return []core.CollectionSource{{Kind: "tmdbDiscover", Params: params}}
}

// homeTpl is a floored, single-kind Home list. Series lists leave out talk,
// news, reality and soap.
func homeTpl(name, media string, sources []core.CollectionSource, rules []core.CollectionRule, fns ...func(*core.CollectionSpec)) core.CollectionSpec {
	sp := with(tpl(name, media, sources, rules...), fns...)
	if media == MediaShow {
		sp.Exclude = append(sp.Exclude, notTV)
	}
	return sp
}

func trendingChart(media string) []core.CollectionSource {
	return []core.CollectionSource{{Kind: "tmdbList", List: "trending_week", MediaType: media}}
}

var homeTemplateDefs = []templateDef{
	{"home-trending-films", extend.T("Trending Movies").Source, extend.T("This week's trending movies on TMDB, without little-known titles.").Source, catTop,
		homeTpl(extend.T("Trending Movies").Source, MediaMovie, trendingChart(MediaMovie), homeFloor(homeTrendFilmRating, homeTrendFilmVotes),
			sortBy("source", false), limit(homeTrendPool))},
	{"home-trending-series", extend.T("Trending Shows").Source, extend.T("This week's trending shows on TMDB, without little-known titles.").Source, catTop,
		homeTpl(extend.T("Trending Shows").Source, MediaShow, trendingChart(MediaShow), homeFloor(homeTrendSeriesRating, homeTrendSeriesVotes),
			sortBy("source", false), limit(homeTrendPool))},
	{"home-popular-films", extend.T("Popular Movies").Source, extend.T("The most popular well-rated movies on TMDB right now.").Source, catTop,
		homeTpl(extend.T("Popular Movies").Source, MediaMovie, homeDiscover(MediaMovie, "popularity.desc"), homeFloor(homePopularRating, homePopularFilmVotes),
			limit(homePopularPool))},
	{"home-popular-series", extend.T("Popular Shows").Source, extend.T("The most popular well-rated shows on TMDB right now.").Source, catTop,
		homeTpl(extend.T("Popular Shows").Source, MediaShow, homeDiscover(MediaShow, "popularity.desc"), homeFloor(homePopularRating, homePopularSeriesVotes),
			limit(homePopularPool))},
	{"home-new-films", extend.T("New Movies").Source, extend.T("Well-rated movies released in the last three months, most popular first.").Source, catNew,
		homeTpl(extend.T("New Movies").Source, MediaMovie, homeDiscover(MediaMovie, "popularity.desc"),
			append(homeFloor(homeNewFilmRating, homeNewFilmVotes), mkRule("released", "within", homeNewFilmWindow)), limit(homeNewPool))},
	{"home-new-series", extend.T("New Shows").Source, extend.T("Well-rated shows that premiered in the last six months, most popular first.").Source, catNew,
		homeTpl(extend.T("New Shows").Source, MediaShow, homeDiscover(MediaShow, "popularity.desc"),
			append(homeFloor(homeNewSeriesRating, homeNewSeriesVotes), mkRule("released", "within", homeNewSeriesWindow)), limit(homeNewPool))},
	{"home-best-films-12m", extend.T("Best Movies of the Last 12 Months").Source, extend.T("The best-rated movies released in the past year; the window moves with the calendar.").Source, catAcclaimed,
		homeTpl(extend.T("Best Movies of the Last 12 Months").Source, MediaMovie, homeDiscover(MediaMovie, "vote_average.desc"),
			append(homeFloor(homeBestFilmRating, homeBestFilmVotes), mkRule("released", "within", homeBestWindow)), sortBy("rating", true), limit(homeBestPool), refresh(RefreshWeekly))},
	{"home-best-series-12m", extend.T("Best Shows of the Last 12 Months").Source, extend.T("The best-rated shows that premiered in the past year; the window moves with the calendar.").Source, catAcclaimed,
		homeTpl(extend.T("Best Shows of the Last 12 Months").Source, MediaShow, homeDiscover(MediaShow, "vote_average.desc"),
			append(homeFloor(homeBestSeriesRating, homeBestSeriesVotes), mkRule("released", "within", homeBestWindow)), sortBy("rating", true), limit(homeBestPool), refresh(RefreshWeekly))},
	{"home-acclaimed-films", extend.T("Acclaimed Movies").Source, extend.T("Movies rated highly by thousands of viewers, most popular first.").Source, catAcclaimed,
		homeTpl(extend.T("Acclaimed Movies").Source, MediaMovie, homeDiscover(MediaMovie, "popularity.desc"), homeFloor(homeAcclaimedRating, homeAcclaimedFilmVotes),
			limit(homeAcclaimedPool), refresh(RefreshWeekly))},
	{"home-acclaimed-series", extend.T("Highly Rated Shows").Source, extend.T("Shows rated highly by a large audience, most popular first.").Source, catAcclaimed,
		homeTpl(extend.T("Highly Rated Shows").Source, MediaShow, homeDiscover(MediaShow, "popularity.desc"), homeFloor(homeAcclaimedRating, homeAcclaimedSeriesVotes),
			limit(homeAcclaimedPool), refresh(RefreshWeekly))},
	{"home-netflix-films", extend.T("Netflix Movies").Source, extend.T("Popular, well-rated movies streaming on Netflix in your region.").Source, catStreaming,
		homeTpl(extend.T("Netflix Movies").Source, MediaMovie, srcs(provider(8, "Netflix")), homeFloor(homeStreamingRating, homeStreamingVotes),
			limit(homeStreamingPool), accent("#e50914"))},
	{"home-netflix-series", extend.T("Netflix Shows").Source, extend.T("Popular, well-rated shows streaming on Netflix in your region.").Source, catStreaming,
		homeTpl(extend.T("Netflix Shows").Source, MediaShow, srcs(provider(8, "Netflix")), homeFloor(homeStreamingRating, homeStreamingVotes),
			limit(homeStreamingPool), accent("#e50914"))},
	{"home-hbo-max-films", extend.T("HBO Max Movies").Source, extend.T("Popular, well-rated movies streaming on HBO Max in your region.").Source, catStreaming,
		homeTpl(extend.T("HBO Max Movies").Source, MediaMovie, srcs(provider(1899, "HBO Max")), homeFloor(homeStreamingRating, homeStreamingVotes),
			limit(homeStreamingPool), accent("#002be7"))},
	{"home-hbo-max-series", extend.T("HBO Max Shows").Source, extend.T("Popular, well-rated shows streaming on HBO Max in your region.").Source, catStreaming,
		homeTpl(extend.T("HBO Max Shows").Source, MediaShow, srcs(provider(1899, "HBO Max")), homeFloor(homeStreamingRating, homeStreamingVotes),
			limit(homeStreamingPool), accent("#002be7"))},
	{"home-most-popular-films", extend.T("Most Popular Movies").Source, extend.T("A deep pool of popular, well-rated movies from any year.").Source, catTop,
		homeTpl(extend.T("Most Popular Movies").Source, MediaMovie, homeDiscover(MediaMovie, "popularity.desc"), homeFloor(homeDeepRating, homeDeepVotes),
			limit(homeDeepPool))},
	{"home-trakt-trending-films", extend.T("Trakt Trending Movies").Source, extend.T("Trakt's trending movies, from a public MDBList mirror, without little-known titles.").Source, catTop,
		homeTpl(extend.T("Trakt Trending Movies").Source, MediaMovie, mdblistSrc(homeTraktFilmsListURL), homeFloor(homeTrendFilmRating, homeTrendFilmVotes),
			sortBy("source", false), limit(homeTraktPool))},
	{"home-trakt-trending-series", extend.T("Trakt Trending Shows").Source, extend.T("Trakt's trending shows, from a public MDBList mirror, without little-known titles.").Source, catTop,
		homeTpl(extend.T("Trakt Trending Shows").Source, MediaShow, mdblistSrc(homeTraktSeriesListURL), homeFloor(homeTrendSeriesRating, homeTrendSeriesVotes),
			sortBy("source", false), limit(homeTraktPool))},
}

func init() {
	templateDefs = append(templateDefs, homeTemplateDefs...)
}

func homeQualityTemplateIDs() []string {
	out := make([]string, len(homeTemplateDefs))
	for i, d := range homeTemplateDefs {
		out[i] = d.id
	}
	return out
}

// EnsureInitialHomeCollections creates only the collections placed by first
// setup. Reuse public copies already applied from a bundle and leave builds
// to maintenance, so provider requests cannot delay setup.
func (s *Service) EnsureInitialHomeCollections(ctx context.Context) ([]string, error) {
	firstHome := []string{
		"home-trending-films", "home-trending-series",
		"home-popular-films", "home-popular-series",
		"home-new-films", "home-new-series",
	}
	rows, err := s.loadRows(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	ids := make([]string, 0, len(firstHome))
	for _, templateID := range firstHome {
		spec := homeQualityDraft(templateID)
		var existing *specRow
		for _, row := range rows {
			if !row.builtin && row.owner == 0 && row.spec.TemplateID == templateID && row.spec.MediaType == spec.MediaType {
				existing = row
				break
			}
		}
		if existing != nil {
			ids = append(ids, existing.publicID())
			continue
		}
		if err := s.validate(spec); err != nil {
			return nil, err
		}
		id, err := s.insertSpecTx(ctx, tx, *spec, 0)
		if err != nil {
			return nil, err
		}
		ids = append(ids, strconv.FormatInt(id, 10))
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.forgetRowMemo(ctx)
	return ids, nil
}

// HomeQualityDraftGuide lets Describe it reuse the curated source without
// granting model-generated drafts permission to supply arbitrary list URLs.
func HomeQualityDraftGuide() string {
	var guide strings.Builder
	guide.WriteString("\nWhen the owner asks for one of these ready-made Home lists without changes, use only its templateId. For a custom request, write a full spec.\n")
	for _, d := range homeTemplateDefs {
		guide.WriteString(d.id + ": " + d.name + "\n")
	}
	return guide.String()
}

func homeQualityDraft(id string) *core.CollectionSpec {
	for _, d := range homeTemplateDefs {
		if d.id == id {
			sp := cloneSpec(d.spec)
			sp.TemplateID = d.id
			sp.Description = d.desc
			return &sp
		}
	}
	return nil
}
