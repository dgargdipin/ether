package selection

import "github.com/braedonsaunders/ether/internal/core"

// EffectiveLocale returns the canonical viewer locale, falling back to the
// server's default catalog language and finally "en".
func EffectiveLocale(viewerLang, defaultLang string) string {
	if loc := Locale(viewerLang); loc != "" {
		return loc
	}
	if loc := Locale(defaultLang); loc != "" {
		return loc
	}
	return "en"
}

// MatchesViewerLocale reports whether candidateLang is a non-empty language tag
// matching viewerLocale (same base language and compatible script). Textless
// candidates (empty candidateLang) never match.
func MatchesViewerLocale(viewerLocale, candidateLang string) bool {
	if candidateLang == "" {
		return false
	}
	want := Locale(viewerLocale)
	cand := Locale(candidateLang)
	if want == "" || cand == "" {
		return false
	}
	return match(want, cand)
}

// PickTitledLandscape selects the best existing titled landscape artwork in the
// viewer's language from TMDB language-tagged backdrops and connected provider
// landscape thumbs (such as fanart.tv moviethumb/tvthumb).
//
// Textless backdrops (ISO639 == "") are never treated as titled artwork so Wide
// and Hero cards fall back to server-composited backdrop + logo instead.
func PickTitledLandscape(viewerLocale string, images *core.ArtworkImages, validPath func(string) bool) (path, lang string) {
	if images == nil {
		return "", ""
	}
	want := Locale(viewerLocale)
	if want == "" {
		return "", ""
	}

	var best core.ArtworkImageFile
	bestRank := 0 // 2 = viewer-language-tagged backdrop/thumb, 1 = untagged provider thumb

	consider := func(f core.ArtworkImageFile, rank int) {
		if f.FilePath == "" {
			return
		}
		if validPath != nil && !validPath(f.FilePath) {
			return
		}
		if f.Width > 0 && f.Height > 0 && f.Width <= f.Height {
			return
		}
		if best.FilePath == "" ||
			rank > bestRank ||
			(rank == bestRank && (f.VoteAvg > best.VoteAvg || (f.VoteAvg == best.VoteAvg && f.Width > best.Width))) {
			best = f
			bestRank = rank
		}
	}

	for _, f := range images.Backdrops {
		if MatchesViewerLocale(want, f.ISO639) {
			consider(f, 2)
		}
	}
	for _, f := range images.Thumbs {
		if f.ISO639 == "" {
			consider(f, 1)
			continue
		}
		if MatchesViewerLocale(want, f.ISO639) {
			consider(f, 2)
		}
	}

	if best.FilePath == "" {
		return "", ""
	}
	return best.FilePath, best.ISO639
}
