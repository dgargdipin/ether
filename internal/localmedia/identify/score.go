package identify

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// titleSimilarity scores 0..1 how well a parsed title matches a
// candidate title. Token Dice over normalised titles, with an exact
// match at 1 and a penalty when a distinguishing number (Arabic or
// Roman sequel numeral, "2049") differs between the two titles.
func titleSimilarity(parsed, candidate string) float64 {
	a := releaseparse.NormalizeTitle(stripDisambiguator(parsed))
	b := releaseparse.NormalizeTitle(stripDisambiguator(candidate))
	if a == "" || b == "" {
		return 0
	}
	if a == b {
		return 1
	}
	// Folder-safe titles drop the colon in times and ratios ("3:10"
	// becomes "310"), and spaced acronyms ("S W A T") lose their
	// dots, so also compare with digit and letter groups squashed.
	if squashLetters(squashDigits(a)) == squashLetters(squashDigits(b)) {
		return 1
	}
	ta := tokenSet(a)
	tb := tokenSet(b)
	inter := 0
	for t := range ta {
		if tb[t] {
			inter++
		}
	}
	if inter == 0 {
		return 0
	}
	dice := 2 * float64(inter) / float64(len(ta)+len(tb))
	// A number or Roman sequel token on one side only, or differing
	// between sides ("Blade Runner" vs "Blade Runner 2049", "Rocky" vs
	// "Rocky II"), usually means a different film: halve the similarity.
	if hasNumberToken(ta) != hasNumberToken(tb) || numberTokensDiffer(ta, tb) {
		dice *= 0.5
	}
	return dice
}

// reParenSuffix matches the disambiguators title databases append:
// a trailing "(2012)" year or "(US)" country. They are not part of
// the title a folder carries, and the year would otherwise read as a
// sequel number.
var reParenSuffix = regexp.MustCompile(`\s*\((?:(?:19|20)\d{2}|[A-Za-z]{2})\)\s*$`)

func stripDisambiguator(s string) string {
	for reParenSuffix.MatchString(s) {
		s = reParenSuffix.ReplaceAllString(s, "")
	}
	return s
}

// squashLetters joins runs of single-letter tokens: "s w a t" ->
// "swat", "chicago p d" -> "chicago pd".
func squashLetters(s string) string {
	fields := strings.Fields(s)
	out := fields[:0]
	singleRun := false // previous output token grew from single letters
	for _, f := range fields {
		if len(f) == 1 && singleRun {
			out[len(out)-1] += f
			continue
		}
		out = append(out, f)
		singleRun = len(f) == 1
	}
	return strings.Join(out, " ")
}

// squashDigits joins adjacent digit tokens: "3 10 to yuma" ->
// "310 to yuma".
func squashDigits(s string) string {
	fields := strings.Fields(s)
	out := fields[:0]
	for _, f := range fields {
		if len(out) > 0 && isDigits(f) && isDigits(out[len(out)-1]) {
			out[len(out)-1] += f
			continue
		}
		out = append(out, f)
	}
	return strings.Join(out, " ")
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func tokenSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, f := range strings.Fields(s) {
		out[f] = true
	}
	return out
}

func isNumberOrRoman(t string) bool {
	if _, err := strconv.Atoi(t); err == nil {
		return true
	}
	switch t {
	case "ii", "iii", "iv", "vi", "vii", "viii", "ix":
		return true
	}
	return false
}

func hasNumberToken(set map[string]bool) bool {
	for t := range set {
		if isNumberOrRoman(t) {
			return true
		}
	}
	return false
}

func numberTokensDiffer(a, b map[string]bool) bool {
	for t := range a {
		if isNumberOrRoman(t) && !b[t] {
			return true
		}
	}
	for t := range b {
		if isNumberOrRoman(t) && !a[t] {
			return true
		}
	}
	return false
}

// scoreCandidate combines title similarity, year and kind agreement.
// Weights: title 0.75, year 0.15, kind 0.10. An unknown year or kind
// on either side scores half its weight rather than failing.
func scoreCandidate(p parsedName, c Candidate) float64 {
	best := titleSimilarity(p.Title, c.Title)
	if c.OriginalTitle != "" {
		if s := titleSimilarity(p.Title, c.OriginalTitle); s > best {
			best = s
		}
	}
	for _, alt := range c.AltTitles {
		if s := titleSimilarity(p.Title, alt); s > best {
			best = s
		}
	}
	score := 0.75 * best

	switch {
	case p.Year == 0 || c.Year == 0:
		score += 0.075
	case p.Year == c.Year:
		score += 0.15
	case diff(p.Year, c.Year) == 1:
		score += 0.10
	default:
		// Both years known and well apart: a remake or a different
		// film with the same name. This must pull an exact title
		// match (0.75 + kind) below the bar.
		score -= 0.15
	}

	wantKind := "movie"
	if p.IsTV {
		wantKind = "tv"
	}
	switch {
	case c.Kind == "":
		score += 0.05
	case c.Kind == wantKind:
		score += 0.10
	default:
		// Explicit kind mismatch (movie vs tv) must never clear the bar.
		score -= 0.15
	}
	// A non-close title (e.g. a 4-word title differing in one content
	// word, Dice 0.75) must stay below ConfidenceBar so Needs a look
	// catches near-misses rather than matching the wrong title.
	if best < 0.80 && score > 0.78 {
		score = 0.78
	}
	if best < 0.6 && score > 0.75*best+0.05 {
		score = 0.75*best + 0.05
	}
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	return score
}

// TitleScore rates a search result before episode evidence is available.
func TitleScore(title string, year int, kind string, c Candidate) float64 {
	return scoreCandidate(parsedName{Title: title, Year: year, IsTV: kind == "tv"}, c)
}

func diff(a, b int) int {
	if a < b {
		return b - a
	}
	return a - b
}

type searchKey struct {
	query    string
	year     int
	kind     string
	season   int
	episodes string // comma-joined; episode evidence is scored per episode
	fileYear int
}

// Evidence adjustments for same-name ties. Existence is worth enough to
// clear the 0.05 tie gap on its own; a candidate that is known not to
// have the episode (or that first aired after the file's date) drops
// well below the bar. Popularity never plays a part.
const (
	episodeExistsBoost = 0.08
	episodeMissingDrop = 0.30
	filePredatesDrop   = 0.30
)

// applyEvidence adjusts scores with facts title text cannot give: a
// file cannot predate its title, and a show either has this season and
// episode or it does not. Unknown evidence changes nothing.
func (ix *index) applyEvidence(ctx context.Context, p parsedName, cands []Candidate) {
	for i := range cands {
		if p.FileYear > 0 && cands[i].Year > p.FileYear+1 {
			cands[i].Score -= filePredatesDrop
		}
		if cands[i].Score < ConfidenceBar || !p.IsTV || ix.opts.EpisodeChecker == nil || p.Season < 0 || len(p.Episodes) == 0 {
			continue
		}
		allExist, anyMissing := true, false
		for _, ep := range p.Episodes {
			exists, known := ix.opts.EpisodeChecker(ctx, cands[i].IDs, p.Season, ep)
			if !known {
				allExist = false
				continue
			}
			if !exists {
				anyMissing, allExist = true, false
			}
		}
		switch {
		case anyMissing:
			cands[i].Score -= episodeMissingDrop
		case allExist:
			cands[i].Score += episodeExistsBoost
		}
	}
	for i := range cands {
		cands[i].Score = max(0, min(1, cands[i].Score))
	}
}

// search runs the injected Searcher with per-call de-duplication, so
// 22 episodes of one show cost one search. Episode evidence depends on
// the season and episodes asked for, so those join the cache key; the
// Searcher's own cache still spares the network.
func (ix *index) search(ctx context.Context, p parsedName) ([]Candidate, error) {
	if ix.opts.Searcher == nil || p.Title == "" {
		return nil, nil
	}
	kind := "movie"
	if p.IsTV {
		kind = "tv"
	}
	key := searchKey{query: releaseparse.NormalizeTitle(p.Title), year: p.Year, kind: kind}
	if p.IsTV {
		key.season, key.fileYear = p.Season, p.FileYear
		eps := make([]string, len(p.Episodes))
		for i, ep := range p.Episodes {
			eps[i] = strconv.Itoa(ep)
		}
		key.episodes = strings.Join(eps, ",")
	} else {
		key.fileYear = p.FileYear
	}
	if cached, ok := ix.searchCache[key]; ok {
		return cached, nil
	}
	cands, err := ix.opts.Searcher.Search(ctx, p.Title, p.Year, kind)
	if err != nil {
		return nil, err
	}
	scored := make([]Candidate, 0, len(cands))
	for _, c := range cands {
		c.Score = scoreCandidate(p, c)
		scored = append(scored, c)
	}
	ix.applyEvidence(ctx, p, scored)
	sortCandidates(scored)
	if len(scored) > 3 {
		scored = scored[:3]
	}
	ix.searchCache[key] = scored
	return scored, nil
}

func sortCandidates(c []Candidate) {
	// Insertion sort: candidate lists are tiny.
	for i := 1; i < len(c); i++ {
		for j := i; j > 0 && c[j].Score > c[j-1].Score; j-- {
			c[j], c[j-1] = c[j-1], c[j]
		}
	}
}
