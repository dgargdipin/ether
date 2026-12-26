package core

const (
	LiveHomeFavourites = "live-favourites"
	LiveHomeForYou     = "live-for-you"
	LiveHomeTrending   = "live-trending"
)

func IsLiveHomeSource(kind string) bool {
	switch kind {
	case LiveHomeFavourites, LiveHomeForYou, LiveHomeTrending,
		"live-popular", "live-top-rated", "live-new", "live-news", "live-events", "live-sports", "live-kids", "live-music", "live-talk":
		return true
	}
	return false
}
