package rowtext

import "github.com/braedonsaunders/ether/internal/extend"

var LiveHomeSources = [...]struct {
	Kind string
	Text extend.Text
}{
	{"live-favourites", extend.T("Live now · My favourites")},
	{"live-for-you", extend.T("Live now · For you")},
	{"live-trending", extend.T("Live now · Trending")},
	{"live-popular", extend.T("Live now · Popular")},
	{"live-top-rated", extend.T("Live now · Top rated")},
	{"live-new", extend.T("Live now · New")},
	{"live-news", extend.T("Live now · News")},
	{"live-events", extend.T("Live now · Events")},
	{"live-sports", extend.T("Live now · Sports & PPV")},
	{"live-kids", extend.T("Live now · Kids")},
	{"live-music", extend.T("Live now · Music")},
	{"live-talk", extend.T("Live now · Talk shows")},
}

func LiveHomeTitle(kind string) string {
	for _, source := range LiveHomeSources {
		if source.Kind == kind {
			return source.Text.Source
		}
	}
	return ""
}
