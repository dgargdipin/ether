package resolver

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// AnimeReleaseStyleIdentityReason is recorded when anime-specific release
// packaging disambiguates an animated series from its namesakes.
const AnimeReleaseStyleIdentityReason = "anime release style identifies the animated series"

type localIdentity struct{ core.EpisodeIdentity }

// Resolve only names actually used by this result set. The catalogue callback
// must be local and indexed; missing data preserves the existing identity gates.
func (s *Service) localEpisodeIdentity(ctx context.Context, t *core.Title, req core.SearchRequest, results []core.Release) localIdentity {
	if s.episodeIdentity == nil || t == nil || req.Type != core.TypeEpisode {
		return localIdentity{}
	}
	show := cmp.Or(t.ShowKey, req.ArrTitleKey)
	if show == 0 {
		return localIdentity{}
	}
	names := episodeIdentityNames(t, req, results)
	facts, err := s.episodeIdentity(ctx, show, t.EpisodeOrder, req.Season, req.Episode, names)
	if err != nil {
		if debuggate.Enabled(ctx, s.log) {
			s.log.Debug("local episode identity unavailable", "show", show, "outcome", logredact.ErrorKind(err))
		}
		return localIdentity{}
	}
	return localIdentity{facts}
}

func episodeIdentityNames(t *core.Title, req core.SearchRequest, results []core.Release) []string {
	names := []string{req.Title}
	if t.ShowOriginalTitle != "" && t.ShowOriginalTitle != req.Title {
		names = append(names, t.ShowOriginalTitle)
	}
	if eng := cmp.Or(req.EnglishTitle, t.ShowEnglishTitle); eng != "" && eng != req.Title && eng != t.ShowOriginalTitle {
		names = append(names, eng)
	}
	for _, rel := range results {
		if len(names) >= 8 {
			break
		}
		if !matchesAlternativeTitle(rel.Info, req.AlternativeTitles) && !matchesAlternativeTitle(rel.Info, t.ShowAlternativeTitles) {
			continue
		}
		duplicate := false
		for _, name := range names {
			if releaseparse.TitlesMatch(rel.Info.Title, name) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			names = append(names, rel.Info.Title)
		}
	}
	return names
}

// WithVersionEpisodeIdentityPage prepares the local identity facts for cards
// that may rank native files, cached streaming copies, or a Plex release set.
// VersionSlots still chooses the actual candidate pool and rechecks its identity.
func (s *Service) WithVersionEpisodeIdentityPage(ctx context.Context, viewer *core.User, titles []core.Title, plex bool, held func(*core.Title) bool, c *catalog.Catalog) context.Context {
	if s == nil || s.episodeIdentity == nil || c == nil || len(titles) < 2 || s.resolverCfg().OneVersionPerResolution || ctx.Err() != nil {
		return ctx
	}
	type card struct {
		title     *core.Title
		search    core.SearchRequest
		local     []core.Release
		streaming []core.Release
	}
	var cards []card
	var positional []core.RatingKey
	fileCtx := ctx
	if viewer != nil {
		fileCtx = core.WithCatalogViewer(fileCtx, viewer)
	}
	for i := range titles {
		title := &titles[i]
		if title.Key.Kind() != core.KindEpisode || (title.ManualType != "" && title.ManualSearch == "") {
			continue
		}
		search := s.cachedSearchRequest(title)
		files := s.localFilesFor(fileCtx, search)
		if len(files) == 0 && (held == nil || !held(title)) {
			continue
		}
		item := card{title: title, search: search, local: files}
		if plex {
			positional = append(positional, title.Key)
		} else {
			results, _ := s.peekSearchCache(searchCacheKey(search))
			item.streaming = streamingVersionReleases(results)
			if len(files) == 0 && len(item.streaming) == 0 {
				continue
			}
		}
		cards = append(cards, item)
	}
	if len(cards) < 2 {
		return ctx
	}
	ctx = s.withReleaseSetPage(ctx, positional)
	requests := make([]catalog.EpisodeIdentityRequest, 0, len(cards))
	for _, item := range cards {
		t, req := item.title, item.search
		show := cmp.Or(t.ShowKey, req.ArrTitleKey)
		if req.Type != core.TypeEpisode || show == 0 {
			continue
		}
		names := episodeIdentityNames(t, req, nil)
		names = appendIdentityNames(names, episodeIdentityNames(t, req, item.local))
		names = appendIdentityNames(names, episodeIdentityNames(t, req, item.streaming))
		if plex {
			members := s.releaseSetMembersForPage(ctx, t.Key)
			if len(members) == 0 {
				entry, found := s.searchEntry(searchCacheKey(req))
				if !found || !entry.completeForVersionSlots() {
					continue
				}
			}
			evidence := make([]core.Release, 0, len(members)+len(item.local)+1)
			for _, member := range members {
				evidence = append(evidence, member.rel)
			}
			if pin, ok := s.PinFor(t.Key); ok {
				evidence = withRelease(evidence, pin.Release)
			}
			for _, local := range item.local {
				evidence = withRelease(evidence, local)
			}
			names = appendIdentityNames(names, episodeIdentityNames(t, req, evidence))
		}
		requests = append(requests, catalog.EpisodeIdentityRequest{
			Show: show, Order: t.EpisodeOrder, Season: req.Season, Episode: req.Episode, Names: names,
		})
	}
	return c.WithEpisodeIdentityPage(ctx, requests)
}

func appendIdentityNames(names, more []string) []string {
	for _, name := range more {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

func (f localIdentity) shared(req core.SearchRequest) bool {
	return len(f.OtherShows[req.Title]) > 0 ||
		(req.OriginalTitle != "" && len(f.OtherShows[req.OriginalTitle]) > 0) ||
		(req.EnglishTitle != "" && len(f.OtherShows[req.EnglishTitle]) > 0)
}

func isAnimationTag(tag string) bool {
	return strings.EqualFold(strings.TrimSpace(tag), "animation") || strings.EqualFold(strings.TrimSpace(tag), "anime")
}

func hasAnimationTag(genres, keywords []string) bool {
	return slices.ContainsFunc(genres, isAnimationTag) || slices.ContainsFunc(keywords, isAnimationTag)
}

func (f localIdentity) targetIsAnimation(t *core.Title) bool {
	if hasAnimationTag(f.Genres, f.Keywords) {
		return true
	}
	if t == nil {
		return false
	}
	return hasAnimationTag(t.Genres, t.Keywords)
}

func (f localIdentity) targetKnownNonAnimation(t *core.Title) bool {
	if f.targetIsAnimation(t) {
		return false
	}
	return len(f.Genres) > 0 || (t != nil && len(t.Genres) > 0)
}

func namesakeAnimationState(other core.EpisodeNamesake) (animated, known bool) {
	if hasAnimationTag(other.Genres, other.Keywords) {
		return true, true
	}
	if len(other.Genres) > 0 {
		return false, true
	}
	return false, false
}

func (f localIdentity) matchingNamesakes(req core.SearchRequest) []core.EpisodeNamesake {
	var out []core.EpisodeNamesake
	for name, others := range f.OtherShows {
		if releaseparse.TitlesMatch(name, req.Title) ||
			(req.OriginalTitle != "" && releaseparse.TitlesMatch(name, req.OriginalTitle)) ||
			(req.EnglishTitle != "" && releaseparse.TitlesMatch(name, req.EnglishTitle)) {
			out = append(out, others...)
		}
	}
	return out
}

// animeIdentifiesTarget reports whether the requested series is animation and
// every namesake without a confirmed future premiere is known not to be
// animation. Missing premiere or episode metadata does not exclude a namesake.
func (f localIdentity) animeIdentifiesTarget(t *core.Title, req core.SearchRequest) bool {
	if !f.targetIsAnimation(t) {
		return false
	}
	others := f.matchingNamesakes(req)
	if len(others) == 0 {
		return false
	}
	for _, other := range others {
		if other.Upcoming {
			continue
		}
		animated, known := namesakeAnimationState(other)
		if !known || animated {
			return false
		}
	}
	return true
}

// animeIdentifiesNamesake is the reverse medium check: the requested series is
// known not to be animation while at least one namesake is animation.
func (f localIdentity) animeIdentifiesNamesake(t *core.Title, req core.SearchRequest) bool {
	if !f.targetKnownNonAnimation(t) {
		return false
	}
	for _, other := range f.matchingNamesakes(req) {
		if animated, known := namesakeAnimationState(other); known && animated {
			return true
		}
	}
	return false
}

func (f localIdentity) titleShared(rel core.Release) bool {
	for name, others := range f.OtherShows {
		if len(others) > 0 && releaseparse.TitleMatches(rel.Info, name) {
			return true
		}
	}
	return false
}

// evidence returns a non-empty reason when rel positively identifies the
// requested episode's series without contradicting its IDs, year, or episode.
func (f localIdentity) evidence(rel core.Release, t *core.Title, req core.SearchRequest) string {
	return f.evidenceAfterCheck(rel, t, req, f.reject(rel, t, req))
}

// evidenceAfterCheck reuses the rejection already computed for this
// release and request. Checking sibling titles can scan an entire season.
func (f localIdentity) evidenceAfterCheck(rel core.Release, t *core.Title, req core.SearchRequest, rejection string) string {
	if req.Type != core.TypeEpisode {
		return ""
	}
	if rel.OwnerMatch && vault.KeyOf(rel) != "" {
		return "owner-matched vault release"
	}
	if rejection != "" {
		return ""
	}
	matched, conflict := releaseparse.CompareTitleIDs(rel.ReportedTitleIDs(), req.IDs)
	if conflict {
		return ""
	}
	year := episodeSeriesYearFor(rel, t, req)
	if longRunningEpisodeYear(rel, t, req, year) {
		return "corroborated long-running series episode"
	}
	if year > 0 && req.Year > 0 && !releaseparse.SeriesYearMatches(year, req.Year) {
		return ""
	}
	if matched || (year > 0 && req.Year > 0 && releaseparse.SeriesYearMatches(year, req.Year)) || releaseparse.EpisodeTitleEvidence(rel.Name, req.EpisodeTitle) || releaseparse.EpisodeMatchesAirDate(rel.Info, req.Released) {
		return "corroborated series identity"
	}
	// When the show's primary/English title collides with a catalogue namesake
	// (e.g. "Home Alone" 2013 vs 2017), a release named by a non-colliding
	// native or alternative title ("나 혼자 산다", "I Live Alone") disambiguates it.
	if f.shared(req) && !f.titleShared(rel) && matchesDistinctNonPrimaryTitle(rel.Info, t, req) {
		return "distinctive series title"
	}
	if f.animeIdentifiesTarget(t, req) && releaseparse.AnimeReleaseStyle(rel.Name, rel.Info) {
		return AnimeReleaseStyleIdentityReason
	}
	return ""
}

func neededIdentityEvidence(req core.SearchRequest, allowAnimeStyle, allowEpisodeTitle bool) string {
	var parts []string
	if req.Year > 0 {
		parts = append(parts, fmt.Sprintf("series year %d", req.Year))
	} else {
		parts = append(parts, "series year")
	}
	parts = append(parts, "matching title ID")
	if allowEpisodeTitle && strings.TrimSpace(req.EpisodeTitle) != "" {
		parts = append(parts, "episode title")
	}
	if allowAnimeStyle {
		parts = append(parts, "anime release style")
	}
	if len(parts) == 2 {
		return parts[0] + " or " + parts[1]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + ", or " + parts[len(parts)-1]
}

func identityAmbiguousReason(detail string, req core.SearchRequest, allowAnimeStyle, allowEpisodeTitle bool) string {
	return "identity ambiguous: " + detail + "; needs " + neededIdentityEvidence(req, allowAnimeStyle, allowEpisodeTitle)
}

// Phrase matching keeps word boundaries and ignores release punctuation. Short
// or generic episode names cannot establish a competing show's identity.
// A standalone "x" between words is the separator release names write for
// a title's "×" ("A.x.Brutal.x.Battlefield" for "A × Brutal × Battlefield"),
// which the split already drops, so it is dropped as well.
func identityWords(s string) string {
	s = strings.NewReplacer("'", "", "’", "").Replace(strings.ToLower(s))
	words := strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	out := words[:0]
	for i, w := range words {
		if w == "x" && i > 0 && i < len(words)-1 {
			continue
		}
		out = append(out, w)
	}
	return strings.Join(out, " ")
}
func identityPhrase(name, title string) bool {
	phrase := identityWords(title)
	return phrase != "" && strings.Contains(" "+identityWords(name)+" ", " "+phrase+" ")
}
func distinctiveEpisode(name, title string) bool {
	words := identityWords(title)
	if len([]rune(words)) < 5 || strings.HasPrefix(words, "episode ") || strings.HasPrefix(words, "chapter ") {
		return false
	}
	return identityPhrase(name, title)
}

var identityYear = regexp.MustCompile(`\b(?:19|20)[0-9]{2}\b`)
var (
	genericSeasonOrdinal = regexp.MustCompile(`^[0-9]+(?:st|nd|rd|th)?$`)
	genericSeasonRoman   = regexp.MustCompile(`^(?:x{1,3}(?:ix|iv|v?i{0,3})|ix|iv|v?i{1,3}|v)$`)
	genericSeasonCJK     = regexp.MustCompile(`^(?:第[0-9一二三四五六七八九十百]+[季期部章巻]|シーズン[0-9一二三四五六七八九十]*|시즌[0-9]*|スペシャル|特別編|番外編|스페셜|特别篇|特別篇)$`)
)

var genericSeasonNouns = map[string]bool{
	"season": true, "seasons": true, "series": true, "part": true, "parts": true,
	"book": true, "books": true, "volume": true, "volumes": true, "vol": true,
	"special": true, "specials": true, "extra": true, "extras": true,
	"miniseries": true, "year": true, "years": true, "cycle": true, "cycles": true,
	"cour": true, "cours": true, "chapter": true, "chapters": true,
	"act": true, "acts": true, "arc": true, "arcs": true,
	"staffel": true, "saison": true, "temporada": true, "stagione": true,
	"seizoen": true, "sezon": true, "сезон": true, "säsong": true,
	"sesong": true, "sæson": true, "kausi": true, "évad": true,
	"sezóna": true, "sezonas": true, "sezona": true, "sezonul": true,
	"σεζόν": true, "موسم": true, "עונה": true, "ซีซั่น": true, "mùa": true,
}

var genericSeasonNumberWords = map[string]bool{
	"one": true, "two": true, "three": true, "four": true, "five": true,
	"six": true, "seven": true, "eight": true, "nine": true, "ten": true,
	"first": true, "second": true, "third": true, "fourth": true, "fifth": true,
	"sixth": true, "seventh": true, "eighth": true, "ninth": true, "tenth": true,
}

var genericSeasonModifiers = map[string]bool{
	"the": true, "of": true, "and": true, "a": true, "final": true, "last": true,
	"limited": true, "mini": true, "complete": true, "full": true, "bonus": true,
	"feature": true, "ova": true, "oad": true, "ona": true, "tv": true,
	"pt": true, "no": true, "nr": true,
	"de": true, "la": true, "le": true, "les": true, "el": true, "los": true,
	"las": true, "der": true, "die": true, "das": true, "il": true, "lo": true, "gli": true,
}

func isGenericSeasonLabel(label string) bool {
	fields := strings.Fields(label)
	if len(fields) == 0 {
		return true
	}
	hasNoun, hasMod := false, false
	for _, tok := range fields {
		switch {
		case genericSeasonNouns[tok]:
			hasNoun = true
		case genericSeasonCJK.MatchString(tok):
			hasNoun = true
		case genericSeasonOrdinal.MatchString(tok), genericSeasonRoman.MatchString(tok), genericSeasonNumberWords[tok]:
		case genericSeasonModifiers[tok]:
			hasMod = true
		default:
			return false
		}
	}
	return !hasMod || hasNoun
}

func (f localIdentity) reject(rel core.Release, t *core.Title, req core.SearchRequest) string {
	if req.Type != core.TypeEpisode {
		return ""
	}
	if rel.OwnerMatch && vault.KeyOf(rel) != "" {
		return ""
	}
	if reason := f.otherSeason(rel, t, req); reason != "" {
		return reason
	}
	if reason := f.otherEpisode(rel, t, req); reason != "" {
		return reason
	}
	idMatch, _ := releaseparse.CompareTitleIDs(rel.ReportedTitleIDs(), req.IDs)
	year := episodeSeriesYearFor(rel, t, req)
	primary := releaseparse.TitleMatches(rel.Info, req.Title) ||
		(t != nil && t.ShowOriginalTitle != "" && releaseparse.TitleMatches(rel.Info, t.ShowOriginalTitle)) ||
		(req.EnglishTitle != "" && releaseparse.TitleMatches(rel.Info, req.EnglishTitle)) ||
		(t != nil && t.ShowEnglishTitle != "" && releaseparse.TitleMatches(rel.Info, t.ShowEnglishTitle))
	aliasYear := longRunningEpisodeYear(rel, t, req, year)
	for name, others := range f.OtherShows {
		if !releaseparse.TitleMatches(rel.Info, name) {
			continue
		}
		if !primary && year == 0 && !idMatch && !releaseparse.EpisodeMatchesAirDate(rel.Info, req.Released) && len(others) > 0 {
			return identityAmbiguousReason("alternative title names another show", req, false, false)
		}
		for _, other := range others {
			if other.Year > 0 && !releaseparse.SeriesYearMatches(other.Year, req.Year) {
				for _, raw := range identityYear.FindAllString(rel.Name, -1) {
					y, _ := strconv.Atoi(raw)
					// An episode's air year is not necessarily the show's premiere year.
					if y == other.Year && !(y == year && aliasYear) && (req.Released.IsZero() || (y < req.Released.Year()-1 || y > req.Released.Year()+1)) {
						return "release names another show's premiere year"
					}
				}
			}
			otherEpEvidence := releaseparse.EpisodeTitleEvidence(rel.Name, other.EpisodeTitle) ||
				(len(rel.Info.AbsoluteEpisodes) > 0 && !identityPhrase(name, other.EpisodeTitle))
			if distinctiveEpisode(rel.Name, other.EpisodeTitle) && otherEpEvidence && !distinctiveEpisode(rel.Name, req.EpisodeTitle) && identityWords(other.EpisodeTitle) != identityWords(req.EpisodeTitle) {
				return "release names another show's episode"
			}
		}
	}
	if primary && f.animeIdentifiesNamesake(t, req) && releaseparse.AnimeReleaseStyle(rel.Name, rel.Info) && !episodeIdentityEvidence(rel, req) {
		return identityAmbiguousReason("anime release style identifies the animated namesake", req, false, true)
	}
	return ""
}

// otherEpisode rejects a release that names a different episode of the
// requested season and not the requested one. An episode the release itself
// covers (one of a combined "S01E01-E02" file's episodes) is expected in
// the name and never counts against it. Shows numbered one way on TMDB and
// another by release groups (segments vs broadcast episodes) carry the same
// SxxEyy on different content; the episode title tells them apart.
func (f localIdentity) otherEpisode(rel core.Release, t *core.Title, req core.SearchRequest) string {
	if date, reason := releaseparse.BroadcastMatch(rel, req); !date.IsZero() {
		return reason
	}
	exact := releaseparse.ExactNumberedEpisode(rel.Name, rel.Info, req.Season, req.Episode)
	if req.EpisodeCrosswalk != nil {
		exact = len(rel.Info.Episodes) == 1 && crosswalkEpisodeMatches(rel, req)
	}
	if exact {
		if releaseparse.EpisodeSubtitleConflict(rel.Name, t, func() map[core.RatingKey][]string { return f.StoredTitles }) {
			return "episode title mismatch"
		}
		return ""
	}
	if req.Season <= 0 || rel.Info.FullSeason || len(f.Episodes) == 0 || distinctiveEpisode(rel.Name, req.EpisodeTitle) {
		return ""
	}
	own := identityWords(req.EpisodeTitle)
	var showOrig, showEng string
	if t != nil {
		showOrig = t.ShowOriginalTitle
		showEng = t.ShowEnglishTitle
	}
	shows := []string{req.Title, showOrig, cmp.Or(req.EnglishTitle, showEng), rel.Info.Title}
	for _, n := range slices.Sorted(maps.Keys(f.Episodes)) {
		title := f.Episodes[n]
		words := identityWords(title)
		if n == req.Episode || n == req.AbsoluteEpisode || slices.Contains(rel.Info.Episodes, n) || slices.Contains(rel.Info.AbsoluteEpisodes, n) || words == "" || words == own || len(strings.Fields(words)) < 2 || (own != "" && identityPhrase(req.EpisodeTitle, title)) {
			continue
		}
		inShowTitle := false
		for _, show := range shows {
			if show != "" && identityPhrase(show, title) {
				inShowTitle = true
				break
			}
		}
		if !inShowTitle && distinctiveEpisode(rel.Name, title) {
			return "release names episode " + strconv.Itoa(n) + " of this season"
		}
	}
	return ""
}

// seasonTitleMatch checks the series portion of the release name. A short
// season label needs the series stem as context ("Italy" alone is ambiguous).
func seasonTitleMatch(title, label string, series []string, own, sibling string, allowPhrase bool) bool {
	if label == "" {
		return false
	}
	if strings.Contains(label, " ") && (title == label || allowPhrase && strings.Contains(" "+title+" ", " "+label+" ")) {
		return true
	}
	for _, name := range series {
		stem := identityWords(name)
		for _, suffix := range []string{own, sibling} {
			if suffix != "" {
				if prefix, ok := strings.CutSuffix(stem, " "+suffix); ok {
					stem = prefix
					break
				}
			}
		}
		if stem != "" && (title == stem+" "+label ||
			strings.Contains(label, " ") && strings.HasPrefix(title, stem+" ") && strings.HasSuffix(title, " "+label)) {
			return true
		}
	}
	return false
}

func baseSeriesTitles(t *core.Title, req core.SearchRequest) []string {
	out := make([]string, 0, 6)
	add := func(s string) {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	add(req.Title)
	add(req.OriginalTitle)
	add(req.EnglishTitle)
	if t != nil {
		add(t.ShowTitle)
		add(t.ShowOriginalTitle)
		add(t.ShowEnglishTitle)
	}
	return out
}

func isBaseSeriesTitle(title string, t *core.Title, req core.SearchRequest) bool {
	if title == "" {
		return false
	}
	for _, base := range baseSeriesTitles(t, req) {
		if title == identityWords(base) {
			return true
		}
	}
	return false
}

func seasonLabel(name string, t *core.Title, req core.SearchRequest) string {
	label := identityWords(name)
	if isGenericSeasonLabel(label) {
		return ""
	}
	// A season label already embedded in the show's canonical title (e.g.
	// "The Walking Dead: Daryl Dixon" with S1 "Daryl Dixon") cannot distinguish
	// a sibling season from a canonical-title release carrying no subtitle.
	for _, base := range baseSeriesTitles(t, req) {
		if identityPhrase(base, label) {
			return ""
		}
	}
	return label
}

func (f localIdentity) seasonName(t *core.Title, req core.SearchRequest) string {
	if req.Season <= 0 || req.ManualQuery != "" {
		return ""
	}
	if name := seasonLabel(f.Seasons[req.Season], t, req); name != "" {
		return name
	}
	if t != nil && t.Season == req.Season {
		return seasonLabel(t.SeasonTitle, t, req)
	}
	return ""
}

func seasonAllowedByRelease(rel core.Release, req core.SearchRequest, season int) bool {
	if seasonSplitTarget(rel, req) && slices.Contains(rel.Info.Seasons, season) {
		return true
	}
	if rel.Info.FullSeason {
		selectedSeason, _, ok := packNumbers(rel.Info, req)
		return ok && selectedSeason == season && slices.Contains(rel.Info.Seasons, season)
	}
	for _, alias := range core.EpisodeAliases(req) {
		if alias.Season == season && releaseparse.EpisodeMatches(rel.Info, alias.Season, alias.Episode) {
			return true
		}
	}
	return false
}

func (f localIdentity) otherSeason(rel core.Release, t *core.Title, req core.SearchRequest) string {
	if req.Season <= 0 || req.ManualQuery != "" {
		return ""
	}
	// Season-less continuous absolute-numbered releases (e.g. anime episode 27
	// for S02E01) uniquely identify the episode even if the series title keeps
	// an earlier arc's subtitle.
	abs := req.AbsoluteEpisode
	if abs <= 0 && t != nil {
		abs = t.AbsoluteEpisode
	}
	if len(rel.Info.Seasons) == 0 && req.Season > 1 && abs > req.Episode && releaseparse.EpisodeMatchesAbsolute(rel.Info, abs) {
		return ""
	}
	own := f.seasonName(t, req)
	title := identityWords(rel.Info.Title)
	if isBaseSeriesTitle(title, t, req) {
		return ""
	}
	series := expectedTitlesFor(t, req)
	for season, name := range f.Seasons {
		if season <= 0 || season == req.Season || seasonAllowedByRelease(rel, req, season) {
			continue
		}
		label := seasonLabel(name, t, req)
		if label == own || !seasonTitleMatch(title, label, series, own, label, true) {
			continue
		}
		// A release explicitly naming the requested season stays eligible unless
		// the sibling label is a more specific extension of own (e.g. "Japan Redux" vs "Japan").
		if own != "" && !strings.Contains(" "+label+" ", " "+own+" ") && seasonTitleMatch(title, own, series, own, label, true) {
			continue
		}
		return "release names another season"
	}
	return ""
}

// seasonRequest admits a title from the selected season as a series alias.
// Matching a season name does not change the episode numbering or policy.
// When it admits a title not already in req's series names, it returns that
// title so open-time playback verification can accept it via Target.ShowTitles.
func (f localIdentity) seasonRequest(rel core.Release, t *core.Title, req core.SearchRequest) (core.SearchRequest, bool, string) {
	own := f.seasonName(t, req)
	if own == "" {
		return req, false, ""
	}
	title := identityWords(rel.Info.Title)
	series := expectedTitlesFor(t, req)
	for _, sibling := range f.Seasons {
		series = appendSeasonStem(series, seasonLabel(sibling, t, req))
	}
	if seasonTitleMatch(title, own, series, own, "", false) {
		var admitted string
		if rel.Info.Title != "" && !matchesAlternativeTitle(rel.Info, req.AlternativeTitles) {
			req.AlternativeTitles = append(slices.Clone(req.AlternativeTitles), rel.Info.Title)
			if !releaseparse.TitleMatches(rel.Info, req.Title) {
				admitted = rel.Info.Title
			}
		}
		return req, true, admitted
	}
	return req, releaseparse.EpisodeTitleEvidence(rel.Name, req.EpisodeTitle), ""
}

func appendSeasonStem(series []string, label string) []string {
	if label == "" {
		return series
	}
	for _, name := range series {
		if stem, ok := strings.CutSuffix(identityWords(name), " "+label); ok && !slices.Contains(series, stem) {
			series = append(series, stem)
		}
	}
	return series
}

func (f localIdentity) ambiguous(rel core.Release, t *core.Title, req core.SearchRequest) bool {
	if !f.titleShared(rel) {
		return false
	}
	return f.evidence(rel, t, req) == ""
}

func clearIdentityVariants(cands []candidate) []candidate {
	clear := false
	for _, c := range cands {
		if !c.identityWeak {
			clear = true
			break
		}
	}
	if !clear {
		return cands
	}
	out := make([]candidate, 0, len(cands))
	for _, c := range cands {
		if !c.identityWeak {
			out = append(out, c)
		}
	}
	return out
}
