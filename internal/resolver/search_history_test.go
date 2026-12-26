package resolver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

// historyTestTime is when test searches happened: an hour ago, so the real
// clock's age limit never expires them.
var historyTestTime = time.Now().Add(-time.Hour).Truncate(time.Second)

// searchTrace is a decision over n candidates: the first is the winner and
// every seventh has a copy from another source, its own candidate grouped
// under it as the same release.
func searchTrace(key core.RatingKey, n int) Trace {
	tr := Trace{At: historyTestTime, TitleKey: key, TitleName: "The Signal"}
	if key.Kind() == core.KindEpisode {
		tr.ShowKey = key.Parent().Parent()
	}
	for i := range n {
		name := fmt.Sprintf("The.Signal.S01E01.1080p.WEB-DL.x264-G%04d", i)
		tr.Candidates = append(tr.Candidates, CandidateTrace{ReleaseID: fmt.Sprintf("r%04d", i), Name: name,
			Indexer: "geek", IndexerID: "geek", Size: int64(1+i) << 20, Height: 1080, Score: float64(n - i)})
		lead := candidate{trace: len(tr.Candidates) - 1}
		if i%7 == 3 {
			tr.Candidates = append(tr.Candidates, CandidateTrace{ReleaseID: fmt.Sprintf("d%04d", i), Name: name,
				Indexer: "slug", IndexerID: "slug", Size: int64(1+i) << 20, Height: 1080})
			lead.fallbacks = []candidate{{trace: len(tr.Candidates) - 1}}
		}
		tr.ranked = append(tr.ranked, lead)
	}
	if n > 0 {
		tr.Winner = tr.Candidates[0].ReleaseID
	}
	return tr
}

func storedSearch(t *testing.T, svc *Service, id int64) []SearchCandidate {
	t.Helper()
	rows, err := svc.HistorySearch(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// Sequence -> required result for the stored search, on SQLite and (with
// ETHER_TEST_POSTGRES) PostgreSQL.
func TestStoredSearchRoundTrip(t *testing.T) {
	for _, n := range []int{1, 50, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
			defer svc.Close()
			key := core.EpisodeKey(77, 1, 1)
			svc.queueHistory(searchTrace(key, n), nil)
			if err := svc.flushBookkeeping(ctx); err != nil {
				t.Fatal(err)
			}
			items, total, err := svc.History(ctx, HistoryFilter{ShowKey: key.Parent().Parent()})
			if err != nil || total != 1 || len(items) != 1 {
				t.Fatalf("show listing %+v total=%d err=%v", items, total, err)
			}
			dups := 0
			for i := range n {
				if i%7 == 3 {
					dups++
				}
			}
			h := items[0]
			if !h.SearchStored || h.StoredCandidates != n+dups || h.Candidates != n+dups || h.ShowKey != key.Parent().Parent() || h.Background {
				t.Fatalf("listed record %+v", h)
			}
			entry, err := svc.HistoryEntry(ctx, h.ID)
			if err != nil || entry.Trace == nil || len(entry.Trace.Candidates) != min(n+dups, maxTraceCandidates) {
				t.Fatalf("trace column changed: %+v %v", entry.Trace, err)
			}
			rows := storedSearch(t, svc, h.ID)
			if len(rows) != n+dups {
				t.Fatalf("stored %d rows, want %d", len(rows), n+dups)
			}
			if rows[0].ReleaseID != "r0000" || rows[0].Disposition != DispositionPicked {
				t.Fatalf("first row %+v", rows[0])
			}
			primary := 0
			for i, r := range rows {
				if r.DuplicateOf == 0 {
					want := DispositionLowerRanked
					if primary == 0 {
						want = DispositionPicked
					}
					if r.ReleaseID != fmt.Sprintf("r%04d", primary) || r.Disposition != want || r.Rank != primary+1 {
						t.Fatalf("row %d = %+v", i, r)
					}
					primary++
					continue
				}
				parent := rows[r.DuplicateOf-1]
				if r.Disposition != DispositionDuplicate || parent.Name != r.Name || r.IndexerID != "slug" || parent.IndexerID != "geek" {
					t.Fatalf("duplicate row %d = %+v of %+v", i, r, parent)
				}
			}
		})
	}
}

// Rows written before full search history, as an older binary writes them,
// still list and open, and say that no search was stored.
func TestHistoryLegacyRowsStillRead(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	tr := searchTrace(core.MovieKey(603), 3)
	raw, _ := json.Marshal(tr)
	if _, err := db.ExecContext(ctx, `INSERT INTO resolver_history(resolved_at, rating_key, title_name, profile, release_id, release_name, indexer, size, error, failover, pinned, candidates, trace)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, time.Now().Unix(), int64(tr.TitleKey), "The Signal", "1080p", tr.Winner, "", "geek", 1, "", 0, 0, 3, string(raw)); err != nil {
		t.Fatal(err)
	}
	items, total, err := svc.History(ctx, HistoryFilter{})
	if err != nil || total != 1 || items[0].SearchStored || items[0].StoredCandidates != 0 || items[0].Candidates != 3 {
		t.Fatalf("legacy listing %+v total=%d err=%v", items, total, err)
	}
	entry, err := svc.HistoryEntry(ctx, items[0].ID)
	if err != nil || entry.Trace == nil || len(entry.Trace.Candidates) != 3 {
		t.Fatalf("legacy entry %+v err=%v", entry, err)
	}
	if rows := storedSearch(t, svc, items[0].ID); rows != nil {
		t.Fatalf("legacy row has a stored search: %+v", rows)
	}
	h := svc.ConsoleHandler(ConsoleDeps{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/history/%d?candidates=all", items[0].ID), nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"searchStored":false`) || strings.Contains(rec.Body.String(), `"search":`) {
		t.Fatalf("legacy API %d %s", rec.Code, rec.Body.String())
	}
}

// Background searches keep one row per title, replaced by the next one;
// foreground searches append. Old readers see foreground rows only.
func TestBackgroundSearchKeepsOneRowPerTitle(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	a, b := core.MovieKey(603), core.MovieKey(604)
	queue := func(key core.RatingKey, background bool, winner int) {
		tr := searchTrace(key, 5)
		tr.Speculative, tr.Winner = background, fmt.Sprintf("r%04d", winner)
		svc.queueHistory(tr, nil)
		if err := svc.flushBookkeeping(ctx); err != nil {
			t.Fatal(err)
		}
	}
	queue(a, true, 0)
	queue(a, false, 1)
	queue(a, true, 2)
	queue(b, true, 3)
	queue(a, true, 4)
	queue(a, false, 1)
	items, total, err := svc.History(ctx, HistoryFilter{})
	if err != nil || total != 2 || items[0].Background || items[1].Background {
		t.Fatalf("default listing %+v total=%d err=%v", items, total, err)
	}
	items, total, err = svc.History(ctx, HistoryFilter{TitleKey: a, Background: true})
	if err != nil || total != 3 {
		t.Fatalf("title listing with background %+v total=%d err=%v", items, total, err)
	}
	var background []HistoryRecord
	for _, h := range items {
		if h.Background {
			background = append(background, h)
		}
	}
	if len(background) != 1 || background[0].ReleaseID != "r0004" || !background[0].SearchStored {
		t.Fatalf("background rows for the title: %+v", background)
	}
	var rows, searches int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM resolver_history`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM resolver_history_candidates`).Scan(&searches); err != nil {
		t.Fatal(err)
	}
	if rows != 4 || searches != 4 {
		t.Fatalf("%d rows and %d stored searches, want 4 and 4 (replaced searches removed)", rows, searches)
	}
	if got := svc.lastSearchedTrace(ctx, a, historyTestTime.Add(24*time.Hour)); got == nil || got.Speculative || got.Winner != "r0001" {
		t.Fatalf("support capture did not read the latest foreground search: %+v", got)
	}
	// Past the age limit, foreground rows go and each title keeps its
	// background row.
	later := historyTestTime.Add(100 * 24 * time.Hour)
	svc.now = func() time.Time { return later }
	tr := searchTrace(b, 5)
	tr.At = later
	svc.queueHistory(tr, nil)
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	items, _, err = svc.History(ctx, HistoryFilter{Background: true})
	var kept []string
	for _, h := range items {
		kept = append(kept, fmt.Sprintf("%d/%t", h.TitleKey, h.Background))
	}
	if err != nil || fmt.Sprint(kept) != fmt.Sprintf("[%d/false %d/true %d/true]", b, a, b) {
		t.Fatalf("after the age limit: %v %v", kept, err)
	}
}

// Each disposition comes from a decision the resolver recorded; a row whose
// fate was not recorded says so instead of guessing.
func TestSearchDispositions(t *testing.T) {
	grabErr := errors.New("nzb fetch: indexer answered 502")
	cases := []struct {
		name  string
		trace Trace
		c     CandidateTrace
		rank  int
		want  string
	}{
		{"winner", Trace{Winner: "w"}, CandidateTrace{ReleaseID: "w"}, 2, DispositionPicked},
		{"failover exclusion", Trace{Winner: "w"}, CandidateTrace{Rejected: true, Reason: "excluded (already tried)"}, 0, DispositionExcludedFailover},
		{"validation budget", Trace{}, CandidateTrace{Attempted: true, err: errHealthBudget}, 0, DispositionSkippedBudget},
		{"grab failed within one clock tick", Trace{}, CandidateTrace{Attempted: true, Rejected: true, grabAttempted: true, err: grabErr, Reason: grabErr.Error()}, 0, DispositionFailedGrab},
		{"health failed", Trace{}, CandidateTrace{Attempted: true, Rejected: true, HealthChecked: true, Reason: "health: unhealthy"}, 0, DispositionFailedHealth},
		{"health error after grab", Trace{}, CandidateTrace{Attempted: true, Rejected: true, grabAttempted: true, HealthChecked: true, err: core.ErrArticleMissing}, 0, DispositionFailedHealth},
		{"marked bad", Trace{}, CandidateTrace{Rejected: true, Reason: "marked bad: missing articles"}, 0, DispositionKnownBad},
		{"owner block", Trace{}, CandidateTrace{Rejected: true, Reason: "Blocked for this title by the owner"}, 0, DispositionKnownBad},
		{"recent failure", Trace{}, CandidateTrace{Rejected: true, Reason: "source recently failed health check; retrying later"}, 0, DispositionKnownBad},
		{"policy", Trace{}, CandidateTrace{Rejected: true, Reason: "cam not allowed"}, 0, DispositionRejectedPolicy},
		{"ranked below the winner", Trace{Winner: "w"}, CandidateTrace{}, 3, DispositionLowerRanked},
		{"rank not recorded", Trace{Winner: "w"}, CandidateTrace{}, 0, DispositionNotPicked},
		{"checked, another picked", Trace{Winner: "w"}, CandidateTrace{Attempted: true, HealthChecked: true, Healthy: true}, 0, DispositionNotPicked},
		{"limit reached, no winner", Trace{Outcome: core.AttemptOutcome{Code: "more_candidates"}}, CandidateTrace{}, 0, DispositionSkippedBudget},
		{"deadline, no winner", Trace{Outcome: core.AttemptOutcome{Code: "timeout"}}, CandidateTrace{}, 0, DispositionSkippedBudget},
		{"cancelled when another won", Trace{Winner: "w"}, CandidateTrace{Attempted: true, Rejected: true, grabAttempted: true, err: fmt.Errorf("health: %w", context.Canceled)}, 2, DispositionSuperseded},
		{"cancelled, nothing won", Trace{}, CandidateTrace{Attempted: true, Rejected: true, HealthChecked: true, err: context.Canceled}, 0, DispositionNotPicked},
		{"nothing recorded", Trace{}, CandidateTrace{}, 0, DispositionNotTried},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := tc.trace
			tr.Candidates = []CandidateTrace{tc.c, {ReleaseID: "w"}}
			tr.ranked = make([]candidate, max(1, tc.rank))
			for i := range tr.ranked {
				tr.ranked[i].trace = -1
			}
			tr.ranked[0].trace = 1 // the winner was offered first
			if tc.rank > 1 {
				tr.ranked[tc.rank-1].trace = 0
			}
			recordCandidateOutcomes(&tr)
			got := searchCandidates(tr)
			if got[0].Disposition != tc.want {
				t.Fatalf("disposition %q, want %q (outcome %+v)", got[0].Disposition, tc.want, tr.Candidates[0].Outcome)
			}
		})
	}
}

// linkStripper is an enabled indexer ("geek") that strips its own query key
// from links it issued, as the indexer manager does, and leaves anything it
// does not recognise alone.
type linkStripper struct{ fakeIndexer }

func (l *linkStripper) EnabledIndexers() []core.IndexerSearchStatus {
	return []core.IndexerSearchStatus{{IndexerID: "geek", Indexer: "geek"}}
}

func (l *linkStripper) EnabledIndexerStatuses(string) []core.IndexerSearchStatus {
	return l.EnabledIndexers()
}

func (l *linkStripper) StripLinkAuth(r core.Release) core.Release {
	if u, err := url.Parse(r.NZBURL); err == nil && r.IndexerID == "geek" && u.Host == "geek.example" {
		q := u.Query()
		q.Del("apikey")
		u.RawQuery = q.Encode()
		r.NZBURL = u.String()
	}
	return r
}

// No download link, credential, signed link, token or response body reaches a
// stored search, even from a known, enabled indexer; a plain GUID does.
func TestStoredSearchKeepsNoSecrets(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&linkStripper{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	usenet := func(id, link, guid string) core.Release {
		return core.Release{ID: id, GUID: guid, Name: id + ".1080p-G", IndexerID: "geek", Indexer: "geek", Protocol: core.ProtocolUsenet, NZBURL: link}
	}
	releases := []core.Release{
		usenet("query-key", "https://geek.example/api?t=get&id=1&apikey=QUERYKEY1", "plainguid1"),
		usenet("path-key", "https://geek.example/getnzb/PATHKEY2/2.nzb", "https://geek.example/details/2?apikey=GUIDKEY2"),
		usenet("signed", "https://bucket.files.example/3.nzb?X-Amz-Credential=CRED3&X-Amz-Signature=SIGNED3", "https://geek.example/GUIDPATH3/3"),
		usenet("userinfo", "https://user:USERPASS4@geek.example/api?t=get&id=4", "user:GUIDPASS4@4"),
		{ID: "torrent", Name: "T.1080p-G", IndexerID: "geek", Protocol: core.ProtocolTorrent, InfoHash: "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
			MagnetURL: "magnet:?xt=urn:btih:abcdef&tr=https%3A%2F%2Ftracker.example%2Fannounce%3Fpasskey%3DPASSKEY5",
			NZBURL:    "https://tracker.example/download/5?passkey=PASSKEY5"},
		{ID: "stream", Name: "S.1080p-G", IndexerID: "geek", Protocol: core.ProtocolHTTP,
			StreamURL: "https://cdn.example/v.mkv?sig=SIGNEDSIG6", StreamHeaders: map[string]string{"Authorization": "Bearer HEADERTOKEN6"}},
	}
	releases = slices.Insert(releases, 1, core.Release{ID: "copy", GUID: "plainguid7", Name: "query-key.1080p-G", IndexerID: "slug", Indexer: "slug",
		Protocol: core.ProtocolUsenet, NZBURL: "https://slug.example/api?t=get&id=7&apikey=SLUGKEY7"})
	// The indexer client vets the refetch id (GUIDAttr); only the plain
	// GUIDs pass it.
	releases[0].GUIDAttr, releases[1].GUIDAttr = "plainguid1", "plainguid7"
	secrets := []string{"QUERYKEY1", "PATHKEY2", "GUIDKEY2", "CRED3", "SIGNED3", "GUIDPATH3", "USERPASS4", "GUIDPASS4", "PASSKEY5",
		"SIGNEDSIG6", "HEADERTOKEN6", "SLUGKEY7", "BODYKEY", "BEARERTOKEN8"}
	tr := Trace{At: time.Now(), TitleKey: core.MovieKey(603), Winner: "query-key"}
	for _, rel := range releases {
		c := CandidateTrace{ReleaseID: rel.ID, Name: rel.Name, IndexerID: rel.IndexerID, Indexer: rel.Indexer, src: sourceOf(rel)}
		if rel.ID == "path-key" {
			c.Attempted, c.Rejected, c.FetchDuration = true, true, time.Second
			c.Reason = "nzb fetch: 403 Authorization: Bearer BEARERTOKEN8 <html><body>apikey=BODYKEY</body></html>"
		}
		tr.Candidates = append(tr.Candidates, c)
	}
	tr.ranked = []candidate{{trace: 0, fallbacks: []candidate{{trace: 1}}}}
	svc.queueHistory(tr, nil)
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	var blob []byte
	if err := db.QueryRowContext(ctx, `SELECT data FROM resolver_history_candidates`).Scan(&blob); err != nil {
		t.Fatal(err)
	}
	dec, _ := searchDecoder()
	raw, err := dec.DecodeAll(blob[1:], nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("stored search holds %s: %s", secret, raw)
		}
	}
	for _, link := range []string{"://", "magnet:", "<html", ".example"} {
		if strings.Contains(string(raw), link) {
			t.Fatalf("stored search holds %q: %s", link, raw)
		}
	}
	rows, err := decodeSearch(blob)
	if err != nil || len(rows) != len(releases) {
		t.Fatalf("rows %+v err=%v", rows, err)
	}
	guids := map[string]string{}
	for _, r := range rows {
		guids[r.ReleaseID] = r.GUID
	}
	if fmt.Sprint(guids) != "map[copy:plainguid7 path-key: query-key:plainguid1 signed: stream: torrent: userinfo:]" {
		t.Fatalf("guids %v", guids)
	}
	if rows[0].Disposition != DispositionPicked || rows[1].DuplicateOf != 1 || rows[5].InfoHash != strings.ToLower(releases[5].InfoHash) {
		t.Fatalf("rows %+v", rows)
	}
}

// A full queue drops history writes instead of waiting; the next written
// row records how many were lost before it.
func TestDroppedHistoryLeavesVisibleGap(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	release := holdBookkeeping(t, svc)
	const queued = 300
	for i := range queued {
		svc.queueHistory(searchTrace(core.MovieKey(int64(1000+i)), 2), nil)
	}
	release()
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	items, total, err := svc.History(ctx, HistoryFilter{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	lost := 0
	for _, h := range items {
		lost += h.UnrecordedBefore
	}
	if total >= queued || lost == 0 || total+lost != queued {
		t.Fatalf("%d written and %d recorded as lost, want %d in all with some lost", total, lost, queued)
	}
}

// At a queue holding only selected releases (256 of them, the worker busy),
// what full search history adds never displaces one: a background search is
// dropped and counted, a stored search is shed to the history row older
// versions wrote. That row, and every other write, replaces the oldest
// selected release exactly as before.
func TestQueueFullOfSelectedReleases(t *testing.T) {
	for _, tc := range []struct {
		name          string
		queue         func(svc *Service, foreground context.Context, wrote *atomic.Bool)
		choicesKept   int64
		rows          int
		searchStored  bool
		unrecordedNow int
	}{
		{"other write, as before", func(svc *Service, fg context.Context, wrote *atomic.Bool) {
			svc.persistBookkeeping(fg, func(context.Context) { wrote.Store(true) })
		}, 255, 0, false, 0},
		{"history row without a large search, as before", func(svc *Service, _ context.Context, _ *atomic.Bool) {
			svc.queueHistory(searchTrace(core.MovieKey(9), 5), nil)
		}, 255, 1, true, 0},
		{"large search: shed to the history row", func(svc *Service, _ context.Context, _ *atomic.Bool) {
			svc.queueHistory(searchTrace(core.MovieKey(9), 1000), nil)
		}, 255, 1, false, 0},
		{"background search: dropped", func(svc *Service, _ context.Context, _ *atomic.Bool) {
			tr := searchTrace(core.MovieKey(9), 1000)
			tr.Speculative = true
			svc.queueHistory(tr, nil)
		}, 256, 0, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
			defer svc.Close()
			foreground := context.WithValue(ctx, requestBookkeepingKey{}, true)
			started, hold := make(chan struct{}), make(chan struct{})
			svc.persistBookkeeping(foreground, func(context.Context) { close(started); <-hold })
			<-started // the worker is busy and the queue is empty
			release := sync.OnceFunc(func() { close(hold) })
			defer release()
			var written atomic.Int64
			var wrote atomic.Bool
			for range 256 {
				svc.persistChoice(foreground, func(context.Context) error { written.Add(1); return nil })
			}
			tc.queue(svc, foreground, &wrote)
			release()
			if err := svc.flushBookkeeping(ctx); err != nil {
				t.Fatal(err)
			}
			svc.queueHistory(searchTrace(core.MovieKey(10), 5), nil)
			if err := svc.flushBookkeeping(ctx); err != nil {
				t.Fatal(err)
			}
			items, _, err := svc.History(ctx, HistoryFilter{Limit: 10})
			if err != nil || written.Load() != tc.choicesKept || len(items) != tc.rows+1 || items[0].UnrecordedBefore != tc.unrecordedNow {
				t.Fatalf("%d selected releases written, want %d; history %+v %v", written.Load(), tc.choicesKept, items, err)
			}
			if tc.rows == 1 && (items[1].TitleKey != core.MovieKey(9) || items[1].SearchStored != tc.searchStored) {
				t.Fatalf("history row %+v", items[1])
			}
			if tc.name == "other write, as before" && !wrote.Load() {
				t.Fatal("the other write was not done")
			}
		})
	}
}

// countingIndexer counts NZB fetches as well as searches.
type countingIndexer struct {
	fakeIndexer
	fetches atomic.Int64
}

func (c *countingIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	c.fetches.Add(1)
	return c.fakeIndexer.FetchNZB(ctx, r)
}

// playBefore is what the same Play resolve did on the commit before full
// search history: its reads (the verification, hard-subtitle and slow-
// playback reads batch by candidate count) and the tables they read, sorted
// (some run concurrently). It
// wrote nothing and made one search, one NZB fetch and one health check.
var playBefore = map[int]struct {
	queries int64
	tables  string
}{
	50:   {5, playBeforeTables},
	1000: {7, playBeforeTables},
}

const playBeforeTables = "[resolver_availability resolver_availability resolver_hardsub resolver_slow_playback resolver_verification_generation+resolver_verified]"

func statementTables(sql string) string {
	var tables []string
	for _, f := range strings.FieldsFunc(sql, func(r rune) bool { return !(r == '_' || r >= 'a' && r <= 'z') }) {
		if strings.HasPrefix(f, "resolver_") && !slices.Contains(tables, f) {
			tables = append(tables, f)
		}
	}
	return strings.Join(tables, "+")
}

// Storing the full search never makes Play wait, read or write: a Play
// resolve over 50 or 1,000 candidates returns while the history worker is
// stuck, makes the same reads, writes, searches, fetches and checks as before
// the change, and the search is stored once the worker runs.
func TestPlayResolveUnchangedBySearchHistory(t *testing.T) {
	for _, n := range []int{50, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			db := store.OpenTest(t)
			var releases []core.Release
			for i := range n {
				releases = append(releases, rel(fmt.Sprintf("r%04d", i), fmt.Sprintf("The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-G%04d", i), 8000+int64(i)))
			}
			idx := &countingIndexer{fakeIndexer: fakeIndexer{releases: releases}}
			checks := &atomic.Int64{}
			svc := New(idx, fakeHealth{checks: checks}, db, testCfg(), Options{})
			defer svc.Close()
			release := holdBookkeeping(t, svc)
			defer release()
			ctx, stats := store.WithQueryStats(ctx)
			stats.TrackAllStatements()
			if res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}); err != nil || res == nil {
				t.Fatalf("resolve %+v %v", res, err)
			}
			var rows int
			if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM resolver_history`).Scan(&rows); err != nil || rows != 0 {
				t.Fatalf("history written before the worker ran: %d %v", rows, err)
			}
			if idx.searches.Load() != 1 || idx.fetches.Load() != 1 || checks.Load() != 1 || stats.Writes() != 0 || stats.WriteTransactions() != 0 {
				t.Fatalf("Play made %d searches, %d fetches, %d checks, %d writes", idx.searches.Load(), idx.fetches.Load(), checks.Load(), stats.Writes())
			}
			var tables []string
			for _, st := range stats.Statements() {
				tables = append(tables, statementTables(st.SQL))
			}
			slices.Sort(tables)
			if want := playBefore[n]; stats.Queries() != want.queries || fmt.Sprint(tables) != want.tables {
				t.Fatalf("Play read %d times %v, before the change %d times %s", stats.Queries(), tables, want.queries, want.tables)
			}
			release()
			if err := svc.flushBookkeeping(t.Context()); err != nil {
				t.Fatal(err)
			}
			items, _, err := svc.History(t.Context(), HistoryFilter{})
			if err != nil || len(items) != 1 || items[0].StoredCandidates != n || !items[0].SearchStored {
				t.Fatalf("stored search after release %+v %v", items, err)
			}
		})
	}
}

// Play hands its trace to the history worker by reference: queueing the
// history of a 5,000-candidate search allocates no more than of a
// 50-candidate one. (Before, the caller compacted the trace and copied the
// candidates here.)
func TestHistoryHandOffCopiesNothing(t *testing.T) {
	measure := func(n int) (allocs float64, bytes uint64) {
		db := store.OpenTest(t)
		svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
		defer svc.Close()
		release := holdBookkeeping(t, svc)
		defer release()
		tr := searchTrace(core.MovieKey(5), n)
		tr.Outcome = core.AttemptOutcome{State: core.AttemptSucceeded}
		allocs = testing.AllocsPerRun(4, func() { svc.queueHistory(tr, nil) })
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range 4 {
			svc.queueHistory(tr, nil)
		}
		runtime.ReadMemStats(&after)
		return allocs, (after.TotalAlloc - before.TotalAlloc) / 4
	}
	smallAllocs, smallBytes := measure(50)
	largeAllocs, largeBytes := measure(5000)
	t.Logf("hand-off per call: 50 candidates %.0f allocations, %d bytes; 5,000 candidates %.0f, %d", smallAllocs, smallBytes, largeAllocs, largeBytes)
	if largeAllocs > smallAllocs || largeBytes > smallBytes+16<<10 {
		t.Fatalf("hand-off of 5,000 candidates: %.0f allocations, %d bytes; of 50: %.0f, %d", largeAllocs, largeBytes, smallAllocs, smallBytes)
	}
}

// A search cut at the row limit is not reported as stored in full, even when
// only a copy from another source past the last candidate was left out.
func TestTruncatedSearchIsNotComplete(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	tr := searchTrace(core.MovieKey(11), 0)
	for i := range historySearchLimit {
		tr.Candidates = append(tr.Candidates, CandidateTrace{ReleaseID: fmt.Sprintf("r%05d", i), Name: "The.Signal.1999.1080p-G", IndexerID: "geek"})
		tr.ranked = append(tr.ranked, candidate{trace: i})
	}
	tr.Winner = "r00000"
	tr.Candidates = append(tr.Candidates, CandidateTrace{ReleaseID: "copy", Name: "The.Signal.1999.1080p-G", IndexerID: "slug"})
	tr.ranked[historySearchLimit-1].fallbacks = []candidate{{trace: historySearchLimit}}
	svc.queueHistory(tr, nil)
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	items, _, err := svc.History(ctx, HistoryFilter{})
	if err != nil || len(items) != 1 || items[0].SearchStored || items[0].StoredCandidates != historySearchLimit {
		t.Fatalf("truncated search %+v %v", items, err)
	}
}

// A real Play resolve of an episode stores its search with the show key, the
// order validation was offered candidates in, each source's protocol and GUID,
// and the copies another indexer returned.
func TestEpisodeResolveStoresItsSearch(t *testing.T) {
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	db := store.OpenTest(t)
	usenet := func(id, name string) core.Release {
		r := rel(id, name, 4000)
		r.IndexerID, r.Indexer, r.Protocol, r.GUIDAttr = "geek", "geek", core.ProtocolUsenet, id
		return r
	}
	first := usenet("ep-a", "Boundary.Bay.S01E03.1080p.WEB-DL.DDP5.1.H.264-GRPA")
	first.Fallbacks = []core.Release{{ID: "ep-a-slug", GUID: "slugguid", GUIDAttr: "slugguid", Name: first.Name, IndexerID: "slug", Indexer: "slug", Protocol: core.ProtocolUsenet,
		Size: first.Size, PubDate: first.PubDate, Grabs: first.Grabs}}
	releases := []core.Release{first, usenet("ep-b", "Boundary.Bay.S01E03.720p.WEB-DL.DDP5.1.H.264-GRPB"),
		usenet("ep-c", "Boundary.Bay.S01E03.480p.WEB-DL.AAC2.0.H.264-GRPC")}
	svc := New(&fakeIndexer{releases: releases}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	title := episodeTitle()
	if _, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()}); err != nil {
		t.Fatal(err)
	}
	if err := svc.flushBookkeeping(t.Context()); err != nil {
		t.Fatal(err)
	}
	show := title.EpisodeShowKey()
	items, _, err := svc.History(t.Context(), HistoryFilter{ShowKey: show})
	if show == 0 || err != nil || len(items) != 1 || items[0].ShowKey != show || !items[0].SearchStored {
		t.Fatalf("show %v listing %+v %v", show, items, err)
	}
	rows := storedSearch(t, svc, items[0].ID)
	byID := map[string]SearchCandidate{}
	for _, r := range rows {
		byID[r.ReleaseID] = r
	}
	picked, copyRow := byID[items[0].ReleaseID], byID["ep-a-slug"]
	if picked.Disposition != DispositionPicked || picked.Rank != 1 || picked.Protocol != "usenet" || picked.GUID != picked.ReleaseID {
		t.Fatalf("picked row %+v of %+v", picked, rows)
	}
	ranked := 0
	for _, r := range rows {
		if r.Rank > 1 {
			ranked++
		}
	}
	if ranked == 0 || copyRow.Disposition != DispositionDuplicate || copyRow.GUID != "slugguid" || rows[copyRow.DuplicateOf-1].ReleaseID != "ep-a" {
		t.Fatalf("ranks or copies not stored: %+v", rows)
	}
}

// A result that came through an aggregator keeps the indexer behind it in the
// stored search and in the console read, shaped as the console shows origins
// elsewhere; a result whose feed named none has no origin.
func TestStoredSearchKeepsTheAggregatorOrigin(t *testing.T) {
	for _, mode := range []string{"database", "memory"} {
		t.Run(mode, func(t *testing.T) {
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			var db *sql.DB
			if mode == "database" {
				db = store.OpenTest(t)
			}
			usenet := func(id, name string) core.Release {
				r := rel(id, name, 4000)
				r.IndexerID, r.Indexer, r.Protocol = "geek", "geek", core.ProtocolUsenet
				return r
			}
			aggregated := usenet("ep-a", "Boundary.Bay.S01E03.1080p.WEB-DL.DDP5.1.H.264-GRPA")
			aggregated.IndexerID, aggregated.Indexer = "prowlarr", "prowlarr"
			aggregated.Origin = &core.ReleaseOrigin{ID: "6f1c2a", Label: "NZBgeek"}
			plain := usenet("ep-b", "Boundary.Bay.S01E03.720p.WEB-DL.DDP5.1.H.264-GRPB")
			svc := New(&fakeIndexer{releases: []core.Release{aggregated, plain}}, fakeHealth{}, db, testCfg(), Options{})
			defer svc.Close()
			title := episodeTitle()
			if _, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()}); err != nil {
				t.Fatal(err)
			}
			if err := svc.flushBookkeeping(t.Context()); err != nil {
				t.Fatal(err)
			}
			items, _, err := svc.History(t.Context(), HistoryFilter{ShowKey: title.EpisodeShowKey()})
			if err != nil || len(items) != 1 || !items[0].SearchStored {
				t.Fatalf("listing %+v %v", items, err)
			}
			byID := map[string]SearchCandidate{}
			stored := storedSearch(t, svc, items[0].ID)
			for _, r := range stored {
				byID[r.ReleaseID] = r
			}
			if got := byID["ep-a"].origin; got == nil || *got != *aggregated.Origin || byID["ep-a"].Indexer != "prowlarr" {
				t.Fatalf("aggregated row %+v origin %+v", byID["ep-a"], got)
			}
			if got := byID["ep-b"].origin; got != nil || byID["ep-b"].ReleaseID == "" {
				t.Fatalf("plain row %+v origin %+v", byID["ep-b"], got)
			}
			// Ordinary JSON of a row or a populated record never names the
			// origin; only private storage and the owner console do.
			for _, v := range []any{byID["ep-a"], stored, HistoryRecord{Search: stored}} {
				raw, err := json.Marshal(v)
				if err != nil || strings.Contains(string(raw), "origin") || strings.Contains(string(raw), "NZBgeek") {
					t.Fatalf("plain JSON names the origin: %s %v", raw, err)
				}
			}
			// A caller's diagnostic redaction keeps it.
			if clean, ok := redactSearch(ctx, stored, func(_ context.Context, s string) string { return s }); !ok || len(clean) != 2 ||
				!slices.ContainsFunc(clean, func(r SearchCandidate) bool { return r.origin != nil && *r.origin == *aggregated.Origin }) {
				t.Fatalf("redaction lost the origin: %+v", clean)
			}

			rec := httptest.NewRecorder()
			svc.ConsoleHandler(ConsoleDeps{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/history/%d?candidates=all", items[0].ID), nil))
			var body struct {
				Search []map[string]json.RawMessage `json:"search"`
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || len(body.Search) != 2 {
				t.Fatalf("API %d %s", rec.Code, rec.Body.String())
			}
			for _, row := range body.Search {
				var id string
				_ = json.Unmarshal(row["releaseId"], &id)
				origin, has := row["origin"]
				switch {
				case id == "ep-a" && (!has || string(origin) != `{"id":"6f1c2a","label":"NZBgeek"}`):
					t.Fatalf("API origin of %s: %s", id, origin)
				case id == "ep-b" && has:
					t.Fatalf("API origin on a plain row: %s", origin)
				}
			}
		})
	}
}

// A background (availability) resolve keeps one row per title, replaced only
// when a later background resolve searched again: a resolve answered from the
// unavailable cool-off leaves the stored search alone. Play appends.
func TestBackgroundResolveKeepsOneRowPerTitle(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	clock := &fakeClock{t: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	idx := &fakeIndexer{releases: []core.Release{rel("x", "Other.Movie.2020.1080p.BluRay.x264-GRP", 8000)}}
	svc := New(idx, fakeHealth{}, db, testCfg(), Options{Now: clock.now})
	defer svc.Close()
	title := matrixTitle()
	var lastErr error
	resolve := func(ctx context.Context) {
		_, lastErr = svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()})
		if err := svc.flushBookkeeping(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	backgroundRow := func() HistoryRecord {
		items, _, err := svc.History(ctx, HistoryFilter{TitleKey: title.Key, Background: true})
		var rows []HistoryRecord
		for _, h := range items {
			if h.Background {
				rows = append(rows, h)
			}
		}
		if err != nil || len(rows) != 1 {
			t.Fatalf("background rows %+v %v", rows, err)
		}
		return rows[0]
	}
	background := core.WithIndexerPurpose(ctx, core.IndexerPurposeAvailability)
	resolve(background)
	first := backgroundRow()
	if !first.SearchStored || first.StoredCandidates != 1 {
		t.Fatalf("first background search %+v", first)
	}
	resolve(ctx) // finds nothing: the title is unavailable for the cool-off
	searches := idx.searches.Load()
	resolve(background) // answered from the cool-off: no search
	if idx.searches.Load() != searches || !errors.Is(lastErr, core.ErrNotAvailable) {
		t.Fatalf("not a cool-off answer: %d searches, %v", idx.searches.Load()-searches, lastErr)
	}
	if got := backgroundRow(); got.ID != first.ID || !got.SearchStored || got.StoredCandidates != 1 {
		t.Fatalf("cool-off answer replaced the stored search: %+v", got)
	}
	clock.add(2 * time.Hour)
	resolve(background)
	if got := backgroundRow(); got.ID == first.ID || !got.SearchStored {
		t.Fatalf("later background search did not replace the row: %+v", got)
	}
	items, total, err := svc.History(ctx, HistoryFilter{})
	if err != nil || total != 1 || items[0].Background {
		t.Fatalf("default listing %+v total=%d %v", items, total, err)
	}
}

// firstFetchFails fails the first NZB fetch and serves the rest.
type firstFetchFails struct {
	fakeIndexer
	fetched []string
	mu      sync.Mutex
}

func (f *firstFetchFails) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetched = append(f.fetched, r.ID)
	if len(f.fetched) == 1 {
		return nil, errors.New("indexer answered 502")
	}
	return f.fakeIndexer.FetchNZB(ctx, r)
}

// When an optimistic start's leader fails and its repost plays, Play returns
// the repost and the stored search keeps the ranking Play was offered: the
// leader first and failed, the repost picked as its duplicate.
func TestOptimisticRepostKeepsTheOfferedRanking(t *testing.T) {
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = true
	db := store.OpenTest(t)
	idx := &firstFetchFails{fakeIndexer: fakeIndexer{releases: []core.Release{
		rel("one", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000),
		rel("two", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000),
		rel("lower", "The.Signal.1999.720p.WEB-DL.DDP5.1.H.264-OTHER", 4000),
	}}}
	svc := New(idx, fakeHealth{}, db, cfg, Options{})
	defer svc.Close()
	res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil || len(idx.fetched) != 2 || res.Release.ID != idx.fetched[1] {
		t.Fatalf("resolve %+v %v after fetching %v", res, err, idx.fetched)
	}
	if err := svc.flushBookkeeping(t.Context()); err != nil {
		t.Fatal(err)
	}
	items, _, err := svc.History(t.Context(), HistoryFilter{})
	if err != nil || len(items) != 1 {
		t.Fatalf("history %+v %v", items, err)
	}
	rows := storedSearch(t, svc, items[0].ID)
	byID := map[string]SearchCandidate{}
	for _, r := range rows {
		byID[r.ReleaseID] = r
	}
	leader, repost := byID[idx.fetched[0]], byID[idx.fetched[1]]
	if leader.Rank != 1 || leader.Disposition != DispositionFailedGrab || repost.Disposition != DispositionPicked ||
		repost.DuplicateOf == 0 || rows[repost.DuplicateOf-1].ReleaseID != leader.ReleaseID || byID["lower"].Disposition != DispositionLowerRanked {
		t.Fatalf("stored ranking %+v", rows)
	}
}

// The stored GUID is the refetch id the indexer client vetted (GUIDAttr: the
// guid attribute, else a bare <guid>, never a link or a configured secret);
// history never reads GUID, which may be a link or the raw attribute. End to
// end from a real feed: an attribute holding the indexer's key, whole or as
// the only guid, reaches neither the stored search nor the browser payload,
// fresh or answered from the cache. Embedded keys, passkeys and add-on
// credentials are covered at the client (newznab tests).
func TestStoredGUIDIsAPlainIdentifier(t *testing.T) {
	for _, tc := range []struct {
		name       string
		guid, attr string
		want       string
	}{
		{"vetted id", "https://ix.example/details/abc123", "abc123", "abc123"},
		{"bare GUID, not vetted", "APIKEY0123456789abcdef", "", ""},
		{"link GUID", "https://ix.example/details/x?apikey=KEY", "", ""},
	} {
		if got := sourceOf(core.Release{GUID: tc.guid, GUIDAttr: tc.attr}).guid; got != tc.want {
			t.Errorf("%s: stored guid %q, want %q", tc.name, got, tc.want)
		}
	}

	const apiKey = "APIKEY0123456789abcdef"
	var feeds atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") == "caps" {
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q,imdbid,tmdbid"/></searching><categories><category id="2000" name="Movies"/></categories></caps>`)
			return
		}
		feeds.Add(1)
		fmt.Fprint(w, `<rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>`)
		for _, it := range []struct{ name, guid, attr string }{
			{"The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-KEYA", "<guid>https://ix.example/details/a</guid>", apiKey},
			{"The.Signal.1999.720p.WEB-DL.DDP5.1.H.264-KEYB", "", apiKey},
			{"The.Signal.1999.2160p.WEB-DL.DDP5.1.H.265-PLAIN", "<guid>https://ix.example/details/c</guid>", "plainid42"},
			{"The.Signal.1999.1080p.BluRay.x264-ELEM", "<guid>elemid7</guid>", ""},
		} {
			fmt.Fprintf(w, `<item><title>%s</title>%s<link>http://%s/api?t=get&amp;id=%s&amp;apikey=%s</link>`, it.name, it.guid, r.Host, it.name, apiKey)
			if it.attr != "" {
				fmt.Fprintf(w, `<newznab:attr name="guid" value="%s"/>`, it.attr)
			}
			fmt.Fprint(w, `<newznab:attr name="size" value="2500000000"/><newznab:attr name="category" value="2000"/></item>`)
		}
		fmt.Fprint(w, `</channel></rss>`)
	}))
	defer server.Close()
	indexers := newznab.NewManager(nil, []config.Indexer{{ID: "fixture", Name: "fixture", URL: server.URL, APIKey: apiKey, Enabled: true}},
		newznab.Options{HTTPClient: server.Client()})
	defer indexers.Close()
	db := store.OpenTest(t)
	svc := New(indexers, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole)
	var lastRow int64
	for _, pass := range []string{"fresh", "cached"} {
		asked := feeds.Load()
		res, err := svc.SearchReleases(ctx, matrixTitle(), SearchOptions{Fresh: pass == "fresh"})
		if err != nil || len(res.Releases) != 4 {
			t.Fatalf("%s search: %d releases, err %v", pass, len(res.Releases), err)
		}
		redactSearchResults(res.Releases, res.Pin)
		if payload, _ := json.Marshal(res); strings.Contains(string(payload), apiKey) {
			t.Fatalf("%s browser payload holds the key: %s", pass, payload)
		}
		if err := svc.flushBookkeeping(t.Context()); err != nil {
			t.Fatal(err)
		}
		if fed := feeds.Load() > asked; fed != (pass == "fresh") {
			t.Fatalf("%s search asked the feed: %v", pass, fed)
		}
		items, _, err := svc.History(t.Context(), HistoryFilter{Limit: 1})
		if err != nil || len(items) != 1 || items[0].ID == lastRow {
			t.Fatalf("%s history wrote no new row: %+v %v", pass, items, err)
		}
		lastRow = items[0].ID
		var blob []byte
		if err := db.QueryRowContext(t.Context(), `SELECT data FROM resolver_history_candidates WHERE history_id=?`, items[0].ID).Scan(&blob); err != nil {
			t.Fatal(err)
		}
		dec, _ := searchDecoder()
		raw, err := dec.DecodeAll(blob[1:], nil)
		if err != nil || strings.Contains(string(raw), apiKey) {
			t.Fatalf("%s stored search holds the key (err %v): %s", pass, err, raw)
		}
		guids := map[string]string{}
		for _, r := range storedSearch(t, svc, items[0].ID) {
			guids[r.Name[strings.LastIndex(r.Name, "-")+1:]] = r.GUID
		}
		if fmt.Sprint(guids) != "map[ELEM:elemid7 KEYA: KEYB: PLAIN:plainid42]" {
			t.Fatalf("%s stored guids %v", pass, guids)
		}
	}
}

// A search is stored only after the caller's redaction of the whole candidate
// array succeeded. A redactor that fails on it (bad JSON, a mask in place of
// the array, null, a shortened array) leaves the redacted history row without
// a stored search; an empty search that redacts cleanly is stored.
func TestHistorySearchRedaction(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	// onArray rewrites only the candidate array; the compact trace (an
	// object) passes through, as a real plugin redactor would mask it.
	onArray := func(f func(string) string) func(context.Context, string) string {
		return func(_ context.Context, s string) string {
			if strings.HasPrefix(s, "[") {
				return f(s)
			}
			return s
		}
	}
	for i, tc := range []struct {
		name       string
		candidates int
		redact     func(context.Context, string) string
		stored     bool
		check      func(t *testing.T, rows []SearchCandidate)
	}{
		{"no redactor", 3, nil, true, nil},
		{"identity", 3, onArray(func(s string) string { return s }), true, nil},
		{"masks origin and name", 3, onArray(func(s string) string {
			return strings.ReplaceAll(strings.ReplaceAll(s, "NZBgeek", logredactMask), "G0001", "G----")
		}), true, func(t *testing.T, rows []SearchCandidate) {
			if rows[0].origin == nil || rows[0].origin.Label != logredactMask || !strings.HasSuffix(rows[1].Name, "G----") {
				t.Fatalf("masking not kept: %+v %+v", rows[0], rows[1])
			}
		}},
		{"malformed", 3, onArray(func(string) string { return "{not json" }), false, nil},
		{"masked whole", 3, onArray(func(string) string { return logredactMask }), false, nil},
		{"null", 3, onArray(func(string) string { return "null" }), false, nil},
		{"shortened", 3, onArray(func(s string) string {
			var rows []json.RawMessage
			_ = json.Unmarshal([]byte(s), &rows)
			raw, _ := json.Marshal(rows[:len(rows)-1])
			return string(raw)
		}), false, nil},
		{"empty search", 0, onArray(func(s string) string { return s }), true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := core.MovieKey(int64(5000 + i))
			tr := searchTrace(key, tc.candidates)
			tr.PluginKind = true
			if tc.candidates > 0 {
				tr.Candidates[0].origin = &core.ReleaseOrigin{ID: "6f1c2a", Label: "NZBgeek"}
			}
			svc.RecordKindDecision(ctx, tr, tc.redact)
			if err := svc.flushBookkeeping(ctx); err != nil {
				t.Fatal(err)
			}
			items, total, err := svc.History(ctx, HistoryFilter{TitleKey: key})
			if err != nil || total != 1 {
				t.Fatalf("history row %+v total=%d err=%v", items, total, err)
			}
			h := items[0]
			rows := storedSearch(t, svc, h.ID)
			var children int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM resolver_history_candidates WHERE history_id=?`, h.ID).Scan(&children); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			svc.ConsoleHandler(ConsoleDeps{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/history/%d?candidates=all", h.ID), nil))
			apiSearch := strings.Contains(rec.Body.String(), `"search":`)
			if !tc.stored {
				if h.SearchStored || h.StoredCandidates != 0 || rows != nil || children != 0 || apiSearch || rec.Code != http.StatusOK {
					t.Fatalf("failed redaction stored a search: %+v rows=%+v children=%d api %d %s", h, rows, children, rec.Code, rec.Body.String())
				}
				return
			}
			want := len(tr.Candidates)
			if !h.SearchStored || h.StoredCandidates != want || len(rows) != want || rows == nil || children != 1 || apiSearch != (want > 0) {
				t.Fatalf("search not stored: %+v rows=%+v children=%d api %s", h, rows, children, rec.Body.String())
			}
			if tc.check != nil {
				tc.check(t, rows)
			}
		})
	}
}

const logredactMask = "[redacted]"

// A count of lost history writes goes, exactly once, on the next committed
// foreground row that stores a search: never on a row without one (a shed
// search, a failed redaction), never on a background row (replaced by the
// title's next background search), and it stays pending when no batch row
// qualifies or the transaction fails.
func TestDroppedCountLandsOnAForegroundSearch(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	type item struct {
		key        int64
		background bool
		shed       bool
		badRedact  bool
	}
	work := func(items ...item) []historyWork {
		var out []historyWork
		for _, it := range items {
			tr := searchTrace(core.MovieKey(it.key), 2)
			tr.Speculative = it.background
			w := historyWork{trace: tr, skipSearch: it.shed}
			if it.badRedact {
				w.redact = func(_ context.Context, s string) string {
					if strings.HasPrefix(s, "[") {
						return "null"
					}
					return s
				}
			}
			out = append(out, w)
		}
		return out
	}
	dropped := func(t *testing.T, key int64) []int {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT COALESCE(c.dropped, -1) FROM resolver_history h
			LEFT JOIN resolver_history_candidates c ON c.history_id=h.id WHERE h.rating_key=? ORDER BY h.id`, int64(core.MovieKey(key)))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int
		for rows.Next() {
			var n int
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
		}
		return out
	}
	const lost = 5
	for _, tc := range []struct {
		name    string
		batches [][]historyWork
		fail    int // 1-based batch whose transaction fails once, then is retried
		want    map[int64][]int
		pending int64
	}{
		{"shed search, then foreground", [][]historyWork{work(item{key: 101, shed: true}), work(item{key: 102})},
			0, map[int64][]int{101: {-1}, 102: {lost}}, 0},
		{"failed redaction, then foreground", [][]historyWork{work(item{key: 111, badRedact: true}), work(item{key: 112})},
			0, map[int64][]int{111: {-1}, 112: {lost}}, 0},
		{"background, its replacement, then foreground", [][]historyWork{work(item{key: 121, background: true}),
			work(item{key: 121, background: true}), work(item{key: 122})}, 0, map[int64][]int{121: {0}, 122: {lost}}, 0},
		{"mixed batch, ineligible rows first", [][]historyWork{work(item{key: 131, background: true}, item{key: 132, shed: true},
			item{key: 133}, item{key: 134})}, 0, map[int64][]int{131: {0}, 132: {-1}, 133: {lost}, 134: {0}}, 0},
		{"no eligible row", [][]historyWork{work(item{key: 141, background: true}, item{key: 142, shed: true})},
			0, map[int64][]int{141: {0}, 142: {-1}}, lost},
		{"failed transaction, then retried", [][]historyWork{work(item{key: 151})}, 1, map[int64][]int{151: {lost}}, 0},
		{"two eligible rows", [][]historyWork{work(item{key: 161}, item{key: 162})}, 0, map[int64][]int{161: {lost}, 162: {0}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc.historyDropped.Store(lost)
			for i, batch := range tc.batches {
				if tc.fail == i+1 {
					if _, err := db.ExecContext(ctx, `ALTER TABLE resolver_history_candidates RENAME TO resolver_history_candidates_away`); err != nil {
						t.Fatal(err)
					}
					err := svc.writeHistory(ctx, batch)
					if _, rerr := db.ExecContext(ctx, `ALTER TABLE resolver_history_candidates_away RENAME TO resolver_history_candidates`); rerr != nil {
						t.Fatal(rerr)
					}
					if err == nil || svc.historyDropped.Load() != lost {
						t.Fatalf("failed write err=%v left %d pending, want %d", err, svc.historyDropped.Load(), lost)
					}
				}
				if err := svc.writeHistory(ctx, batch); err != nil {
					t.Fatal(err)
				}
			}
			for key, want := range tc.want {
				if got := dropped(t, key); !slices.Equal(got, want) {
					t.Errorf("title %d rows record %v lost, want %v", key, got, want)
				}
			}
			if got := svc.historyDropped.Load(); got != tc.pending {
				t.Errorf("%d still pending, want %d", got, tc.pending)
			}
		})
	}
}

// A long reason keeps the longest whole-character prefix that fits the
// limit, whatever the width of the character at the cut.
func TestHistoryReasonUTF8(t *testing.T) {
	longestPrefix := func(s string, limit int) string {
		n := 0
		for _, r := range s {
			if n+utf8.RuneLen(r) > limit {
				break
			}
			n += utf8.RuneLen(r)
		}
		return s[:n]
	}
	for _, r := range []string{"a", "\u00e9", "\u20ac", "\U0001F600"} {
		w := len(r)
		for _, end := range []struct {
			name string
			at   int // byte offset just past the character
		}{{"before", historyReasonLimit - 1}, {"at", historyReasonLimit}, {"across", historyReasonLimit + w - 1}} {
			if w == 1 && end.name == "across" {
				continue
			}
			for _, tail := range []string{"", " and more text after it"} {
				in := strings.Repeat("x", end.at-w) + r + tail
				if len(in) <= historyReasonLimit {
					continue // fits: nothing to cut
				}
				t.Run(fmt.Sprintf("%d-byte %s %q", w, end.name, tail), func(t *testing.T) {
					got := historyReason(in)
					if want := longestPrefix(in, historyReasonLimit); got != want || !utf8.ValidString(got) {
						t.Fatalf("cut to %d bytes (valid %v), want the %d-byte prefix", len(got), utf8.ValidString(got), len(want))
					}
				})
			}
		}
	}
	in := "nzb fetch: apikey=REASONKEY " + strings.Repeat("\u20ac", 100) + " <html>body</html>"
	if got := historyReason(in); strings.Contains(got, "REASONKEY") || strings.Contains(got, "<") || !utf8.ValidString(got) || len(got) > historyReasonLimit {
		t.Fatalf("reason %q", got)
	}
}

// An oversized search shrinks to a proportional prefix, computed without
// overflow on 32-bit builds too (64 rows times 32 MiB passes 2^31).
func TestSearchSizeReduction(t *testing.T) {
	for _, tc := range []struct {
		rows int
		size int64
		want int
	}{
		{1, historySearchBytes + 1, 0},
		{64, historySearchBytes + 1, 56},
		{65, historySearchBytes + 1, 57},
		{historySearchLimit, historySearchBytes + 1, 17999},
		{historySearchLimit, 3 * historySearchBytes, 5999},
		{historySearchLimit, 1 << 40, 0},
	} {
		if got := searchPrefix(tc.rows, tc.size); got != tc.want || got < 0 || got >= tc.rows {
			t.Errorf("%d rows at %d bytes keep %d, want %d", tc.rows, tc.size, got, tc.want)
		}
	}
}

// Every history writer that holds a release stores that release's own
// protocol and plain identifiers; a writer with no release fact stores no
// protocol rather than a guess.
func TestHistoryCandidateSourceByWriter(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	sources := []struct {
		name               string
		rel                core.Release
		protocol, hash, id string
	}{
		{"newznab", core.Release{GUID: "https://ix.example/details/1", GUIDAttr: "nzbguid1", NZBURL: "https://ix.example/getnzb/1.nzb?apikey=K"}, "usenet", "", "nzbguid1"},
		{"torznab", core.Release{Protocol: core.ProtocolTorrent, GUID: "https://tracker.example/details/2", InfoHash: "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
			MagnetURL: "magnet:?xt=urn:btih:abcdef&tr=https%3A%2F%2Ft.example%2Fa%3Fpasskey%3DK"}, "torrent", "abcdef0123456789abcdef0123456789abcdef01", ""},
		{"add-on stream", core.Release{Protocol: core.ProtocolHTTP, GUID: "https://addon.example/s/3", StreamURL: "https://cdn.example/3.mkv?sig=K"}, "http", "", ""},
		{"local file", core.Release{Protocol: "direct", GUID: "localguid4"}, "direct", "", ""},
		{"unstated preview", core.Release{Protocol: core.ProtocolUnstated, GUID: "previewguid5"}, "", "", ""},
	}
	writers := []struct {
		name  string
		write func(key core.RatingKey, rel core.Release)
	}{
		{"delivered playback", func(key core.RatingKey, rel core.Release) {
			svc.RecordDeliveredRelease(key, "The Signal", "1080p", "tv", rel, false, "")
		}},
		{"runtime rejection", func(key core.RatingKey, rel core.Release) {
			rel.RuntimeRejection = "burned-in subtitles"
			if err := svc.RejectRuntimeRelease(ctx, &core.Title{Key: key, Title: "The Signal"}, rel); err != nil {
				t.Fatal(err)
			}
		}},
	}
	n := 0
	for _, w := range writers {
		for _, src := range sources {
			t.Run(w.name+"/"+src.name, func(t *testing.T) {
				n++
				key := core.MovieKey(int64(7000 + n))
				rel := src.rel
				rel.ID, rel.Name, rel.Indexer, rel.IndexerID = fmt.Sprintf("rel%d", n), "The.Signal.1999.1080p-G", "ix", "ix"
				w.write(key, rel)
				if err := svc.flushBookkeeping(ctx); err != nil {
					t.Fatal(err)
				}
				items, _, err := svc.History(ctx, HistoryFilter{TitleKey: key})
				if err != nil || len(items) != 1 {
					t.Fatalf("history %+v %v", items, err)
				}
				rows := storedSearch(t, svc, items[0].ID)
				if len(rows) != 1 {
					t.Fatalf("stored rows %+v", rows)
				}
				r := rows[0]
				if r.Protocol != src.protocol || r.InfoHash != src.hash || r.GUID != src.id || r.ReleaseID != rel.ID {
					t.Fatalf("stored %+v, want protocol %q hash %q guid %q", r, src.protocol, src.hash, src.id)
				}
				raw, _ := json.Marshal(r)
				if strings.Contains(string(raw), "://") || strings.Contains(string(raw), "magnet:") {
					t.Fatalf("stored a link: %s", raw)
				}
			})
		}
	}
	// The ranked writers (Resolve, console search, a pinned resolve) build
	// their rows from releases too, rejected rows included.
	ranked := func(t *testing.T, svc *Service, wantRows map[string]string) {
		t.Helper()
		if err := svc.flushBookkeeping(ctx); err != nil {
			t.Fatal(err)
		}
		items, _, err := svc.History(ctx, HistoryFilter{TitleKey: matrixTitle().Key})
		if err != nil || len(items) == 0 {
			t.Fatalf("history %+v %v", items, err)
		}
		got := map[string]string{}
		for _, r := range storedSearch(t, svc, items[0].ID) {
			got[r.ReleaseID] = r.Protocol + " " + r.InfoHash
		}
		for id, want := range wantRows {
			if got[id] != want {
				t.Errorf("row %s stored %q, want %q (rows %v)", id, got[id], want, got)
			}
		}
	}
	torrent := core.Release{ID: "tor", Name: "The.Signal.1999.1080p.BluRay.x264-TGRP", Indexer: "tz", IndexerID: "tz", Protocol: core.ProtocolTorrent,
		InfoHash: "ABCDEF0123456789ABCDEF0123456789ABCDEF01", Size: 8000 << 20, PubDate: time.Now().Add(-24 * time.Hour), Seeders: 10}
	releases := append(movieReleases(), torrent)
	wantRanked := map[string]string{"hd": "usenet ", "sd720": "usenet ", "tor": "torrent abcdef0123456789abcdef0123456789abcdef01"}
	t.Run("resolve", func(t *testing.T) {
		svc := New(&fakeIndexer{releases: releases}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
		defer svc.Close()
		if _, err := svc.Resolve(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}); err != nil {
			t.Fatal(err)
		}
		ranked(t, svc, wantRanked)
	})
	t.Run("console search", func(t *testing.T) {
		svc := New(&fakeIndexer{releases: releases}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
		defer svc.Close()
		if _, err := svc.SearchReleases(ctx, matrixTitle(), SearchOptions{}); err != nil {
			t.Fatal(err)
		}
		ranked(t, svc, wantRanked)
	})
	t.Run("pinned resolve", func(t *testing.T) {
		svc := New(&fakeIndexer{releases: releases}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
		defer svc.Close()
		preferRelease(t, svc, "sd720", false)
		if _, err := svc.Resolve(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}); err != nil {
			t.Fatal(err)
		}
		ranked(t, svc, map[string]string{"sd720": "usenet "})
	})
	t.Run("no release facts", func(t *testing.T) {
		key := core.MovieKey(7999)
		svc.queueHistory(Trace{At: time.Now(), TitleKey: key, Winner: "opaque", Candidates: []CandidateTrace{{ReleaseID: "opaque", Name: "opaque"}}}, nil)
		if err := svc.flushBookkeeping(ctx); err != nil {
			t.Fatal(err)
		}
		items, _, err := svc.History(ctx, HistoryFilter{TitleKey: key})
		if err != nil || len(items) != 1 {
			t.Fatalf("history %+v %v", items, err)
		}
		if rows := storedSearch(t, svc, items[0].ID); len(rows) != 1 || rows[0].Protocol != "" {
			t.Fatalf("stored %+v, want no protocol", rows)
		}
	})
}

// Listing filters: foreground only by default, every row when background is
// asked for, crossed with title and show; newest first with ties broken by
// id, the same rows paged as listed whole, and totals that match. The
// foreground listing and age pruning have an index led by (background,
// resolved_at, id).
func TestHistoryFiltersAndIndexes(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	var def string
	if store.DialectOf(db) == store.Postgres {
		_ = db.QueryRowContext(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname='resolver_history_kind_at'`).Scan(&def)
	} else {
		_ = db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='index' AND name='resolver_history_kind_at'`).Scan(&def)
	}
	if !strings.Contains(strings.ReplaceAll(def, " ", ""), "(background,resolved_at,id)") {
		t.Errorf("no (background, resolved_at, id) index: %q", def)
	}
	show := core.ShowKey(88)
	e1, e2, movie := core.EpisodeKey(88, 1, 1), core.EpisodeKey(88, 1, 2), core.MovieKey(880)
	base := historyTestTime.Add(-10 * time.Hour)
	type seed struct {
		key        core.RatingKey
		at         int
		background bool
	}
	seeds := []seed{{e1, 0, false}, {e2, 0, false}, {movie, 0, false}, {e1, 1, true}, {movie, 2, true}, {e1, 3, false}, {e2, 3, true}, {movie, 3, false}}
	type row struct {
		id         int64
		key        core.RatingKey
		at         int
		background bool
	}
	var all []row
	for _, sd := range seeds {
		tr := searchTrace(sd.key, 1)
		tr.At, tr.Speculative = base.Add(time.Duration(sd.at)*time.Hour), sd.background
		if err := svc.writeHistory(ctx, []historyWork{{trace: tr}}); err != nil {
			t.Fatal(err)
		}
		var id int64
		if err := db.QueryRowContext(ctx, `SELECT MAX(id) FROM resolver_history`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		all = append(all, row{id, sd.key, sd.at, sd.background})
	}
	slices.SortFunc(all, func(a, b row) int {
		if a.at != b.at {
			return b.at - a.at
		}
		return int(b.id - a.id)
	})
	for _, background := range []bool{false, true} {
		for _, f := range []struct {
			name       string
			title, shw core.RatingKey
		}{{"all", 0, 0}, {"title", e1, 0}, {"show", 0, show}, {"title and show", e2, show}, {"movie", movie, 0}} {
			t.Run(fmt.Sprintf("background=%v %s", background, f.name), func(t *testing.T) {
				var want []int64
				for _, r := range all {
					if (!r.background || background) && (f.title == 0 || r.key == f.title) && (f.shw == 0 || r.key.Kind() == core.KindEpisode && r.key.Parent().Parent() == f.shw) {
						want = append(want, r.id)
					}
				}
				filter := HistoryFilter{TitleKey: f.title, ShowKey: f.shw, Background: background, Limit: 100}
				items, total, err := svc.History(ctx, filter)
				if err != nil {
					t.Fatal(err)
				}
				var got []int64
				for _, h := range items {
					got = append(got, h.ID)
				}
				var paged []int64
				for off := 0; ; off += 2 {
					filter.Limit, filter.Offset = 2, off
					page, ptotal, err := svc.History(ctx, filter)
					if err != nil || ptotal != total {
						t.Fatalf("page at %d: total %d, want %d, err %v", off, ptotal, total, err)
					}
					if len(page) == 0 {
						break
					}
					for _, h := range page {
						paged = append(paged, h.ID)
					}
				}
				if total != len(want) || !slices.Equal(got, want) || !slices.Equal(paged, want) {
					t.Fatalf("listed %v (paged %v) total %d, want %v", got, paged, total, want)
				}
			})
		}
	}
}

func TestHistoryBelowRetentionLimitsSkipsPruning(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{HistoryMax: 3})
	defer svc.Close()

	for _, tc := range []struct {
		key         core.RatingKey
		speculative bool
		writes      int64
	}{
		{core.MovieKey(1), false, 2},
		{core.MovieKey(2), true, 3}, // Also replaces the title's prior background search.
	} {
		tr := searchTrace(tc.key, 2)
		tr.At, tr.Speculative = svc.now(), tc.speculative
		traced, stats := store.WithQueryStats(ctx)
		if err := svc.writeHistory(traced, []historyWork{{trace: tr}}); err != nil {
			t.Fatal(err)
		}
		if got := stats.Writes(); got != tc.writes {
			t.Fatalf("speculative=%t: writes = %d, want %d; statements: %+v", tc.speculative, got, tc.writes, stats.Statements())
		}
		items, total, err := svc.History(ctx, HistoryFilter{TitleKey: tc.key, Background: tc.speculative})
		if err != nil || total != 1 || len(items) != 1 {
			t.Fatalf("speculative=%t: history = %+v, total = %d, err = %v", tc.speculative, items, total, err)
		}
		if got := len(storedSearch(t, svc, items[0].ID)); got != len(tr.Candidates) {
			t.Fatalf("speculative=%t: stored candidates = %d, want %d", tc.speculative, got, len(tr.Candidates))
		}
	}
}

// Each write prunes the foreground by age, and by count only the kinds the
// batch inserted: a background-only batch still expires old foreground rows
// (their stored searches with them) but leaves the foreground count alone,
// and a foreground-only batch leaves the background count alone. Shown by
// effect, with both kinds seeded over their caps.
func TestHistoryPruningByBatchKind(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{HistoryMax: 3})
	defer svc.Close()
	now := svc.now()
	seq := int64(100000)
	seed := func(t *testing.T, n int, background bool, at time.Time) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		for range n {
			seq++
			if _, err := tx.ExecContext(ctx, `INSERT INTO resolver_history(resolved_at, rating_key, title_name, profile, release_id, release_name, indexer, size, error, failover, pinned, candidates, trace, show_key, background)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, at.Unix(), int64(core.MovieKey(seq)), "seeded", "", "", "", "", 0, "", 0, 0, 0, "", 0, store.BoolInt(background)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	count := func(t *testing.T, q string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	counts := func(t *testing.T) (fg, bg int) {
		t.Helper()
		return count(t, `SELECT COUNT(*) FROM resolver_history WHERE background=0`), count(t, `SELECT COUNT(*) FROM resolver_history WHERE background=1`)
	}
	write := func(t *testing.T, kinds ...bool) {
		t.Helper()
		var batch []historyWork
		for _, background := range kinds {
			seq++
			tr := searchTrace(core.MovieKey(seq), 2)
			tr.At, tr.Speculative = now, background
			batch = append(batch, historyWork{trace: tr})
		}
		if err := svc.writeHistory(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	// An expired foreground row with its stored search, 6 foreground rows
	// (cap 3) and backgroundHistoryMax+3 background rows.
	seed(t, 1, false, now.Add(-svc.con.historyAge-time.Hour))
	if _, err := db.ExecContext(ctx, `INSERT INTO resolver_history_candidates(history_id, stored, complete, dropped, data)
		SELECT id, 0, 1, 0, ? FROM resolver_history WHERE resolved_at<?`, []byte{searchBlobVersion}, now.Add(-svc.con.historyAge).Unix()); err != nil {
		t.Fatal(err)
	}
	seed(t, 5, false, now)
	seed(t, backgroundHistoryMax+3, true, now)

	write(t, false) // foreground only: age and foreground count
	if fg, bg := counts(t); fg != 3 || bg != backgroundHistoryMax+3 {
		t.Errorf("after a foreground batch: %d foreground (want 3) and %d background (want %d, not pruned)", fg, bg, backgroundHistoryMax+3)
	}
	if n := count(t, `SELECT COUNT(*) FROM resolver_history_candidates c LEFT JOIN resolver_history h ON h.id=c.history_id WHERE h.id IS NULL`); n != 0 {
		t.Errorf("%d stored searches outlived their rows", n)
	}

	seed(t, 3, false, now)
	seed(t, 1, false, now.Add(-svc.con.historyAge-time.Hour))
	write(t, true) // background only: age and background count
	if fg, bg := counts(t); fg != 6 || bg != backgroundHistoryMax {
		t.Errorf("after a background batch: %d foreground (want 6: expired row gone, count not pruned) and %d background (want %d)", fg, bg, backgroundHistoryMax)
	}

	seed(t, 2, true, now)
	write(t, false, true) // mixed: every prune
	if fg, bg := counts(t); fg != 3 || bg != backgroundHistoryMax {
		t.Errorf("after a mixed batch: %d foreground and %d background, want 3 and %d", fg, bg, backgroundHistoryMax)
	}
}
