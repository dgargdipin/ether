package releaseparse

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasename"
)

// memoCorpus is every string literal in this package's and the resolver's
// tests: release names, file hints and titles the parser is tested with.
func memoCorpus(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, dir := range []string{".", "../resolver"} {
		matches, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	seen := map[string]bool{"": true}
	out := []string{""}
	fset := token.NewFileSet()
	for _, file := range files {
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err == nil && len(s) <= 300 && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
			return true
		})
	}
	if len(out) < 5000 {
		t.Fatalf("corpus has %d strings", len(out))
	}
	return out
}

// Uncached references: the bodies of EpisodeSeriesYear and
// IsNonVideoRelease before they read the memos.
func referenceEpisodeSeriesYear(name string, parsedYear int) int {
	normName := normalizeSpanishCapRange(name)
	spaced := spacify(normName)
	cut := -1
	consider := func(loc []int) {
		if loc != nil && loc[0] >= 0 && (cut < 0 || loc[0] < cut) {
			cut = loc[0]
		}
	}
	if ad, ok := parseAirDate(normName, spaced); ok {
		consider([]int{ad.spacedStart, ad.spacedEnd})
	}
	consider(reSE.FindStringIndex(spaced))
	consider(reSeasonAndEp.FindStringIndex(spaced))
	consider(reSeasonCourDashEp.FindStringIndex(spaced))
	consider(reSeasonDashEp.FindStringIndex(spaced))
	consider(reSeasonShortDashEp.FindStringIndex(spaced))
	consider(reOrdinalSeasonEp.FindStringIndex(spaced))
	consider(reXEpisode.FindStringIndex(spaced))
	consider(reBareEpisode.FindStringIndex(spaced))
	consider(reKoreanSeason.FindStringIndex(spaced))
	consider(reKoreanEpisode.FindStringIndex(spaced))
	consider(spanishEpisodeIndexWithRaw(name, spaced))
	consider(reSeasonOnly.FindStringIndex(spaced))
	consider(reSeasonWord.FindStringIndex(spaced))
	consider(reOrdinalSeasonWord.FindStringIndex(spaced))
	consider(reMiniseriesPart.FindStringIndex(spaced))
	consider(reRussianSeason.FindStringIndex(spaced))
	consider(reRussianSeasonSuffix.FindStringIndex(spaced))
	consider(reRussianEpisode.FindStringIndex(spaced))
	consider(reRussianEpisodeSuffix.FindStringIndex(spaced))
	if cut < 0 {
		return parsedYear
	}
	info := core.ReleaseInfo{}
	return parseYear(spaced[:cut], &info)
}

func referenceIsNonVideoRelease(name, fileName string, expectedTitles ...string) bool {
	if reBaitDoubleExt.MatchString(name) || releasename.IsExecutable(name) || IsBaitFile(fileName) {
		return true
	}
	if fileName != "" && nonVideoFileExts[trailingExt(cleanReleaseExtTarget(fileName))] && !hasVideoEvidence(fileName) {
		return true
	}
	if name != "" && nonVideoFileExts[trailingExt(cleanReleaseExtTarget(name))] && !hasVideoEvidence(name) {
		return true
	}
	if hasVideoEvidence(name) || (fileName != "" && hasVideoEvidence(fileName)) {
		return false
	}
	return hasNonVideoPayloadTag(name, expectedTitles) || hasNonVideoPayloadTag(fileName, expectedTitles)
}

func checkMemoMatches(s string) error {
	want := parseName(s)
	for range 2 { // a miss, then a hit
		if got := Parse(s); !reflect.DeepEqual(got, want) {
			return fmt.Errorf("Parse(%q) = %+v, uncached %+v", s, got, want)
		}
	}
	for _, py := range []int{0, 1999} {
		if got, want := EpisodeSeriesYear(s, py), referenceEpisodeSeriesYear(s, py); got != want {
			return fmt.Errorf("EpisodeSeriesYear(%q, %d) = %d, uncached %d", s, py, got, want)
		}
	}
	for _, c := range []struct {
		name, file string
		titles     []string
	}{
		{s, "", nil}, {"", s, nil}, {s, s + ".mkv", nil}, {s, "x.epub", nil}, {s, "", []string{"Soundtrack", "The Show"}},
	} {
		if got, want := IsNonVideoRelease(c.name, c.file, c.titles...), referenceIsNonVideoRelease(c.name, c.file, c.titles...); got != want {
			return fmt.Errorf("IsNonVideoRelease(%q, %q, %q) = %v, uncached %v", c.name, c.file, c.titles, got, want)
		}
	}
	return nil
}

func TestMemoMatchesUncached(t *testing.T) {
	for _, s := range memoCorpus(t) {
		if err := checkMemoMatches(s); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMemoMatchesUncachedConcurrently(t *testing.T) {
	corpus := memoCorpus(t)[:2000]
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Go(func() {
			for i := range corpus {
				// Each goroutine starts elsewhere so misses and hits interleave.
				if err := checkMemoMatches(corpus[(i+g*len(corpus)/8)%len(corpus)]); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// A caller that edits or appends to a parsed result must not change what
// the next caller gets.
func TestParseResultMutationDoesNotLeak(t *testing.T) {
	filled := map[string]bool{}
	mutate := func(p *[]int, name string) {
		if len(*p) > 0 {
			filled[name] = true
			(*p)[0] = -7
			*p = append((*p)[:0], -8, -9, -10)
		}
	}
	mutateS := func(p *[]string, name string) {
		if len(*p) > 0 {
			filled[name] = true
			(*p)[0] = "mutated"
			*p = append((*p)[:0], "a", "b", "c")
		}
	}
	for _, s := range memoCorpus(t) {
		info := Parse(s)
		mutate(&info.Seasons, "Seasons")
		mutate(&info.Episodes, "Episodes")
		mutate(&info.AbsoluteEpisodes, "AbsoluteEpisodes")
		mutateS(&info.Languages, "Languages")
		mutateS(&info.SubtitleLanguages, "SubtitleLanguages")
		if got, want := Parse(s), parseName(s); !reflect.DeepEqual(got, want) {
			t.Fatalf("Parse(%q) after a caller edited its result = %+v, want %+v", s, got, want)
		}
	}
	if len(filled) != 5 {
		t.Fatalf("corpus filled only %v", filled)
	}
	// Fail if core.ReleaseInfo gains a slice, map or pointer field that
	// cloneReleaseInfo does not copy.
	rt := reflect.TypeFor[core.ReleaseInfo]()
	for i := range rt.NumField() {
		f := rt.Field(i)
		switch f.Type.Kind() {
		case reflect.Bool, reflect.Int, reflect.String:
		case reflect.Slice:
			if !filled[f.Name] {
				t.Fatalf("core.ReleaseInfo.%s is a slice not cloned/tested by cloneReleaseInfo", f.Name)
			}
			if elem := f.Type.Elem().Kind(); elem != reflect.Int && elem != reflect.String {
				t.Fatalf("core.ReleaseInfo.%s has element kind %s; update cloneReleaseInfo", f.Name, elem)
			}
		default:
			t.Fatalf("core.ReleaseInfo.%s has kind %s; update cloneReleaseInfo", f.Name, f.Type.Kind())
		}
	}
}

func TestMemoKeysOnYearAndStaysBounded(t *testing.T) {
	c := newMemo[int]()
	c.put("name", 2026, 1)
	if v, ok := c.get("name", 2026); !ok || v != 1 {
		t.Fatalf("get = %d, %v", v, ok)
	}
	if _, ok := c.get("name", 2027); ok {
		t.Fatal("a value from last year was returned")
	}
	for i := range 3 * memoEntries {
		c.put(strconv.Itoa(i), 2026, i)
	}
	total := 0
	for i := range c.shards {
		total += len(c.shards[i].m)
	}
	if total > memoEntries || total < memoEntries/2 {
		t.Fatalf("memo holds %d entries, bound %d", total, memoEntries)
	}
}

func TestNameKindOfEmptyIsZero(t *testing.T) {
	if got := nameKindOf(""); got != (nameKind{}) {
		t.Fatalf("nameKindOf(\"\") = %+v, IsNonVideoRelease skips it as the zero value", got)
	}
}

func memoLen[V any](c *memo[V]) int {
	total := 0
	for i := range c.shards {
		c.shards[i].mu.Lock()
		total += len(c.shards[i].m)
		c.shards[i].mu.Unlock()
	}
	return total
}

func TestMemoizedStoresYearAndWholeKey(t *testing.T) {
	c := newMemo[byte]()
	last := func(s string) byte { return s[len(s)-1] }
	a, b := strings.Repeat("n", memoMaxKey-1)+"a", strings.Repeat("n", memoMaxKey-1)+"b"
	if memoized(c, a, last) != 'a' || memoized(c, b, last) != 'b' || memoized(c, a, last) != 'a' || memoized(c, b, last) != 'b' {
		t.Fatal("names differing only in their last byte shared an entry")
	}
	if n := memoLen(c); n != 2 {
		t.Fatalf("memo holds %d entries, want 2", n)
	}
	sh := c.shard(a)
	if e := sh.m[a]; e.year != time.Now().Year() {
		t.Fatalf("entry filed under %d, want the current year %d", e.year, time.Now().Year())
	}
}

func TestMemoizedSkipsLongNames(t *testing.T) {
	c := newMemo[int]()
	calls := 0
	f := func(string) int { calls++; return 7 }
	long := strings.Repeat("a", memoMaxKey+1)
	for range 2 {
		if got := memoized(c, long, f); got != 7 {
			t.Fatalf("over-long name: got %d, want 7", got)
		}
	}
	if calls != 2 {
		t.Fatalf("over-long name: calls = %d", calls)
	}
	if n := memoLen(c); n != 0 {
		t.Fatalf("over-long name stored %d entries", n)
	}
	if memoized(c, long[1:], f) != 7 || memoLen(c) != 1 {
		t.Fatal("a name of exactly the limit was not stored")
	}
}

func TestParseKeepsLongResultsOutOfMemo(t *testing.T) {
	var name strings.Builder
	name.WriteString("Long.Show")
	for r := range 4 {
		fmt.Fprintf(&name, ".S01E%02d-E%02d", r*30+1, r*30+30)
	}
	name.WriteString(".1080p.WEB-DL.x264-GRP")
	s := name.String()
	want := parseName(s)
	if len(want.Episodes) <= memoMaxParsedItems {
		t.Fatalf("fixture parses to %d episodes, want over %d", len(want.Episodes), memoMaxParsedItems)
	}
	if got := Parse(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("Parse = %+v, want %+v", got, want)
	}
	if _, ok := parsedNames.get(s, time.Now().Year()); ok {
		t.Fatal("a parse with more than memoMaxParsedItems slice items was stored")
	}
}
