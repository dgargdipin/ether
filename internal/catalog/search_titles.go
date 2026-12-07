package catalog

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Title search answers from an in-memory index of every movie and show name
// (title, original title and alternative titles), so a search never ranks
// the catalogue in SQL. The index finds candidates by word, by whole-title
// prefix and by spelling correction, and scores each one by relevance:
//
//	1.00  the exact title ("Up", "1917", "Spiderman" for Spider-Man)
//	0.96  the title give or take a leading article ("Office" -> The Office)
//	0.86  a title the query begins ("The Shawsh" -> The Shawshank Redemption)
//	0.80  the query's words at the start of the title, in order
//	0.76  every word in order, 0.72 in any order
//	0.50  the query inside a word (four letters or more)
//
// Each spelling correction costs 0.12 ("The Guilded Age" scores 0.88). A
// popularity prior worth up to 0.10 separates titles that match equally
// well, and lets a famous near-exact match pass an obscure exact one only
// when the two are close. Word order, punctuation, accents and spacing never
// matter ("spider man", "Spider-Man" and "spiderman" are one title).
//
// A search reads at most searchMaxCandidates titles and a bounded slice of
// the vocabulary, whatever the catalogue's size. The index is rebuilt in the
// background after catalogue writes; until the first build finishes, search
// falls back to the literal SQL match.

const (
	// searchIndexRefresh is the least time between rebuilds after the
	// catalogue changes; searchIndexMaxAge bounds staleness from writes this
	// node cannot see (another cluster node's sync).
	searchIndexRefresh = 10 * time.Minute
	searchIndexMaxAge  = time.Hour
	// searchIndexRetry spaces failed builds.
	searchIndexRetry = time.Minute
	// searchIndexFirstWait is how long a search waits for the first build.
	searchIndexFirstWait    = 250 * time.Millisecond
	searchIndexBuildTimeout = 5 * time.Minute

	// searchMaxCandidates bounds the titles one search scores.
	searchMaxCandidates = 800
	// searchPrefixScan bounds the names one whole-title prefix lookup reads.
	searchPrefixScan = 2048
	// searchPrefixWords bounds the vocabulary words a last-word prefix
	// expands to ("s" while typing).
	searchPrefixWords = 4096
	// searchNearPerWord bounds the spelling corrections tried per word.
	searchNearPerWord = 6
	// searchMaxNames bounds the names scored per title.
	searchMaxNames = 24
	// searchMaxQueryWords bounds the words of a query that are matched.
	searchMaxQueryWords = 12
	// searchFreshMax bounds the titles written since the last build that a
	// search scores one by one; older ones wait for the next build.
	searchFreshMax = 4096

	// searchConfident is a score that answers the search: the exact title,
	// or it give or take an article or one correction.
	searchConfident = 0.88
	// searchRemoteOnly scores a provider result whose names the catalogue
	// does not hold (TMDB matched an alias it alone knows).
	searchRemoteOnly = 0.3
)

// searchCorrectionCost is what one spelling correction costs a match;
// searchSuffixCost, less, one letter typed past the whole title.
const (
	searchCorrectionCost = 0.12
	searchSuffixCost     = 0.10
)

// searchAffinityBoost lifts a title the viewer has watched, started or
// rated (core.SearchAffinity) above equally good matches they do not know,
// as a PMS library holds the viewer's own titles; searchServerBoost, less,
// a title only someone else on this server knows (PMS's library is the
// household's). Both are less than the gap between the exact title and a
// title it begins, so they never bury the title the viewer typed.
const (
	searchAffinityBoost = 0.06
	searchServerBoost   = 0.04
)

// applySearchAffinity raises the scores of the titles in items the
// searching viewer knows.
func applySearchAffinity(ctx context.Context, items []core.Title) {
	defer core.MeasureSearch(ctx, "affinity")()
	fn := core.SearchAffinity(ctx)
	if fn == nil || len(items) == 0 {
		return
	}
	keys := make([]core.RatingKey, 0, len(items))
	for _, t := range items {
		if t.Type == core.TypeMovie || t.Type == core.TypeShow {
			keys = append(keys, t.Key)
		}
	}
	known := fn(ctx, keys)
	for i := range items {
		if items[i].SearchScore <= 0 {
			continue
		}
		switch known[items[i].Key] {
		case core.AffinityViewer:
			items[i].SearchScore += searchAffinityBoost
		case core.AffinityServer:
			items[i].SearchScore += searchServerBoost
		}
	}
}

type searchIndexState struct {
	ix atomic.Pointer[titleIndex]
	// fresh holds movies and shows written since the index's build began,
	// newest last, so a title is searchable as soon as it is stored.
	freshMu  sync.Mutex
	fresh    []freshTitle
	freshSeq uint64
	mu       sync.Mutex
	gen      uint64    // catalogue write generation the index reflects
	at       time.Time // when the last build finished
	next     time.Time // earliest next build after a failure
	building chan struct{}
}

// WarmSearch starts building the title search index in the background so
// the first search does not wait for it.
func (c *Catalog) WarmSearch(ctx context.Context) {
	_ = c.searchIndex(ctx, false)
}

// PrepareSearch loads the on-disk tail and publishes the local title index
// before the public listener begins serving search.
func (c *Catalog) PrepareSearch(ctx context.Context) error {
	if c.tail.dir != "" {
		c.tail.loadOnce.Do(c.loadNewestTail)
	}
	if c.searchIndex(ctx, false) != nil {
		return ctx.Err()
	}
	st := &c.searchIx
	st.mu.Lock()
	done := st.building
	st.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if st.ix.Load() == nil {
		return errors.New("catalogue title search index unavailable")
	}
	return ctx.Err()
}

// searchIndex returns the current index, starting a background rebuild when
// it is missing or stale. Only the very first build is waited for, and only
// briefly; a stale index is served while its successor builds.
func (c *Catalog) searchIndex(ctx context.Context, wait bool) *titleIndex {
	st := &c.searchIx
	ix := st.ix.Load()
	now := c.now()
	gen := c.writeGen.Load()
	st.mu.Lock()
	stale := ix == nil || (gen != st.gen && now.Sub(st.at) >= searchIndexRefresh) || now.Sub(st.at) >= searchIndexMaxAge
	if stale && st.building == nil && !now.Before(st.next) && c.beginBackground() {
		done := make(chan struct{})
		st.building = done
		go c.rebuildSearchIndex(gen, done)
	}
	building := st.building
	st.mu.Unlock()
	if ix != nil || building == nil || !wait {
		return ix
	}
	timer := time.NewTimer(searchIndexFirstWait)
	defer timer.Stop()
	select {
	case <-building:
	case <-timer.C:
	case <-ctx.Done():
	}
	return st.ix.Load()
}

// searchIndexBuilding reports whether an index build is running.
func (c *Catalog) searchIndexBuilding() bool {
	st := &c.searchIx
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.building != nil
}

func (c *Catalog) rebuildSearchIndex(gen uint64, done chan struct{}) {
	defer c.background.Done()
	st := &c.searchIx
	defer close(done)
	ctx, cancel := context.WithTimeout(context.Background(), searchIndexBuildTimeout)
	defer cancel()
	started := time.Now()
	st.freshMu.Lock()
	from := st.freshSeq
	st.freshMu.Unlock()
	ix, err := c.loadTitleIndex(ctx)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.building = nil
	if err != nil {
		st.next = c.now().Add(searchIndexRetry)
		c.log.Warn("catalog: build title search index", "err", err)
		return
	}
	st.ix.Store(ix)
	// Titles written before the build began are in it now.
	st.freshMu.Lock()
	st.fresh = slices.DeleteFunc(st.fresh, func(f freshTitle) bool { return f.seq <= from })
	st.freshMu.Unlock()
	st.gen, st.at = gen, c.now()
	c.log.Debug("catalog: title search index built", "titles", len(ix.keys), "words", ix.lx.size(), "took", time.Since(started))
}

// freshTitle is a movie or show written since the index's build began.
type freshTitle struct {
	seq   uint64
	key   int64
	kind  uint8
	pop   float64
	votes int
	year  int
	names [][]string // each name's word folds
}

// noteSearchWrites makes stored movies and shows searchable before the
// index's next build.
func (c *Catalog) noteSearchWrites(titles []core.Title) {
	st := &c.searchIx
	st.freshMu.Lock()
	defer st.freshMu.Unlock()
	for i := range titles {
		t := &titles[i]
		if (t.Type != core.TypeMovie && t.Type != core.TypeShow) || t.Adult {
			continue
		}
		st.freshSeq++
		f := freshTitle{seq: st.freshSeq, key: int64(t.Key), pop: t.Popularity, votes: t.VoteCount, year: t.Year}
		if t.Type == core.TypeShow {
			f.kind = titleKindShow
		}
		for _, name := range append([]string{t.Title, t.OriginalTitle}, t.AlternativeTitles...) {
			if w := searchWords(name); len(w) > 0 && len(f.names) < searchMaxNames {
				f.names = append(f.names, w)
			}
		}
		st.fresh = append(st.fresh, f)
	}
	if over := len(st.fresh) - searchFreshMax; over > 0 {
		st.fresh = slices.Delete(st.fresh, 0, over)
	}
}

// searchKeys is the index's (and the fresh titles') best n matches for q.
func (c *Catalog) searchKeys(ix *titleIndex, q searchQuery, wantMovie, wantShow bool, n int) ([]core.RatingKey, map[core.RatingKey]float64) {
	scores := map[core.RatingKey]float64{}
	var keys []core.RatingKey
	for _, h := range ix.search(q, wantMovie, wantShow, n) {
		k := core.RatingKey(ix.keys[h.title])
		scores[k] = h.score
		keys = append(keys, k)
	}
	st := &c.searchIx
	st.freshMu.Lock()
	fresh := st.fresh
	st.freshMu.Unlock()
	var scratch []int
	for i := range fresh {
		f := &fresh[i]
		if (f.kind == titleKindMovie && !wantMovie) || (f.kind == titleKindShow && !wantShow) {
			continue
		}
		best := 0.0
		for j, words := range f.names {
			sc := scoreName(q, words, &scratch)
			if q.yearless != nil {
				if ys := scoreName(*q.yearless, words, &scratch); ys > 0 {
					if f.year == q.year {
						ys += 0.03
					} else {
						ys -= 0.15
					}
					sc = max(sc, ys)
				}
			}
			if j > 0 {
				sc = altNameScore(sc)
			}
			best = max(best, sc)
		}
		if best <= 0 {
			continue
		}
		k := core.RatingKey(f.key)
		if _, ok := scores[k]; !ok {
			keys = append(keys, k)
		}
		scores[k] = best + popularityPrior(f.pop, f.votes)
	}
	sort.SliceStable(keys, func(i, j int) bool { return scores[keys[i]] > scores[keys[j]] })
	if len(keys) > n {
		for _, k := range keys[n:] {
			delete(scores, k)
		}
		keys = keys[:n]
	}
	return keys, scores
}

// titleIndex is the in-memory title search index. Titles are numbered most
// popular first, so every posting list, read in order, yields the most
// popular matches first.
type titleIndex struct {
	childShort shortChildIndex
	shortHeads map[string][]uint32
	lx         *searchLexicon
	keys       []int64
	kinds      []uint8 // titleKindMovie or titleKindShow
	pops       []float32
	votes      []uint32
	years      []uint16
	// Title i's names are names nameAt[i]..nameAt[i+1]-1; name n is
	// nameBlob[nameOff[n]:nameOff[n+1]], its words' folds joined by spaces.
	// The first name is the title itself.
	nameAt   []uint32
	nameOff  []uint32
	nameBlob string
	// postings: the titles holding lexicon word w are posts[postAt[w]:postAt[w+1]].
	postAt []uint32
	posts  []uint32
	// Every name's folds run together, and again without a leading article,
	// sorted, for exact and whole-title prefix lookups: entry e is
	// joinBlob[joinOff[e]:joinOff[e+1]] and belongs to title joinTitle[e].
	joinOff   []uint32
	joinTitle []uint32
	joinBlob  string
	// byKey is keys sorted, for holds (library index only; nil otherwise).
	byKey []int64
	// franchiseOf[i] is title i's franchise in franchises (folded words),
	// -1 for none; nil when no title belongs to one (the tail index).
	franchiseOf []int32
	franchises  []string
}

// holds reports whether the index has a title with key (false for an index
// built without byKey).
func (ix *titleIndex) holds(key int64) bool {
	_, ok := slices.BinarySearch(ix.byKey, key)
	return ok
}

const (
	titleKindMovie uint8 = iota
	titleKindShow
)

func (ix *titleIndex) name(n uint32) string { return ix.nameBlob[ix.nameOff[n]:ix.nameOff[n+1]] }

func (ix *titleIndex) join(e int) string { return ix.joinBlob[ix.joinOff[e]:ix.joinOff[e+1]] }

// loadTitleIndex reads every movie and show name. It reads key ranges in
// short statements (mirrorSnapshotChunk), never one whole-catalogue
// statement whose read snapshot would hold the WAL back, and orders the
// titles by popularity in Go.
func (c *Catalog) loadTitleIndex(ctx context.Context) (*titleIndex, error) {
	type entry struct {
		key        int64
		kind       uint8
		pop        float64
		votes      int
		year       int
		names      []string
		collection int64
		franchise  string
	}
	var titles []*entry
	at := map[int64]*entry{}
	for lo := int64(core.MovieKey(0)) - 1; ; {
		hi, done, err := titleChunkEnd(ctx, c.db, lo)
		if err != nil {
			return nil, err
		}
		rows, err := c.db.QueryContext(ctx, `SELECT key, type, title, original_title, popularity, vote_count, year, collection_id, collection_name FROM catalog_titles
			WHERE type IN ('movie','show') AND adult=0 AND key>? AND key<=? ORDER BY key`, lo, hi)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			e := &entry{}
			var typ, title, original string
			var collection sql.NullInt64
			var collectionName sql.NullString
			if err := rows.Scan(&e.key, &typ, &title, &original, &e.pop, &e.votes, &e.year, &collection, &collectionName); err != nil {
				rows.Close()
				return nil, err
			}
			if typ == string(core.TypeShow) {
				e.kind = titleKindShow
			} else if collection.Int64 > 0 {
				e.collection, e.franchise = collection.Int64, collectionName.String
			}
			e.names = []string{title}
			if original != "" && original != title {
				e.names = append(e.names, original)
			}
			at[e.key] = e
			titles = append(titles, e)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		// Names keep the order they were stored in (SQLite's rowid), as the
		// whole-table scan read them: the per-title name cap keeps the first.
		altOrder := ""
		if store.DialectOf(c.db) != store.Postgres {
			altOrder = " ORDER BY rowid"
		}
		alts, err := c.db.QueryContext(ctx, `SELECT key, title FROM catalog_alt_titles WHERE key>? AND key<=?`+altOrder, lo, hi)
		if err != nil {
			return nil, err
		}
		for alts.Next() {
			var key int64
			var title string
			if err := alts.Scan(&key, &title); err != nil {
				alts.Close()
				return nil, err
			}
			if e, ok := at[key]; ok && len(e.names) < searchMaxNames {
				e.names = append(e.names, title)
			}
		}
		err = alts.Err()
		alts.Close()
		if err != nil {
			return nil, err
		}
		if done {
			break
		}
		lo = hi
	}
	// A franchise (a TMDB collection of two or more films) names each of
	// its films: "james bond" is the Bond films, whose own titles never say
	// so. A title whose row lacks the collection's name takes it from
	// catalog_franchises.
	members := map[int64]int{}
	for _, e := range titles {
		if e.collection > 0 {
			members[e.collection]++
		}
	}
	names := map[int64]string{}
	if len(members) > 0 {
		rows, err := c.db.QueryContext(ctx, `SELECT collection_id, name FROM catalog_franchises WHERE member_count>=2`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				rows.Close()
				return nil, err
			}
			names[id] = name
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	for _, e := range titles {
		if e.collection == 0 || members[e.collection] < 2 {
			e.franchise = ""
			continue
		}
		if e.franchise == "" {
			e.franchise = names[e.collection]
		}
		e.franchise = franchiseSearchName(e.franchise)
	}
	sort.Slice(titles, func(i, j int) bool {
		if titles[i].pop != titles[j].pop {
			return titles[i].pop > titles[j].pop
		}
		return titles[i].key < titles[j].key
	})
	ix := &titleIndex{}
	for _, e := range titles {
		ix.keys = append(ix.keys, e.key)
		ix.kinds = append(ix.kinds, e.kind)
		ix.pops = append(ix.pops, float32(e.pop))
		ix.votes = append(ix.votes, uint32(max(0, e.votes)))
		ix.years = append(ix.years, uint16(max(0, min(e.year, math.MaxUint16))))
	}
	b := newTitleIndexBuilder()
	for _, e := range titles {
		b.add(e.names)
		b.addFranchise(e.franchise)
	}
	b.finish(ix)
	ix.byKey = slices.Clone(ix.keys)
	slices.Sort(ix.byKey)
	childShort, err := c.loadShortChildIndex(ctx)
	if err != nil {
		return nil, err
	}
	ix.childShort = childShort
	ix.buildShortHeads()
	return ix, nil
}

// titleIndexBuilder accumulates names in title order.
type titleIndexBuilder struct {
	lex      *lexiconBuilder
	words    [][]string // per title: every word key (with joined words' parts)
	nameAt   []uint32
	nameOff  []uint32
	nameBlob strings.Builder
	joins    []joinEntry
	// franchiseOf is each title's franchise (-1: none) in franchises.
	franchiseOf []int32
	franchises  []string
	franchiseAt map[string]int32
}

type joinEntry struct {
	s     string
	title uint32
}

func newTitleIndexBuilder() *titleIndexBuilder {
	return &titleIndexBuilder{lex: newLexiconBuilder()}
}

// add adds the next title's names, the title itself first.
func (b *titleIndexBuilder) add(names []string) {
	title := uint32(len(b.words))
	b.nameAt = append(b.nameAt, uint32(len(b.nameOff)))
	b.lex.addTitle(names...)
	var keys []string
	seenName := map[string]bool{}
	for _, name := range names {
		for _, w := range lexiconWords(name) {
			keys = append(keys, w.key)
		}
		words := searchWords(name)
		if len(words) == 0 {
			continue
		}
		folded := strings.Join(words, " ")
		if seenName[folded] {
			continue
		}
		seenName[folded] = true
		b.nameOff = append(b.nameOff, uint32(b.nameBlob.Len()))
		b.nameBlob.WriteString(folded)
		joined := strings.Join(words, "")
		b.joins = append(b.joins, joinEntry{joined, title})
		if len(words) > 1 && isSearchArticle(words[0]) {
			b.joins = append(b.joins, joinEntry{strings.Join(words[1:], ""), title})
		}
	}
	b.words = append(b.words, keys)
}

// addFranchise gives the title just added its franchise's name (folded
// words, see franchiseSearchName): its words find the title, and the name
// run together finds it by exact or whole-name prefix lookup.
func (b *titleIndexBuilder) addFranchise(name string) {
	title := len(b.words) - 1
	for len(b.franchiseOf) < title {
		b.franchiseOf = append(b.franchiseOf, -1)
	}
	if title < 0 || name == "" {
		b.franchiseOf = append(b.franchiseOf, -1)
		return
	}
	if b.franchiseAt == nil {
		b.franchiseAt = map[string]int32{}
	}
	id, ok := b.franchiseAt[name]
	if !ok {
		id = int32(len(b.franchises))
		b.franchiseAt[name] = id
		b.franchises = append(b.franchises, name)
	}
	b.franchiseOf = append(b.franchiseOf, id)
	b.lex.addNames(name)
	for _, w := range lexiconWords(name) {
		b.words[title] = append(b.words[title], w.key)
	}
	words := strings.Fields(name)
	b.joins = append(b.joins, joinEntry{strings.Join(words, ""), uint32(title)})
	if len(words) > 1 && isSearchArticle(words[0]) {
		b.joins = append(b.joins, joinEntry{strings.Join(words[1:], ""), uint32(title)})
	}
}

// franchiseSearchName is a TMDB collection's name as the index matches it:
// folded words, without the "Collection" TMDB appends to every name
// ("James Bond Collection" -> james bond).
func franchiseSearchName(name string) string {
	words := searchWords(name)
	if n := len(words); n > 1 && words[n-1] == "collection" {
		words = words[:n-1]
	}
	return strings.Join(words, " ")
}

func (b *titleIndexBuilder) finish(ix *titleIndex) {
	if len(b.franchises) > 0 {
		for len(b.franchiseOf) < len(b.words) {
			b.franchiseOf = append(b.franchiseOf, -1)
		}
		ix.franchiseOf, ix.franchises = b.franchiseOf, b.franchises
	}
	ix.lx = b.lex.build()
	ix.nameAt = append(b.nameAt, uint32(len(b.nameOff)))
	ix.nameOff = append(b.nameOff, uint32(b.nameBlob.Len()))
	ix.nameBlob = b.nameBlob.String()
	// Postings, counted then filled, each list in title order.
	counts := make([]uint32, ix.lx.size()+1)
	ids := make([][]int32, len(b.words))
	for t, keys := range b.words {
		seen := make(map[int32]bool, len(keys))
		for _, k := range keys {
			w := int32(ix.lx.find(k))
			if w < 0 || seen[w] {
				continue
			}
			seen[w] = true
			ids[t] = append(ids[t], w)
			counts[w+1]++
		}
	}
	for i := 1; i < len(counts); i++ {
		counts[i] += counts[i-1]
	}
	ix.postAt = counts
	ix.posts = make([]uint32, counts[len(counts)-1])
	fill := make([]uint32, len(counts))
	copy(fill, counts)
	for t, ws := range ids {
		for _, w := range ws {
			ix.posts[fill[w]] = uint32(t)
			fill[w]++
		}
	}
	sort.Slice(b.joins, func(i, j int) bool {
		if b.joins[i].s != b.joins[j].s {
			return b.joins[i].s < b.joins[j].s
		}
		return b.joins[i].title < b.joins[j].title
	})
	var jb strings.Builder
	ix.joinOff = make([]uint32, 0, len(b.joins)+1)
	ix.joinTitle = make([]uint32, 0, len(b.joins))
	for _, e := range b.joins {
		ix.joinOff = append(ix.joinOff, uint32(jb.Len()))
		jb.WriteString(e.s)
		ix.joinTitle = append(ix.joinTitle, e.title)
	}
	ix.joinOff = append(ix.joinOff, uint32(jb.Len()))
	ix.joinBlob = jb.String()
}

// searchWords is a name's or query's words as folds, joined words whole
// ("Spider-Man: No Way Home" -> spiderman no way home).
func searchWords(s string) []string {
	var out []string
	for _, field := range strings.FieldsFunc(s, isWordBreak) {
		field = strings.TrimFunc(field, func(r rune) bool { return !isWordRune(r) })
		if k := foldKey(field); k != "" {
			out = append(out, k)
		}
	}
	return out
}

func isSearchArticle(w string) bool { return w == "the" || w == "a" || w == "an" }

// isSearchFiller is a word a title may leave out or spell differently
// ("Fast and Furious" is Fast & Furious).
func isSearchFiller(w string) bool {
	return isSearchArticle(w) || w == "and" || w == "of" || w == "in"
}

// spellDistance is how many edits a word may be corrected by: none for
// short words and numbers (so "It", "Up" and "1917" stay as typed), one for
// words of four to six letters, two for longer ones.
func spellDistance(key string) int {
	n := utf8.RuneCountInString(key)
	if n < 4 || strings.IndexFunc(key, func(r rune) bool { return !unicode.IsDigit(r) }) < 0 {
		return 0
	}
	if n <= 6 {
		return 1
	}
	return 2
}

// searchQuery is a parsed search.
type searchQuery struct {
	words     []string
	runes     []rune // join as runes
	join      string // the words run together
	noArticle string // join without a leading article, or ""
	// A final four-digit year ("Dune 2021") is also tried as a filter.
	year     int
	yearless *searchQuery
	// relaxed: the retry of a query of two or more words that found
	// nothing ("fight clb", "the walking ded"): a three-letter word may be
	// corrected once too, and each word reads more corrections.
	relaxed      bool
	correctShort bool
}

// searchRelaxedNear is the corrections a relaxed query reads per word.
const searchRelaxedNear = 4 * searchNearPerWord

func isSequelWord(w string) bool {
	return strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) }) < 0 ||
		(len(w) <= 4 && strings.IndexFunc(w, func(r rune) bool { return r != 'i' && r != 'v' && r != 'x' }) < 0)
}

// searchRelaxedMax caps a relaxed match below searchConfident: it never
// answers a search alone, so TMDB's live search is still waited for.
const searchRelaxedMax = searchConfident - 0.02

// spell is how many edits q's word w may be corrected by.
func (q *searchQuery) spell(w string) int {
	d := spellDistance(w)
	if d == 0 && q.correctShort && utf8.RuneCountInString(w) == 3 && strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) }) >= 0 {
		return 1
	}
	return d
}

// relax is q's relaxed retry, or nil when q cannot be relaxed. A query
// that ends in a number or a roman numeral ("frozen 2", "rocky iv") is a
// sequel the library does not hold yet: TMDB answers it, not a correction.
func (q searchQuery) relax() *searchQuery {
	if q.relaxed || len(q.words) < 2 || isSequelWord(q.words[len(q.words)-1]) {
		return nil
	}
	r := q
	r.relaxed = true
	r.correctShort = true
	if q.yearless != nil {
		yl := *q.yearless
		yl.relaxed = true
		yl.correctShort = true
		r.yearless = &yl
	}
	return &r
}

func parseSearchQuery(query string) searchQuery {
	q := newSearchQuery(searchWords(query))
	if n := len(q.words); n > 1 {
		if y := searchYear(q.words[n-1]); y > 0 {
			yl := newSearchQuery(q.words[:n-1])
			q.year, q.yearless = y, &yl
		}
	}
	return q
}

func newSearchQuery(words []string) searchQuery {
	if len(words) > searchMaxQueryWords {
		words = words[:searchMaxQueryWords]
	}
	q := searchQuery{words: words, join: strings.Join(words, "")}
	q.runes = []rune(q.join)
	if len(words) > 1 && isSearchArticle(words[0]) {
		q.noArticle = strings.Join(words[1:], "")
	}
	return q
}

func searchYear(w string) int {
	if len(w) != 4 {
		return 0
	}
	y := 0
	for _, r := range w {
		if r < '0' || r > '9' {
			return 0
		}
		y = y*10 + int(r-'0')
	}
	if y < 1900 || y > 2099 {
		return 0
	}
	return y
}

// indexHit is a scored title.
type indexHit struct {
	title uint32
	score float64
}

// search returns up to n titles of the wanted kinds, best match first.
func (ix *titleIndex) search(q searchQuery, wantMovie, wantShow bool, n int) []indexHit {
	if len(q.words) == 0 || n <= 0 || (!wantMovie && !wantShow) {
		return nil
	}
	cands := ix.candidates(q, nil)
	if q.yearless != nil {
		cands = ix.candidates(*q.yearless, cands)
	}
	var scratch []int
	hits := make([]indexHit, 0, len(cands))
	for t := range cands {
		if k := ix.kinds[t]; (k == titleKindMovie && !wantMovie) || (k == titleKindShow && !wantShow) {
			continue
		}
		s := ix.scoreTitle(q, t, &scratch)
		if !q.relaxed {
			s = max(s, ix.franchiseScore(q, t, &scratch))
		}
		if q.relaxed {
			s = min(s, searchRelaxedMax)
		}
		if q.yearless != nil {
			ys := ix.scoreTitle(*q.yearless, t, &scratch)
			if ys > 0 {
				if int(ix.years[t]) == q.year {
					ys += 0.03
				} else {
					ys -= 0.15
				}
				s = max(s, ys)
			}
		}
		if s <= 0 {
			continue
		}
		hits = append(hits, indexHit{title: t, score: s + popularityPrior(float64(ix.pops[t]), int(ix.votes[t]))})
	}
	if len(hits) == 0 {
		if r := q.relax(); r != nil {
			return ix.search(*r, wantMovie, wantShow, n)
		}
	}
	ix.liftFranchise(q, hits, &scratch)
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].title < hits[j].title
	})
	if len(hits) > n {
		hits = hits[:n]
	}
	return hits
}

// searchFranchiseVotes is how many times the exact title's votes a title
// the query begins needs to rank above it, for a query of two or more
// words: "lord of the rings" is The Fellowship of the Ring (27k votes),
// not the 1978 film called The Lord of the Rings (1.1k); "big bang" is The
// Big Bang Theory (12.9k), not The Big Bang (152). The Godfather (21k)
// keeps "the godfather" from Part II (13k), Mad Max (1979, 5.5k) keeps
// "mad max" from Fury Road (23k).
const (
	searchFranchiseVotes    = 10
	searchFranchiseMinVotes = 1000
)

// liftFranchise ranks a title the query begins just above the exact
// titles when it has searchFranchiseVotes times the votes of every one.
func (ix *titleIndex) liftFranchise(q searchQuery, hits []indexHit, scratch *[]int) {
	content := 0
	for _, w := range q.words {
		if !isSearchFiller(w) {
			content++
		}
	}
	if content < 2 || q.relaxed || len(hits) < 2 {
		return
	}
	exactVotes, exactScore := uint32(0), 0.0
	for _, h := range hits {
		if words := strings.Fields(ix.name(ix.nameAt[h.title])); scoreName(q, words, scratch) >= 0.96 {
			exactVotes, exactScore = max(exactVotes, ix.votes[h.title]), max(exactScore, h.score)
		}
	}
	if exactScore == 0 {
		return
	}
	for i, h := range hits {
		v := ix.votes[h.title]
		if v < searchFranchiseMinVotes || v < searchFranchiseVotes*exactVotes || h.score >= exactScore {
			continue
		}
		if titleBegins(q, strings.Fields(ix.name(ix.nameAt[h.title]))) {
			// Above the exact titles, keeping these titles' own order.
			hits[i].score = exactScore + 0.001 + h.score*0.001
		}
	}
}

// titleBegins reports whether q begins words (a title's own name) on a
// word boundary, give or take a leading article, without being all of it.
func titleBegins(q searchQuery, words []string) bool {
	if len(words) == 0 || len(q.words) == 0 {
		return false
	}
	join := strings.Join(words, "")
	last := q.words[len(q.words)-1]
	n := len(q.runes)
	switch {
	case join == q.join:
		return false
	case strings.HasPrefix(join, q.join):
		return prefixScore(words, len(q.join)-len(last), last, 1, n) == 1
	case q.noArticle != "" && strings.HasPrefix(join, q.noArticle) && join != q.noArticle:
		return prefixScore(words, len(q.noArticle)-len(last), last, 1, n) == 1
	case len(words) > 1 && isSearchArticle(words[0]):
		na := strings.Join(words[1:], "")
		return na != q.join && strings.HasPrefix(na, q.join) && prefixScore(words[1:], len(q.join)-len(last), last, 1, n) == 1
	}
	return false
}

// popularityPrior is up to 0.10 for how well known a title is: mostly its
// TMDB vote count (lasting standing: "Noah" is the 2014 film, not a
// forgotten series of the same name; Fargo is the 1996 film, 9.6k votes,
// before the series, 3.5k, whatever this month's popularity says), a
// little its current popularity (what people are watching now). Both are
// log scales, topping out at about 40,000 votes and a popularity of 300.
// The long tail has no vote counts, so its prior is the popularity part
// alone: at most 0.006 below the Some bar (popularity 5).
const (
	priorPopWeight   = 0.02
	priorVoteWeight  = 0.08
	priorVoteDecades = 4.6 // log10(40,000)
)

func popularityPrior(pop float64, votes int) float64 {
	p := 0.0
	if pop > 0 {
		p += priorPopWeight * min(1, math.Log10(1+pop)/2.5)
	}
	if votes > 0 {
		p += priorVoteWeight * min(1, math.Log10(1+float64(votes))/priorVoteDecades)
	}
	return p
}

// candidates collects the titles a query could mean into into (allocated
// when nil): titles whose whole name the query is or begins, then titles
// holding every word (the last as a prefix), then the same with spelling
// corrections, most popular first, up to searchMaxCandidates.
func (ix *titleIndex) candidates(q searchQuery, into map[uint32]struct{}) map[uint32]struct{} {
	if into == nil {
		into = make(map[uint32]struct{}, 64)
	}
	if len(q.words) == 0 {
		return into
	}
	if head, ok := ix.shortHeads[q.join]; ok && len(q.words) == 1 {
		for _, title := range head {
			into[title] = struct{}{}
		}
		return into
	}
	ix.joinPrefix(q.join, into)
	if q.noArticle != "" {
		ix.joinPrefix(q.noArticle, into)
	}
	if len(into) >= searchMaxCandidates {
		return into
	}
	var literal, fuzzy []searchPostingGroup
	var optionalLit, optionalFuzzy []searchPostingGroup
	anyFuzzy := false
	for i, w := range q.words {
		last := i == len(q.words)-1
		lit := ix.wordPostings(w, last)
		fz := lit
		if d := q.spell(w); d > 0 {
			near := searchNearPerWord
			if q.relaxed {
				near = searchRelaxedNear
			}
			for _, m := range ix.lx.near(w, d, near) {
				fz = append(fz, ix.wordPosting(m.idx))
				anyFuzzy = true
			}
		}
		if (isSearchFiller(w) && len(q.words) > 1) || (last && q.relaxed && len(literal) > 0) {
			optionalLit, optionalFuzzy = append(optionalLit, lit), append(optionalFuzzy, fz)
			continue
		}
		literal, fuzzy = append(literal, lit), append(fuzzy, fz)
	}
	if len(literal) == 0 {
		literal, fuzzy = optionalLit, optionalFuzzy
	}
	collectSearchPostings(literal, into)
	if anyFuzzy {
		collectSearchPostings(fuzzy, into)
	}
	return into
}

// buildShortHeads materializes the same bounded candidates as the lexicon
// for common one- and two-character inputs. Keep at most 4 MiB of ordinals
// per index. Other scripts still use the full title matcher.
func (ix *titleIndex) buildShortHeads() {
	const keys = "abcdefghijklmnopqrstuvwxyz0123456789"
	const maxOrdinals = 1 << 20
	heads := make(map[string][]uint32, len(keys)*(len(keys)+1))
	used := 0
	for i := range len(keys) {
		for j := -1; j < len(keys); j++ {
			prefix := keys[i : i+1]
			if j >= 0 {
				prefix += keys[j : j+1]
			}
			candidates := ix.candidates(parseSearchQuery(prefix), nil)
			if used+len(candidates) <= maxOrdinals {
				heads[prefix] = slices.Sorted(maps.Keys(candidates))
				used += len(candidates)
			}
		}
	}
	ix.shortHeads = heads
}

// joinPrefix adds the titles of names that run together to begin with
// prefix. When more names begin with it than one lookup reads, only those
// equal to it are added (popular prefix matches come from the word index).
func (ix *titleIndex) joinPrefix(prefix string, into map[uint32]struct{}) {
	if prefix == "" {
		return
	}
	n := len(ix.joinTitle)
	lo := sort.Search(n, func(e int) bool { return ix.join(e) >= prefix })
	hi := lo
	for hi < n && hi-lo < searchPrefixScan && strings.HasPrefix(ix.join(hi), prefix) {
		hi++
	}
	if hi-lo == searchPrefixScan {
		for e := lo; e < n && len(into) < searchMaxCandidates && ix.join(e) == prefix; e++ {
			into[ix.joinTitle[e]] = struct{}{}
		}
		return
	}
	for e := lo; e < hi; e++ {
		into[ix.joinTitle[e]] = struct{}{}
	}
}

// wordPostings lists the exact word's postings or the bounded vocabulary
// range that can complete the last word.
func (ix *titleIndex) wordPostings(w string, prefix bool) searchPostingGroup {
	if !prefix {
		if i := ix.lx.find(w); i >= 0 {
			return searchPostingGroup{ix.wordPosting(i)}
		}
		return nil
	}
	var group searchPostingGroup
	n := ix.lx.size()
	i := sort.Search(n, func(i int) bool { return ix.lx.key(i) >= w })
	for read := 0; i < n && read < searchPrefixWords && strings.HasPrefix(ix.lx.key(i), w); i, read = i+1, read+1 {
		group = append(group, ix.wordPosting(i))
	}
	return group
}

func (ix *titleIndex) wordPosting(word int) []uint32 {
	return ix.posts[ix.postAt[word]:ix.postAt[word+1]]
}

func (ix *titleIndex) scoreTitle(q searchQuery, t uint32, scratch *[]int) float64 {
	best := 0.0
	for n := ix.nameAt[t]; n < ix.nameAt[t+1]; n++ {
		s := scoreName(q, strings.Fields(ix.name(n)), scratch)
		if n != ix.nameAt[t] {
			s = altNameScore(s)
		}
		best = max(best, s)
	}
	return best
}

// searchFranchiseScore is the relevance of a film whose franchise the
// query names ("james bond" -> Dr. No ... No Time to Die): below the exact
// title (1.00) and its article form (0.96), above the filmography of a
// person of that name (core people matches top out at 0.956) and every
// partial title match. The popularity prior then orders the films, so the
// famous ones lead and an obscure film called exactly "James Bond" does not
// outrank the franchise.
const searchFranchiseScore = 0.958

// franchiseScore is title t's relevance through its franchise's name: in
// full for the name itself, give or take an article or one correction, and
// discounted for a whole-name prefix while the viewer is still typing
// ("james bo"). Loose word matches ("bond") do not count: a franchise is
// many titles, and a single word would flood the results.
func (ix *titleIndex) franchiseScore(q searchQuery, t uint32, scratch *[]int) float64 {
	if int(t) >= len(ix.franchiseOf) || ix.franchiseOf[t] < 0 {
		return 0
	}
	s := scoreName(q, strings.Fields(ix.franchises[ix.franchiseOf[t]]), scratch)
	switch {
	case s >= searchConfident:
		return searchFranchiseScore - (1-min(s, 1))*0.1
	case s >= 0.86:
		return s * 0.97
	}
	return 0
}

// altNameScore discounts a match on a title's other name (an original or
// alternative title): slightly when the query is that name, more when it
// only begins or resembles it, since alternative names are many and mostly
// foreign.
func altNameScore(s float64) float64 {
	if s >= 0.96 {
		return s * 0.97
	}
	return s * 0.88
}

// scoreSearchText scores a title outside the index (a provider result or
// a season or episode) by its title and original title, with the
// popularity prior; 0 when neither matches.
func scoreSearchText(q searchQuery, t *core.Title) float64 {
	var scratch []int
	s := scoreName(q, searchWords(t.Title), &scratch)
	if t.OriginalTitle != "" && t.OriginalTitle != t.Title {
		s = max(s, altNameScore(scoreName(q, searchWords(t.OriginalTitle), &scratch)))
	}
	if q.yearless != nil {
		ys := scoreName(*q.yearless, searchWords(t.Title), &scratch)
		if ys > 0 {
			if t.Year == q.year {
				ys += 0.03
			} else {
				ys -= 0.15
			}
			s = max(s, ys)
		}
	}
	if s <= 0 {
		return 0
	}
	return s + popularityPrior(t.Popularity, t.VoteCount)
}

// MultiTermTitleMatch returns the catalogue's title matcher for a multi-word
// query. It uses the same spelling, prefix, article and year handling as
// the index, without its relaxed fallback for an unmatched last word.
func MultiTermTitleMatch(query string) func(core.Title) bool {
	q := parseSearchQuery(query)
	if len(q.words) < 2 {
		return nil
	}
	q.correctShort = true
	if q.yearless != nil {
		q.yearless.correctShort = true
	}
	var scratch []int
	return func(t core.Title) bool {
		for _, name := range [...]string{t.Title, t.OriginalTitle} {
			words := searchWords(name)
			if scoreName(q, words, &scratch) > 0 ||
				(q.yearless != nil && t.Year == q.year && scoreName(*q.yearless, words, &scratch) > 0) {
				return true
			}
		}
		return false
	}
}

// scoreName scores q against one name's word folds (see the table above).
func scoreName(q searchQuery, words []string, scratch *[]int) float64 {
	if len(words) == 0 || len(q.words) == 0 {
		return 0
	}
	join := strings.Join(words, "")
	last := q.words[len(q.words)-1]
	// The same letters are the title, whatever its spacing and punctuation
	// ("spider man" is Spider-Man), unless the query ends in a fragment
	// still being typed: "toy s" is not Toys, "the r" is not R.
	whole := len(q.words) == 1 || len(last) >= 3
	if join == q.join && (whole || slices.Equal(words, q.words)) {
		return 1
	}
	best := 0.0
	noArticle := ""
	if len(words) > 1 && isSearchArticle(words[0]) {
		noArticle = strings.Join(words[1:], "")
	}
	if whole && ((q.noArticle != "" && (q.noArticle == join || q.noArticle == noArticle)) || (noArticle != "" && noArticle == q.join)) {
		return 0.96
	}
	switch {
	case strings.HasPrefix(join, q.join) && join != q.join:
		best = prefixScore(words, len(q.join)-len(last), last, 0.86, len(q.runes))
	case q.noArticle != "" && strings.HasPrefix(join, q.noArticle):
		// The viewer typed an article the title does not have.
		best = prefixScore(words, len(q.noArticle)-len(last), last, 0.78, len(q.runes))
	case noArticle != "" && strings.HasPrefix(noArticle, q.join):
		best = prefixScore(words[1:], len(q.join)-len(last), last, 0.84, len(q.runes))
	}
	// Misspelt whole titles and title beginnings.
	if d := spellDistance(q.join); d > 0 {
		jr := []rune(join)
		for _, cand := range []struct {
			r    []rune
			base float64
		}{{jr, 1}, {[]rune(noArticle), 0.96}} {
			if len(cand.r) == 0 {
				continue
			}
			if e := editDistance(q.runes, cand.r, d, scratch); e > 0 && e <= d {
				cost := searchCorrectionCost * float64(e)
				if e == 1 && len(q.runes) == len(cand.r)+1 && slices.Equal(q.runes[:len(cand.r)], cand.r) {
					// The title and one letter more: a plural, a
					// romanised ending ("Ringu" is Ring), an extra key.
					cost = searchSuffixCost
				}
				best = max(best, cand.base-cost)
			}
			// A misspelt beginning: within the title's first word for a
			// one-word query (so "event" does not begin "even though"),
			// anywhere for a longer one.
			first := len([]rune(words[0]))
			if cand.base < 1 && len(words) > 1 {
				first = len([]rune(words[1]))
			}
			if len(q.runes) >= 5 {
				for l := len(q.runes) - d; l <= len(q.runes)+d; l++ {
					if l <= 0 || l >= len(cand.r) || (len(q.words) == 1 && l > first) {
						continue
					}
					if e := editDistance(q.runes, cand.r[:l], d, scratch); e > 0 && e <= d {
						best = max(best, 0.86*cand.base-searchCorrectionCost*float64(e))
					}
				}
			}
		}
	}
	if best >= 0.86 {
		return best
	}
	best = max(best, scoreWords(q, words, scratch))
	if best == 0 && len(q.runes) >= 4 && strings.Contains(join, q.join) {
		best = 0.5
	}
	return best
}

// prefixScore scores a name the query begins (run together). It is a
// title prefix (score) when the query's words fall on the name's words, the
// last perhaps still being typed ("the shawsh"); a query that runs across
// words ("spidermannoway") scores lower, and a short one ("event" in
// "even tot hier") not at all.
func prefixScore(words []string, before int, last string, score float64, queryRunes int) float64 {
	n := 0
	for i, w := range words {
		if n == before {
			if strings.HasPrefix(w, last) {
				return score
			}
			break
		}
		n += len(w)
		if n > before || i == len(words)-1 {
			break
		}
	}
	if queryRunes >= 6 {
		return score - 0.12
	}
	return 0
}

// scoreWords matches each query word to a different name word: the same
// word, a word it begins (free for the last query word, which may still be
// being typed), or a correction. Filler words may go unmatched.
func scoreWords(q searchQuery, words []string, scratch *[]int) float64 {
	qw := q.words
	if len(words) > 64 {
		words = words[:64]
	}
	var used uint64
	positions := make([]int, 0, len(qw))
	penalty := 0.0
	for i, w := range qw {
		last := i == len(qw)-1
		bestJ, bestC := -1, math.Inf(1)
		d := q.spell(w)
		wr := []rune(w)
		for j, x := range words {
			if used&(1<<j) != 0 {
				continue
			}
			c := math.Inf(1)
			switch {
			case x == w:
				c = 0
			case strings.HasPrefix(x, w):
				c = 0.03
				if last {
					c = 0
				}
			case d > 0:
				xr := []rune(x)
				if e := editDistance(wr, xr, d, scratch); e <= d {
					c = searchCorrectionCost * float64(e)
				} else if last && len(xr) > len(wr) {
					if e := editDistance(wr, xr[:len(wr)], d, scratch); e <= d {
						c = searchCorrectionCost * float64(e)
					}
				}
			}
			// Prefer the earliest unused word after the last match, so
			// order is kept when a word repeats.
			if c < bestC || (c == bestC && bestJ >= 0 && len(positions) > 0 && bestJ < positions[len(positions)-1] && j > positions[len(positions)-1]) {
				bestJ, bestC = j, c
			}
		}
		if bestJ < 0 {
			if isSearchFiller(w) && len(qw) > 1 {
				penalty += 0.02
				continue
			}
			if last && q.relaxed && len(positions) > 0 {
				// Unmatched as two corrections would cost.
				penalty += 2 * searchCorrectionCost
				continue
			}
			return 0
		}
		used |= 1 << bestJ
		positions = append(positions, bestJ)
		penalty += bestC
	}
	if len(positions) == 0 {
		return 0
	}
	inOrder, fromStart := true, true
	start := 0
	if isSearchArticle(words[0]) && positions[0] == 1 {
		start = 1
	}
	for i, p := range positions {
		if i > 0 && p <= positions[i-1] {
			inOrder = false
		}
		if p != start+i {
			fromStart = false
		}
	}
	base := 0.72
	switch {
	case inOrder && fromStart:
		base = 0.80
	case inOrder:
		base = 0.76
	}
	base -= min(0.1, 0.015*float64(len(words)-len(positions)))
	return base - penalty
}
