package catalog

import (
	"unsafe"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

func newBrowseCache() *lru.Cache[string, cachedBrowse] {
	return lru.New(lru.Options[string, cachedBrowse]{
		MaxEntries: 512,
		MaxCost:    16 << 20,
		Cost:       browseCacheCost,
	})
}

// A page count alone lets hundreds of pages of fully hydrated credits and
// other metadata accumulate. Charge each page for the titles and facts it
// retains, counting shared strings in full for a conservative estimate.
func browseCacheCost(key string, entry cachedBrowse) int64 {
	cost := int64(len(key)) + int64(unsafe.Sizeof(entry)) + 128
	cost += int64(cap(entry.partial)) * int64(unsafe.Sizeof(core.RatingKey(0)))
	cost += int64(cap(entry.page.Items)) * int64(unsafe.Sizeof(core.Title{}))
	for i := range entry.page.Items {
		t := &entry.page.Items[i]
		for _, s := range [...]string{
			t.Title, t.OriginalTitle, t.EnglishTitle, t.SortTitle, t.Summary, t.Tagline,
			t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle, t.SeasonTitle,
			t.PosterPath, t.BackdropPath, t.StillPath, t.LogoPath, t.CollectionName,
			t.RemoteTrailerName, t.RemoteTrailerURL, t.IDs.IMDB, t.ShowIDs.IMDB,
			t.Language, t.Status, t.ContentRating, t.ContentRatingSource, t.EnforcementRating,
			t.ManualType, t.ManualSearch, t.YearSource,
		} {
			cost += int64(len(s))
		}
		if brand := t.PosterBrand; brand != nil {
			cost += int64(unsafe.Sizeof(*brand)) + int64(len(brand.Name)+len(brand.LogoPath))
		}
		for _, values := range [...][]string{
			t.Genres, t.Keywords, t.AlternativeTitles, t.ShowAlternativeTitles, t.Studios, t.Countries,
		} {
			cost += int64(cap(values)) * int64(unsafe.Sizeof(""))
			for _, s := range values {
				cost += int64(len(s))
			}
		}
		for _, people := range [...][]core.Person{t.Cast, t.Directors, t.Writers, t.Crew} {
			cost += int64(cap(people)) * int64(unsafe.Sizeof(core.Person{}))
			for _, p := range people {
				cost += int64(len(p.IMDB) + len(p.ID) + len(p.Name) + len(p.Role) + len(p.ThumbPath))
			}
		}
		for region, rating := range t.ContentRatings {
			cost += 64 + int64(len(region)+len(rating))
		}
	}
	return cost
}
