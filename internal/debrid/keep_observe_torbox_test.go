package debrid

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const tbQueuePath, tbListPath = "/queued/getqueued", "/torrents/mylist"

// tbList answers TorBox's torrent list with the given rows.
func tbList(rows ...string) string {
	return `{"success":true,"data":[` + strings.Join(rows, ",") + `]}`
}

func tbRow(id, hash, state string) string {
	return fmt.Sprintf(`{"id":%s,"hash":"%s","download_state":"%s","download_present":true,"download_finished":%t}`, id, hash, state, state == "cached")
}

// TorBox's queue is read before its list, so an item promoted from the
// queue to the list between the two reads is seen at least once.
func TestKeepObservationTorBoxOrder(t *testing.T) {
	promoted := strings.Repeat("ef", 20)
	var order []string
	s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
		order = append(order, r.URL.Path)
		moved := len(order) > 1 // the item leaves the queue after the first read
		switch {
		case r.URL.Path == tbQueuePath && !moved:
			return 200, `{"success":true,"data":[{"id":5,"hash":"` + promoted + `","type":"torrent"}]}`
		case r.URL.Path == tbListPath && moved:
			return 200, tbList(tbRow("9", promoted, "downloading"))
		}
		return 200, ""
	})
	o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
	if !slices.Equal(order, []string{tbQueuePath, tbListPath}) {
		t.Fatalf("request order %v", order)
	}
	// Both sightings are kept, each in its own namespace, torrents first.
	want := []ObservedItem{{ObservedTorrent, "9", promoted, ObservedTransfer}, {ObservedQueue, "5", promoted, ObservedTransfer}}
	if !slices.Equal(o.Rows, want) || o.Coverage != CoverageComplete || !o.QueueRead {
		t.Errorf("a promotion between the reads was missed: %+v", o)
	}
}

// Both reads decide the reading: Complete only when both are clean; a real
// error on the queue ends the reading before the list, with its retry time;
// an incomplete queue still lets the list be read. QueueRead is set only by
// a clean queue read whose rows were all identified.
func TestKeepObservationTorBoxReads(t *testing.T) {
	queued := `{"success":true,"data":[{"id":5,"hash":"` + strings.Repeat("ab", 20) + `","type":"torrent"}]}`
	listed := tbList(tbRow("1", testHash, "cached"))
	for _, c := range []struct {
		name                string
		queueStatus         int
		queue               string
		listStatus          int
		list                string
		coverage            Coverage
		queueRead, listRead bool
		rows                int
		is                  error
		retry               bool
	}{
		{"both clean", 200, queued, 200, listed, CoverageComplete, true, true, 2, nil, false},
		{"empty queue []", 200, `{"success":true,"data":[]}`, 200, listed, CoverageComplete, true, true, 1, nil, false},
		{"empty queue null", 200, `{"success":true,"data":null}`, 200, listed, CoverageComplete, true, true, 1, nil, false},
		{"empty queue 204", 204, "", 200, listed, CoverageComplete, true, true, 1, nil, false},
		{"queue answers an object", 200, `{"success":true,"data":{"message":"bad"}}`, 200, listed, CoveragePartial, false, true, 1, ErrListIncomplete, false},
		{"queue row without id", 200, `{"success":true,"data":[{"hash":"` + strings.Repeat("ab", 20) + `","type":"torrent"}]}`, 200, listed, CoveragePartial, false, true, 1, ErrListIncomplete, false},
		{"queue answer without data", 200, `{"success":true}`, 200, listed, CoveragePartial, false, true, 1, ErrListIncomplete, false},
		{"queue data an empty object", 200, `{"success":true,"data":{}}`, 200, listed, CoveragePartial, false, true, 1, ErrListIncomplete, false},
		// A raw {} is not a successful answer (no success flag): a failure.
		{"queue raw empty object", 200, `{}`, 200, listed, CoverageFailed, false, false, 0, ErrTransport, false},
		{"raw empty array", 200, `[]`, 200, listed, CoverageComplete, true, true, 1, nil, false},
		{"raw null", 200, `null`, 200, listed, CoverageComplete, true, true, 1, nil, false},
		{"queue duplicate id", 200, `{"success":true,"data":[{"id":5,"hash":"` + strings.Repeat("ab", 20) + `","type":"torrent"},{"id":5,"hash":"` + strings.Repeat("cd", 20) + `","type":"torrent"}]}`, 200, listed, CoveragePartial, false, true, 1, ErrListIncomplete, false},
		{"queue duplicate id reversed", 200, `{"success":true,"data":[{"id":5,"hash":"` + strings.Repeat("cd", 20) + `","type":"torrent"},{"id":5,"hash":"` + strings.Repeat("ab", 20) + `","type":"torrent"}]}`, 200, listed, CoveragePartial, false, true, 1, ErrListIncomplete, false},
		{"queue corrupt hash", 200, `{"success":true,"data":[{"id":5,"hash":"xyz","type":"torrent"}]}`, 200, listed, CoveragePartial, false, true, 1, ErrListIncomplete, false},
		{"queue v2-only hash", 200, `{"success":true,"data":[{"id":5,"hash":"` + strings.Repeat("a", 64) + `","type":"torrent"}]}`, 200, listed, CoverageComplete, true, true, 1, nil, false},
		{"empty queue, list refused", 200, `{"success":true,"data":[]}`, 401, `{"success":false,"error":"AUTH_ERROR"}`, CoverageFailed, false, true, 0, ErrAuth, false},
		{"queue unreadable", 200, `{"success":true,"data":"text"}`, 200, listed, CoverageFailed, false, false, 0, nil, false},
		{"queue refused", 401, `{"success":false,"error":"AUTH_ERROR"}`, 200, listed, CoverageFailed, false, false, 0, ErrAuth, false},
		{"queue rate limited", 429, `{"success":false,"error":"RATE_LIMITED"}`, 200, listed, CoverageFailed, false, false, 0, nil, true},
		{"queue outage", 503, `{"success":false,"error":"failure"}`, 200, listed, CoverageFailed, false, false, 0, nil, false},
		{"queue transport", 0, "", 200, listed, CoverageFailed, false, false, 0, nil, false},
		{"list incomplete", 200, queued, 200, `{"success":true,"data":null}`, CoveragePartial, true, true, 1, ErrListIncomplete, false},
		{"list refused", 200, queued, 401, `{"success":false,"error":"AUTH_ERROR"}`, CoveragePartial, true, true, 1, ErrAuth, false},
		{"list rate limited", 200, queued, 429, `{"success":false,"error":"RATE_LIMITED"}`, CoveragePartial, true, true, 1, nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			listRequests := 0
			s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == tbQueuePath {
					return c.queueStatus, c.queue
				}
				listRequests++
				return c.listStatus, c.list
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if o.Coverage != c.coverage || o.QueueRead != c.queueRead || (listRequests > 0) != c.listRead || len(o.Rows) != c.rows ||
				c.is != nil && !errors.Is(o.Err, c.is) || c.retry && core.SourceRetryAt(o.Err).IsZero() || c.coverage == CoverageComplete && o.Err != nil {
				t.Errorf("coverage %d, queue read %t, %d list requests, %d rows, err %v", o.Coverage, o.QueueRead, listRequests, len(o.Rows), o.Err)
			}
		})
	}
}

// The queue is read with an explicit limit. A page holding the limit or more
// is not the whole queue: its rows are kept, the reading is incomplete and
// QueueRead stays false, whether or not TorBox honours the limit.
func TestKeepObservationTorBoxQueueLimit(t *testing.T) {
	listed := tbList(tbRow("9", strings.Repeat("ef", 20), "cached"))
	for _, c := range []struct {
		name      string
		queued    int
		coverage  Coverage
		queueRead bool
	}{
		{"one below the limit", keepQueueLimit - 1, CoverageComplete, true},
		{"at the limit", keepQueueLimit, CoveragePartial, false},
		{"over the limit", keepQueueLimit + 1, CoveragePartial, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rows := make([]string, c.queued)
			for i := range rows {
				rows[i] = fmt.Sprintf(`{"id":%d,"hash":"%040x","type":"torrent"}`, i+1, i+1)
			}
			var limits []string
			s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == tbQueuePath {
					limits = append(limits, r.URL.Query().Get("limit"))
					return 200, `{"success":true,"data":[` + strings.Join(rows, ",") + `]}`
				}
				return 200, listed
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if !slices.Equal(limits, []string{strconv.Itoa(keepQueueLimit)}) {
				t.Fatalf("queue requests carried limits %q", limits)
			}
			queue := 0
			for _, r := range o.Rows {
				if r.Kind == ObservedQueue {
					queue++
				}
			}
			if o.Coverage != c.coverage || o.QueueRead != c.queueRead || queue != c.queued || len(o.Rows) != c.queued+1 ||
				(c.coverage == CoveragePartial) != errors.Is(o.Err, ErrListIncomplete) || o.CanProveAbsence() {
				t.Errorf("coverage %d, queue read %t, %d queue rows of %d, %d rows, err %v", o.Coverage, o.QueueRead, queue, c.queued, len(o.Rows), o.Err)
			}
		})
	}
}

// Ids are exact in both namespaces: a fractional id never aliases an
// integer one, and torrent 7 and queue 7 are different items.
func TestKeepObservationTorBoxExactIDs(t *testing.T) {
	other := strings.Repeat("cd", 20)
	for _, c := range []struct {
		name, queue, list string
		coverage          Coverage
		rows              []ObservedItem
	}{
		{"fraction beside its integer", `[]`, tbList(tbRow("1", testHash, "cached"), tbRow("1.5", other, "cached")), CoveragePartial,
			[]ObservedItem{{ObservedTorrent, "1", testHash, ObservedFinished}}},
		{"fraction before its integer", `[]`, tbList(tbRow("1.9", other, "cached"), tbRow("1", testHash, "cached")), CoveragePartial,
			[]ObservedItem{{ObservedTorrent, "1", testHash, ObservedFinished}}},
		{"same id in both namespaces, two hashes", `[{"id":7,"hash":"` + other + `","type":"torrent"}]`, tbList(tbRow("7", testHash, "cached")), CoverageComplete,
			[]ObservedItem{{ObservedTorrent, "7", testHash, ObservedFinished}, {ObservedQueue, "7", other, ObservedTransfer}}},
		{"queue entry of another type", `[{"id":8,"hash":"` + other + `","type":"usenet"}]`, tbList(tbRow("7", testHash, "cached")), CoverageComplete,
			[]ObservedItem{{ObservedTorrent, "7", testHash, ObservedFinished}}},
		{"fractional queue id", `[{"id":7.5,"hash":"` + other + `","type":"torrent"}]`, tbList(tbRow("7", testHash, "cached")), CoveragePartial,
			[]ObservedItem{{ObservedTorrent, "7", testHash, ObservedFinished}}},
		{"float queue id too large for an integer", `[{"id":` + obsBigNumber(249) + `,"hash":"` + other + `","type":"torrent"}]`, tbList(), CoveragePartial, nil},
		{"integer above int64", `[]`, tbList(tbRow("9223372036854775809", testHash, "cached")), CoverageComplete,
			[]ObservedItem{{ObservedTorrent, "9223372036854775809", testHash, ObservedFinished}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == tbQueuePath {
					return 200, `{"success":true,"data":` + c.queue + `}`
				}
				return 200, c.list
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if o.Coverage != c.coverage || !slices.Equal(o.Rows, c.rows) {
				t.Errorf("coverage %d, rows %+v, err %v", o.Coverage, o.Rows, o.Err)
			}
		})
	}
}

// Play's TorBox id reading is not changed by Keep's exact rule: these are
// its outputs today, beside Keep's.
func TestKeepTBIDLeavesPlayAlone(t *testing.T) {
	for _, c := range []struct{ in, play, keep string }{
		{"7", "7", "7"}, {"1.5", "1", ""}, {"7.0", "7", ""}, {"0", "", ""}, {"-1", "", ""}, {"1e3", "1000", ""},
		{"9007199254740993", "9007199254740993", "9007199254740993"},
	} {
		if got := tbID(json.Number(c.in)); got != c.play {
			t.Errorf("Play's tbID(%s) = %q, want %q", c.in, got, c.play)
		}
		if got := keepTBID(json.Number(c.in)); got != c.keep {
			t.Errorf("keepTBID(%s) = %q, want %q", c.in, got, c.keep)
		}
	}
}

// When the list keeps moving under three passes, the reading keeps the rows
// the last pass confirmed and is Partial (it used to keep none).
func TestKeepObservationTorBoxShiftRetry(t *testing.T) {
	pass := 0
	s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
		if r.URL.Path == tbQueuePath {
			return 200, ""
		}
		// Each pass sees a different first page; the second page never
		// confirms the overlap.
		if r.URL.Query().Get("offset") == "0" {
			pass++
		}
		base, start, end := pass*100000, 1, 1000
		if r.URL.Query().Get("offset") == "950" {
			base, start, end = 900000, 950, 1001
		}
		var rows []string
		for i := start; i <= end; i++ {
			rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","download_present":true,"download_finished":true}`, base+i, base+i))
		}
		return 200, tbList(rows...)
	})
	o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
	if pass != 3 || o.Coverage != CoveragePartial || !errors.Is(o.Err, ErrListIncomplete) || len(o.Rows) != 1000 ||
		o.Rows[0].ID != "300001" || o.Rows[999].ID != "301000" {
		t.Errorf("%d passes, coverage %d, %d rows, err %v", pass, o.Coverage, len(o.Rows), o.Err)
	}
	// The matcher is offered those rows, on an incomplete account.
	if inv := o.inventory(); len(inv.Items) != 1000 || !errors.Is(inv.Err, ErrListIncomplete) {
		t.Errorf("view: %d hashes, err %v", len(inv.Items), inv.Err)
	}
}

// The matcher's view changes for TorBox only where the new rules say so;
// each of these read differently on the observation model's first change.
func TestKeepInventoryTorBoxViewChanges(t *testing.T) {
	other := strings.Repeat("cd", 20)
	for _, c := range []struct {
		name, queue       string
		queueStatus       int
		list              string
		listStatus        int
		incomplete        bool
		items, otherItems []KeepItem
	}{
		{"stalled row offered as pending", `[]`, 200, tbList(`{"id":1,"hash":"` + testHash + `","download_state":"stalled (no seeds)"}`), 0, false, []KeepItem{{"1", true}}, nil},
		{"finished, not present, offered as pending", `[]`, 200,
			tbList(`{"id":1,"hash":"` + testHash + `","download_state":"completed","download_present":false,"download_finished":true}`), 0, false, []KeepItem{{"1", true}}, nil},
		{"fractional id not offered", `[]`, 200, tbList(tbRow("1.5", testHash, "cached")), 0, true, []KeepItem{}, nil},
		{"integer above int64 offered as written", `[]`, 200, tbList(tbRow("9223372036854775809", testHash, "cached")), 0, false,
			[]KeepItem{{"9223372036854775809", false}}, nil},
		{"failed row with a corrupt hash", `[]`, 200, tbList(tbRow("1", testHash, "cached"), `{"id":2,"hash":"xyz","download_state":"error"}`), 0, true,
			[]KeepItem{{"1", false}}, nil},
		{"failed row, then a finished row with its id", `[]`, 200,
			tbList(`{"id":1,"hash":"`+testHash+`","download_state":"error"}`, tbRow("1", testHash, "cached")), 0, true, []KeepItem{{"1", false}}, nil},
		{"queue refused: no list rows", `{"success":false,"error":"failure"}`, 503, tbList(tbRow("1", testHash, "cached")), 0, false, []KeepItem{}, nil},
		{"queue rows kept beside a list error", `[{"id":5,"hash":"` + other + `","type":"torrent"}]`, 200, `{"success":false,"error":"failure"}`, 503, false, []KeepItem{}, []KeepItem{{"queued:5", true}}},
		{"queue answer without data", `{"success":true}`, 200, tbList(tbRow("1", testHash, "cached")), 0, true, []KeepItem{{"1", false}}, nil},
		// A repeated id keeps its first usable row: a row now moving (a stall,
		// or completed but not yet present) is offered instead of a later
		// finished row with the same id, on an incomplete account.
		{"repeated id: a stall, then the finished row", `[]`, 200,
			tbList(`{"id":7,"hash":"`+testHash+`","download_state":"stalledUP","download_present":true}`, tbRow("7", testHash, "cached")), 0, true, []KeepItem{{"7", true}}, nil},
		{"repeated id: completed but not present, then the finished row", `[]`, 200,
			tbList(`{"id":7,"hash":"`+testHash+`","download_state":"completed","download_present":false,"download_finished":true}`, tbRow("7", testHash, "cached")), 0, true, []KeepItem{{"7", true}}, nil},
		{"stalled with both flags offered as held", `[]`, 200,
			tbList(`{"id":1,"hash":"` + testHash + `","download_state":"stalledUP","download_present":true,"download_finished":true}`), 0, false, []KeepItem{{"1", false}}, nil},
		{"promotion between the reads seen", `[{"id":5,"hash":"` + other + `","type":"torrent"}]`, 200, tbList(), 0, false, []KeepItem{}, []KeepItem{{"queued:5", true}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			reads := 0
			p := newTorBox(testKey, keepReadOptions(func(r *http.Request) (int, string) {
				reads++
				if r.URL.Path == tbQueuePath && strings.HasPrefix(c.queue, "{") {
					return c.queueStatus, c.queue // a whole answer, not a data array
				}
				if r.URL.Path == tbQueuePath {
					if reads > 1 && c.name == "promotion between the reads seen" {
						return 200, `{"success":true,"data":[]}` // promoted after the first read
					}
					if c.queueStatus != 200 {
						return c.queueStatus, c.queue
					}
					return 200, `{"success":true,"data":` + c.queue + `}`
				}
				if c.listStatus != 0 {
					return c.listStatus, c.list
				}
				return 200, c.list
			}))
			inv := KeepInventory{Items: map[string][]KeepItem{}}
			err := inv.list(keepReadContext(t.Context()), p)
			wantErr := c.incomplete || c.queueStatus != 200 || c.listStatus != 0
			if (err != nil) != wantErr || c.incomplete && !errors.Is(err, ErrListIncomplete) ||
				!slices.Equal(inv.Items[testHash], c.items) || !slices.Equal(inv.Items[other], c.otherItems) {
				t.Errorf("items %v, err %v", inv.Items, err)
			}
		})
	}
}

// A detail read is accepted only under the exact id asked for: a detail
// whose id matches only after Play's rounding is refused.
func TestKeepFilesTorBoxExactID(t *testing.T) {
	for _, c := range []struct {
		ask, id string
		ok      bool
	}{{"1", "1", true}, {"1", "1.5", false}, {"1", "1.0", false}, {"", "1.5", false}, {"1", "2", false}} {
		p := newTorBox(testKey, keepReadOptions(func(*http.Request) (int, string) {
			return 200, `{"success":true,"data":{"id":` + c.id + `,"hash":"` + testHash +
				`","download_state":"cached","download_present":true,"download_finished":true,"files":[{"name":"movie.mkv","size":9}]}}`
		}))
		files, err := keepFiles(keepReadContext(t.Context()), p, testHash, c.ask)
		if (err == nil && len(files) == 1) != c.ok {
			t.Errorf("asked %q, detail id %s: files %v, err %v", c.ask, c.id, files, err)
		}
	}
}

// The page overlap confirms only rows whose ids are written the same.
func TestKeepTorBoxOverlapExact(t *testing.T) {
	row := func(id string) []tbTorrent { return []tbTorrent{{ID: json.Number(id), Hash: testHash}} }
	for _, c := range []struct {
		a, b string
		same bool
	}{{"7", "7", true}, {"7", "7.0", false}, {"1.5", "1", false}, {"", "", false},
		// Text, not the exact rule: a malformed id confirms the overlap, and
		// the row itself is refused when it is read.
		{"1.5", "1.5", true}, {"0", "0", true}} {
		if got := sameKeepPage(row(c.a), row(c.b)); got != c.same {
			t.Errorf("%q against %q: %t", c.a, c.b, got)
		}
	}
}

// TorBox's state string decides before either flag: a terminal failure,
// then a stall (Finished only with both flags, as Play reads the row ready
// on them), then completion. Expected values written out per flag pair:
// neither, present only, finished only, both.
func TestKeepTorBoxStateFlags(t *testing.T) {
	const U, T, F, X = ObservedUnknown, ObservedTransfer, ObservedFinished, ObservedFailed
	for _, c := range []struct {
		state string
		want  [4]ObservedState
	}{
		{"cached", [4]ObservedState{U, F, T, F}},
		{"completed", [4]ObservedState{U, F, T, F}},
		{"seeding", [4]ObservedState{U, F, T, F}},
		{"downloaded", [4]ObservedState{U, F, T, F}},
		{"downloading", [4]ObservedState{T, T, T, F}},
		{"uploading", [4]ObservedState{T, T, T, F}},
		{"forcedUP", [4]ObservedState{U, F, U, F}},
		{"queued", [4]ObservedState{T, T, T, F}},
		{"paused", [4]ObservedState{T, T, T, F}},
		{"metaDL", [4]ObservedState{T, T, T, F}},
		{"checkingResumeData", [4]ObservedState{T, T, T, F}},
		{"stalledUP", [4]ObservedState{T, T, T, F}},
		{"stalledDL", [4]ObservedState{T, T, T, F}},
		{"stalled (no seeds)", [4]ObservedState{T, T, T, F}},
		{"expired", [4]ObservedState{X, X, X, X}},
		{"error", [4]ObservedState{X, X, X, X}},
		{"failed", [4]ObservedState{X, X, X, X}},
		{"missingFiles", [4]ObservedState{X, X, X, X}},
		{"reported missing", [4]ObservedState{X, X, X, X}},
		{"cancelled", [4]ObservedState{X, X, X, X}},
		{"canceled", [4]ObservedState{X, X, X, X}},
		{"other", [4]ObservedState{U, U, U, F}},
		{"", [4]ObservedState{U, U, U, F}},
	} {
		for i, flags := range [4][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
			r := tbTorrent{DownloadState: c.state, DownloadPresent: flags[0], DownloadFinished: flags[1]}
			if got := classifyKeepRow(r); got != c.want[i] {
				t.Errorf("%q present %t finished %t: %d, want %d", c.state, flags[0], flags[1], got, c.want[i])
			}
		}
	}
}

// A stall is read for import only with both flags; otherwise it is moving.
func TestKeepFilesTorBoxStalled(t *testing.T) {
	for _, c := range []struct {
		flags string
		ok    bool
	}{{`"download_present":true,"download_finished":true`, true}, {`"download_present":true`, false}, {`"download_finished":true`, false}} {
		p := newTorBox(testKey, keepReadOptions(func(*http.Request) (int, string) {
			return 200, `{"success":true,"data":{"id":1,"hash":"` + testHash + `","download_state":"stalledUP",` + c.flags + `,"files":[{"name":"movie.mkv","size":9}]}}`
		}))
		files, err := keepFiles(keepReadContext(t.Context()), p, testHash, "1")
		if (err == nil && len(files) == 1) != c.ok {
			t.Errorf("%s: files %v, err %v", c.flags, files, err)
		}
	}
}

// tbPager answers TorBox's list by offset and limit from rows.
func tbPager(rows []string) func(*http.Request) string {
	return func(r *http.Request) string {
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		off = min(off, len(rows))
		return tbList(rows[off:min(off+limit, len(rows))]...)
	}
}

// The queue is read first but admitted after the list, so with a queued
// item and a full bound of torrents the matcher is offered exactly the
// torrents, as before the queue moved.
func TestKeepInventoryTorBoxBoundWithQueue(t *testing.T) {
	other := strings.Repeat("cd", 20)
	var rows []string
	for i := 1; i <= rdListMaxRows; i++ {
		rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","download_state":"cached","download_present":true,"download_finished":true}`, i, i))
	}
	page := tbPager(rows)
	p := newTorBox(testKey, keepReadOptions(func(r *http.Request) (int, string) {
		if r.URL.Path == tbQueuePath {
			return 200, `{"success":true,"data":[{"id":5,"hash":"` + other + `","type":"torrent"}]}`
		}
		return 200, page(r)
	}))
	var o Observation
	o.Err = o.list(keepReadContext(t.Context()), p)
	inv := o.inventory()
	if !errors.Is(inv.Err, ErrListIncomplete) || len(inv.Items) != rdListMaxRows || len(inv.Items[other]) != 0 ||
		!slices.Equal(inv.Items[fmt.Sprintf("%040x", rdListMaxRows)], []KeepItem{{fmt.Sprint(rdListMaxRows), false}}) {
		t.Errorf("%d hashes, queued %v, err %v", len(inv.Items), inv.Items[other], inv.Err)
	}
	// The queue row the bound left out is not queue evidence.
	if o.QueueRead {
		t.Error("queue read with a row left out")
	}
}

// A real error on a later list page ends the reading with that error; the
// first page and the queue rows already read are kept.
func TestKeepObservationTorBoxListPageTwo(t *testing.T) {
	other := strings.Repeat("cd", 20)
	var rows []string
	for i := 1; i <= 1000; i++ {
		rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","download_state":"cached","download_present":true,"download_finished":true}`, i, i))
	}
	var paths []string
	s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
		paths = append(paths, r.URL.Path+"?"+r.URL.Query().Get("offset"))
		switch {
		case r.URL.Path == tbQueuePath:
			return 200, `{"success":true,"data":[{"id":5,"hash":"` + other + `","type":"torrent"}]}`
		case r.URL.Query().Get("offset") == "0":
			return 200, tbList(rows...)
		}
		return 503, `{"success":false,"error":"failure"}`
	})
	o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
	if o.Coverage != CoveragePartial || o.Err == nil || errors.Is(o.Err, ErrListIncomplete) || len(o.Rows) != 1001 ||
		o.Rows[1000] != (ObservedItem{ObservedQueue, "5", other, ObservedTransfer}) || !o.QueueRead ||
		!slices.Equal(paths, []string{tbQueuePath + "?", tbListPath + "?0", tbListPath + "?950"}) {
		t.Errorf("coverage %d, %d rows, queue read %t, err %v, requests %v", o.Coverage, len(o.Rows), o.QueueRead, o.Err, paths)
	}
}

// A list that never ends stops at a page count past the row bound: the
// bound's worth of distinct ids is read, then the reading is incomplete.
func TestKeepObservationTorBoxPageCap(t *testing.T) {
	pages := 0
	s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
		if r.URL.Path == tbQueuePath {
			return 200, ""
		}
		pages++
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		var rows []string
		for i := off + 1; i <= off+1000; i++ {
			rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","download_state":"cached","download_present":true,"download_finished":true}`, i, i))
		}
		return 200, tbList(rows...)
	})
	o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
	if pages != rdListMaxRows/950+1 || o.Coverage != CoveragePartial || !errors.Is(o.Err, ErrListIncomplete) || len(o.Rows) != rdListMaxRows {
		t.Errorf("%d pages, coverage %d, %d rows, err %v", pages, o.Coverage, len(o.Rows), o.Err)
	}
}

// A list page longer than asked for, or a later page too short to hold the
// overlap, leaves the listing incomplete (three passes for the short one).
func TestKeepObservationTorBoxPageShape(t *testing.T) {
	rowsFrom := func(from, n int) string {
		var rows []string
		for i := from; i < from+n; i++ {
			rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","download_state":"cached","download_present":true,"download_finished":true}`, i, i))
		}
		return tbList(rows...)
	}
	for _, c := range []struct {
		name  string
		page  func(offset string) string
		lists int
	}{
		{"page longer than the limit", func(string) string { return rowsFrom(1, 1001) }, 1},
		{"later page shorter than the overlap", func(offset string) string {
			if offset == "0" {
				return rowsFrom(1, 1000)
			}
			return rowsFrom(951, 10)
		}, 6},
	} {
		t.Run(c.name, func(t *testing.T) {
			lists := 0
			s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == tbQueuePath {
					return 200, ""
				}
				lists++
				return 200, c.page(r.URL.Query().Get("offset"))
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if o.Coverage == CoverageComplete || !errors.Is(o.Err, ErrListIncomplete) || lists != c.lists {
				t.Errorf("coverage %d, err %v, %d list requests", o.Coverage, o.Err, lists)
			}
		})
	}
}

// TorBox follows the observation rules: a failed row is kept, an unknown row
// concerns its own hash, and an integer queue id is kept as written within
// the view's 256 bytes with "queued:" in front. (Moved from the earlier
// providers' test.)
func TestKeepObservationTorBoxRowCases(t *testing.T) {
	for _, c := range []struct {
		name, path, body string
		coverage         Coverage
		rows             []ObservedItem
	}{
		{"failed", tbListPath, `{"success":true,"data":[{"id":1,"hash":"H","download_state":"error"}]}`, CoverageComplete,
			[]ObservedItem{{ObservedTorrent, "1", testHash, ObservedFailed}}},
		{"unknown", tbListPath, `{"success":true,"data":[{"id":1,"hash":"H","download_state":"weird"}]}`, CoverageComplete,
			[]ObservedItem{{ObservedTorrent, "1", testHash, ObservedUnknown}}},
		{"queue id at the bound", tbQueuePath, `{"success":true,"data":[{"id":1` + strings.Repeat("0", 248) + `,"hash":"H","type":"torrent"}]}`,
			CoverageComplete, []ObservedItem{{ObservedQueue, "1" + strings.Repeat("0", 248), testHash, ObservedTransfer}}},
		{"queue id past the bound", tbQueuePath, `{"success":true,"data":[{"id":1` + strings.Repeat("0", 249) + `,"hash":"H","type":"torrent"}]}`, CoveragePartial, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := strings.ReplaceAll(c.body, `H"`, testHash+`"`)
			s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == c.path {
					return 200, body
				}
				return 200, ""
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if o.Coverage != c.coverage || !slices.Equal(o.Rows, c.rows) || c.coverage == CoveragePartial && !errors.Is(o.Err, ErrListIncomplete) {
				t.Errorf("%+v", o)
			}
		})
	}
}

// tbBaseListRequests is how many list requests the earlier reading made on
// a stable account of n torrents: pages of 1,000 overlapping by 50, ending on
// a short page or once the rows read passed the bound.
func tbBaseListRequests(n int) int {
	requests := 0
	for offset := 0; ; offset += 950 {
		requests++
		read := offset + min(1000, max(0, n-offset))
		if read > rdListMaxRows || read < offset+1000 {
			return requests
		}
	}
}

// The list costs no more requests than the earlier reading did: the same
// count for a stable account of any size, the same when a late page's
// overlap fails on every pass, and exactly one pass more when it fails once.
func TestKeepObservationTorBoxRequestBudget(t *testing.T) {
	list := func(n int, shiftAt func(offset, pass int) bool) (int, Observation) {
		lists, pass := 0, 0
		s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
			if r.URL.Path == tbQueuePath {
				return 200, ""
			}
			lists++
			off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			if off == 0 {
				pass++
			}
			from := off + 1
			if shiftAt(off, pass) {
				from++ // the list moved: the overlap does not confirm
			}
			var rows []string
			for i := from; i <= min(off+1000, n); i++ {
				rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","download_state":"cached","download_present":true,"download_finished":true}`, i, i))
			}
			return 200, tbList(rows...)
		})
		return lists, s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
	}
	never := func(int, int) bool { return false }
	for _, n := range []int{rdListMaxRows, 16200, 16500, 17100} {
		if lists, o := list(n, never); lists != tbBaseListRequests(n) || len(o.Rows) != rdListMaxRows {
			t.Errorf("%d torrents: %d list requests, earlier %d; %d rows", n, lists, tbBaseListRequests(n), len(o.Rows))
		}
	}
	// The overlap of the last page fails on every pass: three passes, each
	// stopping there, as before.
	if lists, o := list(17100, func(off, _ int) bool { return off == 15200 }); lists != 3*tbBaseListRequests(17100) || o.Coverage != CoveragePartial {
		t.Errorf("late shift every pass: %d list requests, earlier %d", lists, 3*tbBaseListRequests(17100))
	}
	// A late page's overlap fails once: that pass up to it, then a full pass.
	if lists, o := list(5000, func(off, pass int) bool { return off == 3800 && pass == 1 }); lists != 5+6 || o.Coverage != CoverageComplete || len(o.Rows) != 5000 {
		t.Errorf("late shift once: %d list requests, coverage %d, %d rows", lists, o.Coverage, len(o.Rows))
	}
}
