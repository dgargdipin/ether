package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestDebridLinkCompletionKeepsPlayBehavior(t *testing.T) {
	for _, c := range []struct {
		status, percent int
		play, keep      bool
	}{
		{99, 40, false, false},
		{100, 40, true, true},
		{101, 40, false, true},
		{101, 100, true, true},
		{4, 40, false, false},
		{4, 100, true, true},
		{0, 100, true, true},
		{0, 0, false, false},
	} {
		play := dlComplete(&dlTorrent{Status: c.status, DownloadPercent: c.percent})
		var r keepDLRow
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"id":"1","status":%d,"downloadPercent":%d}`, c.status, c.percent)), &r); err != nil {
			t.Fatal(err)
		}
		keep := classifyKeepRow(r)
		if play != c.play || (keep == ObservedFinished) != c.keep || keep != ObservedFinished && keep != ObservedTransfer {
			t.Errorf("status %d, progress %d: Play complete %t, Keep %v, want Play complete %t and Keep finished %t", c.status, c.percent, play, keep, c.play, c.keep)
		}
	}
}

func TestKeepObservationPartialContent(t *testing.T) {
	for _, tc := range []struct {
		kind        string
		empty, held string
	}{
		{config.DebridAllDebrid, obsEmpty["/v4.1/magnet/status"],
			`{"status":"success","data":{"magnets":[{"id":7,"hash":"` + testHash + `","statusCode":4}]}}`},
		{config.DebridTorrin, obsEmpty[torrinJobsPath], `[{"id":"7","info_hash":"` + testHash + `","status":"complete"}]`},
	} {
		for _, body := range []struct {
			name, payload string
			rows          int
		}{
			{"empty", tc.empty, 0},
			{"positive row", tc.held, 1},
		} {
			t.Run(tc.kind+"/"+body.name, func(t *testing.T) {
				s, _ := obsService(t, []string{tc.kind}, func(_ string, _ *http.Request) (int, string) {
					return http.StatusPartialContent, body.payload
				})
				got := s.ObserveKeepAccounts(t.Context(), func(context.Context) (time.Time, error) { return obsTime, nil })[0]
				if got.Coverage != CoveragePartial || !errors.Is(got.Err, ErrListIncomplete) || got.CanProveAbsence() || len(got.Rows) != body.rows {
					t.Fatalf("partial listing: coverage %v, error %v, can prove absence %t, rows %v", got.Coverage, got.Err, got.CanProveAbsence(), got.Rows)
				}
				if body.rows == 1 && (!got.CanShowPresence() || got.Rows[0] != (ObservedItem{ObservedTorrent, "7", testHash, ObservedFinished})) {
					t.Fatalf("partial listing lost its positive evidence: %v", got.Rows)
				}
			})
		}
	}
}

// Debrid-Link's state rule as a table written by hand: maintenance (srvMaint)
// and status across every progress form, each row judged alone. U Unknown,
// T moving, F finished. A status decides first (100 or more is finished,
// combined values included, whatever the progress); a missing or null status
// or progress reads as absent; a progress of 100 or more is finished, as
// Play's dlComplete reads it; a value that is not a number, is below 0, only
// rounds to 100, or is too long or too large to read cheaply is Unknown.
func TestKeepDebridLinkStateTable(t *testing.T) {
	percents := []string{"", `"downloadPercent":null`, `"downloadPercent":0`, `"downloadPercent":50`, `"downloadPercent":99.5`,
		`"downloadPercent":100`, `"downloadPercent":100.0`, `"downloadPercent":1e2`, `"downloadPercent":150`, `"downloadPercent":1e20`,
		`"downloadPercent":-1`, `"downloadPercent":"50"`, `"downloadPercent":true`, `"downloadPercent":99.999999999999999`,
		`"downloadPercent":1e400`, `"downloadPercent":1e21`, `"downloadPercent":1e-21`, `"downloadPercent":50.00000000000000000000000000000000000000000000000001`}
	letter := map[ObservedState]byte{ObservedUnknown: 'U', ObservedTransfer: 'T', ObservedFinished: 'F', ObservedFailed: 'X'}
	for _, c := range []struct {
		maint  bool
		status string
		want   string // one letter per progress above
	}{
		{false, "", "TTTTTFFFFFUUUUUUUU"},
		{false, `"status":null`, "TTTTTFFFFFUUUUUUUU"},
		{false, `"status":-1`, "UUUUUUUUUUUUUUUUUU"},
		{false, `"status":0`, "TTTTTFFFFFUUUUUUUU"},
		{false, `"status":1`, "TTTTTFFFFFUUUUUUUU"},
		{false, `"status":4`, "TTTTTFFFFFUUUUUUUU"},
		{false, `"status":8`, "TTTTTFFFFFUUUUUUUU"},
		{false, `"status":99`, "TTTTTFFFFFUUUUUUUU"},
		{false, `"status":"4"`, "UUUUUUUUUUUUUUUUUU"},
		{false, `"status":4.5`, "UUUUUUUUUUUUUUUUUU"},
		{false, `"status":1e2`, "UUUUUUUUUUUUUUUUUU"},
		{false, `"status":100`, "FFFFFFFFFFFFFFFFFF"},
		{false, `"status":101`, "FFFFFFFFFFFFFFFFFF"},
		{false, `"status":104`, "FFFFFFFFFFFFFFFFFF"},
		{false, `"status":108`, "FFFFFFFFFFFFFFFFFF"},
		{true, "", "UUUUUUUUUUUUUUUUUU"},
		{true, `"status":4`, "UUUUUUUUUUUUUUUUUU"},
		{true, `"status":100`, "UUUUUUUUUUUUUUUUUU"},
	} {
		got := ""
		for _, pc := range percents {
			fields := []string{`"id":"1"`}
			for _, f := range []string{c.status, pc} {
				if f != "" {
					fields = append(fields, f)
				}
			}
			if c.maint {
				fields = append(fields, `"srvMaint":true`)
			}
			var r keepDLRow
			if err := json.Unmarshal([]byte("{"+strings.Join(fields, ",")+"}"), &r); err != nil {
				t.Fatalf("%v: %v", fields, err)
			}
			got += string(letter[classifyKeepRow(r)])
		}
		if got != c.want {
			t.Errorf("maint %t, status %q: %s, want %s", c.maint, c.status, got, c.want)
		}
	}
}

// Debrid-Link's detail read for Keep decodes its row as the listing does:
// a row the listing calls finished keeps its files whatever is written in
// a field Keep does not read; Play's errors and gone answer are kept.
func TestKeepFilesDebridLinkDetail(t *testing.T) {
	file := `"files":[{"id":"f","name":"m.mkv","size":9,"downloadUrl":"u","downloadPercent":%s}]`
	for _, c := range []struct {
		name, row string // "" row: the detail lists nothing
		files     int
		err       string
		is        error
	}{
		{"finished", `"status":100,"downloadPercent":100,` + fmt.Sprintf(file, "100"), 1, "", nil},
		{"progress written 100.0", `"status":4,"downloadPercent":100.0,` + fmt.Sprintf(file, "100"), 1, "", nil},
		{"status 100, progress a string", `"status":100,"downloadPercent":"unknown",` + fmt.Sprintf(file, "100"), 1, "", nil},
		{"file progress a string", `"status":100,` + fmt.Sprintf(file, `"x"`), 1, "", nil},
		{"name a number", `"status":100,"name":5,` + fmt.Sprintf(file, "100"), 1, "", nil},
		{"moving", `"status":4,"downloadPercent":50,` + fmt.Sprintf(file, "50"), 0, "", ErrListIncomplete},
		{"zip", `"status":100,"isZip":true,` + fmt.Sprintf(file, "100"), 0, "", ErrListIncomplete},
		{"zip unreadable", `"status":100,"isZip":"x",` + fmt.Sprintf(file, "100"), 0, "debrid-link: unexpected torrent list", nil},
		{"gone", "", 0, "", ErrGone},
		{"refused", "refused", 0, "", ErrAuth},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridDebridLink}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Query().Get("ids") == "" {
					return 200, `{"success":true,"value":[{"id":"1","hashString":"` + testHash + `","status":100}]}`
				}
				if c.row == "" {
					return 200, `{"success":true,"value":[]}`
				}
				if c.row == "refused" {
					return 401, `{"success":false,"error":"badToken"}`
				}
				return 200, `{"success":true,"value":[{"id":"1","hashString":"` + testHash + `",` + c.row + `}]}`
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			files, err := o.Files(keepReadContext(t.Context()), testHash, "1")
			switch {
			case c.is != nil && (!errors.Is(err, c.is) || c.is == ErrListIncomplete && err != ErrListIncomplete),
				c.err != "" && (err == nil || err.Error() != c.err),
				c.is == nil && c.err == "" && (err != nil || len(files) != c.files):
				t.Errorf("files %v, err %v", files, err)
			}
		})
	}
}

// dlPage is a Debrid-Link list answer of rows first..last (status 4, 50%).
func dlPage(first, last int) string {
	var rows []string
	for i := first; i <= last; i++ {
		rows = append(rows, fmt.Sprintf(`{"id":"%d","hashString":"%040x","status":4,"downloadPercent":50}`, i, i))
	}
	return `{"success":true,"value":[` + strings.Join(rows, ",") + `]}`
}

// Debrid-Link is read with the earlier single request (perPage=100, no
// page) for any account size; a full page is the earlier incomplete-list
// result, untimed.
func TestKeepObservationDebridLinkOneRequest(t *testing.T) {
	type call struct{ page, perPage string }
	read := func(t *testing.T, answer func() (int, string)) (Observation, []call) {
		var calls []call
		s, _ := obsService(t, []string{config.DebridDebridLink}, func(_ string, r *http.Request) (int, string) {
			q := r.URL.Query()
			calls = append(calls, call{q.Get("page"), q.Get("perPage")})
			if _, has := q["page"]; has {
				t.Error("a page number was asked for")
			}
			return answer()
		})
		return s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0], calls
	}
	for _, c := range []struct {
		items, rows int
		coverage    Coverage
	}{
		{0, 0, CoverageComplete}, {99, 99, CoverageComplete}, {100, 100, CoveragePartial}, {101, 100, CoveragePartial}, {1500, 100, CoveragePartial},
	} {
		o, calls := read(t, func() (int, string) { return 200, dlPage(1, min(c.items, 100)) })
		if len(calls) != 1 || calls[0] != (call{"", "100"}) || len(o.Rows) != c.rows || o.Coverage != c.coverage {
			t.Errorf("%d items: requests %+v (earlier 1), %d rows, coverage %d", c.items, calls, len(o.Rows), o.Coverage)
		}
		if c.items >= 100 && o.Err != ErrListIncomplete {
			t.Errorf("%d items: err %v", c.items, o.Err)
		}
	}
	// The list request goes out as before, even when the account was
	// disabled during its lookup (the earlier reading sent it too).
	t.Run("account disabled during the lookup", func(t *testing.T) {
		var s *Service
		lists := 0
		s, _ = obsServiceH(t, []string{config.DebridDebridLink}, func(_ string, r *http.Request) (int, string, http.Header) {
			lists++
			return 200, dlPage(1, 100), nil
		})
		dl := s.entries[0].p.(*debridLink)
		inner := dl.opts.HTTPClient.Transport
		dl.opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/account/infos" {
				cfg := s.entries[0].config()
				cfg.Enabled = false
				s.entries[0].cfg.Store(&cfg)
			}
			return inner.RoundTrip(r)
		})}
		o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
		if lists != 1 || len(o.Rows) != 100 || o.Coverage != CoveragePartial || o.Err != ErrListIncomplete {
			t.Errorf("%d list requests, %d rows, coverage %d, err %v", lists, len(o.Rows), o.Coverage, o.Err)
		}
	})
	for _, c := range []struct {
		name   string
		answer string
		rows   int
	}{
		{"longer than asked", dlPage(1, 101), 101},
		{"null", `{"success":true,"value":null}`, 0},
		{"not a list", `{"success":true,"value":{"x":1}}`, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, calls := read(t, func() (int, string) { return 200, c.answer })
			if len(calls) != 1 || len(o.Rows) != c.rows || o.Coverage != CoveragePartial || o.Err != ErrListIncomplete {
				t.Errorf("%d requests, %d rows, coverage %d, err %v", len(calls), len(o.Rows), o.Coverage, o.Err)
			}
		})
	}
}

// matcherWait is what the matcher makes of an account's error: the verdict
// (match/step.go: AccountUnreadable when the error is not a slot wait and
// carries no time), the reason and the next-try time
// (runner/transition.go: the source's retry time, when there is one).
func matcherWait(err error) (unreadable, slot bool, retry time.Time) {
	retry = core.SourceRetryAt(err)
	slot = errors.Is(err, core.ErrWaitingForSlot)
	return !slot && retry.IsZero(), slot, retry
}

// A Debrid-Link error on the list request is the earlier reading's own: the
// same message, classes, verdict, reason and next try.
func TestKeepObservationDebridLinkErrors(t *testing.T) {
	type answer func() (int, string, http.Header)
	errs := []struct {
		name string
		fail answer // nil: the request is refused by the account's own share
	}{
		{"flood", func() (int, string, http.Header) { return 503, `{"success":false,"error":"floodDetected"}`, nil }},
		{"flood with Retry-After", func() (int, string, http.Header) {
			return 503, `{"success":false,"error":"floodDetected"}`, http.Header{"Retry-After": {"60"}}
		}},
		{"rate limit", func() (int, string, http.Header) { return 429, `{"success":false,"error":"x"}`, nil }},
		{"transport", func() (int, string, http.Header) { return 0, "", nil }},
		{"refused", func() (int, string, http.Header) { return 401, `{"success":false,"error":"badToken"}`, nil }},
		{"share refusal", nil},
	}
	for _, c := range errs {
		t.Run(c.name, func(t *testing.T) {
			listing := func(r *http.Request) (int, string, http.Header) {
				if c.fail != nil && r.URL.Path == "/seedbox/list" {
					return c.fail()
				}
				return 200, dlPage(1, 100), nil
			}
			// The share refusal: the account's window is spent but for
			// the lookup, so the list request is the first refused.
			used := func(n int) int { return 0 }
			if c.fail == nil {
				used = func(n int) int { return n - 1 }
			}
			s, _ := dlWindowService(t, listing, used)
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			// The earlier reading: the lookup, then the same request.
			twin, dl := dlWindowService(t, listing, used)
			if _, err := dl.Account(dlKeepCtx(t)); err != nil {
				t.Fatal(err)
			}
			_, err := dl.do(dlKeepCtx(t), apiRequest{method: http.MethodGet, path: "/seedbox/list", query: url.Values{"perPage": {"100"}}})
			want := twin.entries[0].withCooldown(err)
			if o.Err == nil || want == nil || o.Err.Error() != want.Error() {
				t.Fatalf("err %v, want %v", o.Err, want)
			}
			gu, gs, gr := matcherWait(o.Err)
			wu, ws, wr := matcherWait(want)
			if gu != wu || gs != ws || !gr.Equal(wr) {
				t.Errorf("matcher: %t %t %v, want %t %t %v", gu, gs, gr, wu, ws, wr)
			}
			for _, class := range []error{ErrRateLimited, ErrAuth, core.ErrWaitingForSlot, ErrListIncomplete, ErrTransport} {
				if errors.Is(o.Err, class) != errors.Is(want, class) {
					t.Errorf("class %v: %t", class, errors.Is(o.Err, class))
				}
			}
		})
	}
}

// A matching finished item on a full first page, with the account's
// background window nearly spent: its detail read is admitted, or refused,
// exactly as after the earlier reading's two requests.
func TestKeepObservationDebridLinkWindow(t *testing.T) {
	finished := `{"id":"1","hashString":"` + testHash + `","status":100,"downloadPercent":100,"files":[{"id":"f","name":"m.mkv","size":9,"downloadUrl":"u"}]}`
	listing := func(r *http.Request) (int, string, http.Header) {
		if r.URL.Query().Get("ids") == "1" {
			return 200, `{"success":true,"value":[` + finished + `]}`, nil
		}
		page := dlPage(2, 100)
		return 200, strings.Replace(page, `"value":[`, `"value":[`+finished+`,`, 1), nil
	}
	for _, left := range []int{3, 2, 1} {
		t.Run(fmt.Sprintf("%d left", left), func(t *testing.T) {
			used := func(n int) int { return n - left }
			s, _ := dlWindowService(t, listing, used)
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if left > 1 && (len(o.Rows) != 100 || o.Err != ErrListIncomplete) {
				t.Fatalf("%d rows, err %v", len(o.Rows), o.Err)
			}
			files, err := o.Files(keepReadContext(t.Context()), testHash, "1")
			// The earlier reading: the lookup, the list request, then the
			// detail read (Play's torrent).
			_, dl := dlWindowService(t, listing, used)
			_, werr := dl.Account(dlKeepCtx(t))
			if werr == nil {
				_, werr = dl.do(dlKeepCtx(t), apiRequest{method: http.MethodGet, path: "/seedbox/list", query: url.Values{"perPage": {"100"}}})
			}
			if left > 1 {
				_, werr = dl.torrent(dlKeepCtx(t), "1")
			}
			if (err == nil) != (werr == nil) || (err == nil) != (left == 3) || len(files) != map[bool]int{true: 1}[left == 3] {
				t.Fatalf("detail %v (%d files), earlier %v", err, len(files), werr)
			}
			if left == 2 && err.Error() != werr.Error() {
				t.Errorf("detail %v, earlier %v", err, werr)
			}
			gu, gs, gr := matcherWait(err)
			wu, ws, wr := matcherWait(werr)
			if err != nil && (gu != wu || gs != ws || !gr.Equal(wr)) {
				t.Errorf("matcher: %t %t %v, want %t %t %v", gu, gs, gr, wu, ws, wr)
			}
		})
	}
}

func dlKeepCtx(t *testing.T) context.Context {
	return core.WithIndexerPurpose(core.WithKeptBackground(keepReadContext(t.Context())), core.IndexerPurposeKeep)
}

// dlWindowService is a Debrid-Link service on a fixed clock, its account
// pacer set as UpdateConfig sets it, with used(n) of the n background
// reads its window allows already spent.
func dlWindowService(t *testing.T, listing func(*http.Request) (int, string, http.Header), used func(n int) int) (*Service, *debridLink) {
	t.Helper()
	fixed := func() time.Time { return obsTime }
	build := func() (*Service, *debridLink) {
		s, _ := obsServiceH(t, []string{config.DebridDebridLink}, func(_ string, r *http.Request) (int, string, http.Header) { return listing(r) })
		s.now = fixed
		dl := s.entries[0].p.(*debridLink)
		dl.pace.now = fixed
		s.entries[0].api = dl.accountPace()
		return s, dl
	}
	_, probe := build()
	n := 0
	for ; n < 1000; n++ {
		if _, err := probe.Account(dlKeepCtx(t)); err != nil {
			break
		}
	}
	s, dl := build()
	for range used(n) {
		if _, err := dl.Account(dlKeepCtx(t)); err != nil {
			t.Fatal(err)
		}
	}
	return s, dl
}

// Offcloud's history links, read as before: an http or https link is not
// Keep's; any other link is read for its info hash, a base32 btih as its
// hex; a link of another scheme whose raw query has no xt parameter is
// skipped; an identity that cannot be read, or a named one the parser
// drops, leaves the reading incomplete.
func TestKeepObservationOffcloudLinks(t *testing.T) {
	b32 := strings.Repeat("VK", 16) // 0xaa repeated
	aa := strings.Repeat("aa", 20)
	for _, c := range []struct {
		name, link string
		coverage   Coverage
		hash       string // the second row's hash when kept
	}{
		{"hex btih", "magnet:?xt=urn:btih:" + aa, CoverageComplete, aa},
		{"upper hex btih", "magnet:?xt=urn:btih:" + strings.ToUpper(aa), CoverageComplete, aa},
		{"base32 btih", "magnet:?xt=urn:btih:" + b32, CoverageComplete, aa},
		{"lower base32 btih", "magnet:?xt=urn:btih:" + strings.ToLower(b32), CoverageComplete, aa},
		{"upper scheme", "MAGNET:?xt=urn:btih:" + aa, CoverageComplete, aa},
		{"hybrid", "magnet:?xt=urn:btmh:1220" + strings.Repeat("b", 64) + "&xt=urn:btih:" + aa, CoverageComplete, aa},
		{"v2 only", "magnet:?xt=urn:btmh:1220" + strings.Repeat("b", 64), CoverageComplete, ""},
		{"btmh of v1 length", "magnet:?xt=urn:btmh:1220" + aa, CoveragePartial, ""},
		{"https", "https://example.invalid/file.zip", CoverageComplete, ""},
		{"ftp", "ftp://example.invalid/file", CoverageComplete, ""},
		{"ftp with a btih", "ftp://example.invalid/?xt=urn:btih:" + aa, CoverageComplete, aa},
		{"other scheme with a corrupt btih", "x:?xt=urn:btih:xyz", CoveragePartial, ""},
		{"other scheme with a btmh of v1 length", "x:?xt=urn:btmh:1220" + aa, CoveragePartial, ""},
		{"ftp naming a btih the parser drops", "ftp://example.invalid/?xt=urn:btih:%zz", CoveragePartial, ""},
		{"ftp naming a hash after a semicolon", "ftp://example.invalid/?a=1;xt=urn:btih:" + aa, CoveragePartial, ""},
		{"ftp with an undecodable key", "ftp://example.invalid/?%zz=1", CoveragePartial, ""},
		{"ftp with an xt of another kind", "ftp://example.invalid/?xt=urn:sha1:abc", CoveragePartial, ""},
		{"ftp with an upper XT", "ftp://example.invalid/?XT=urn:btih:" + aa, CoveragePartial, ""},
		{"ftp with an xt before another parameter", "ftp://example.invalid/?xt=urn:sha1:abc&dn=name", CoveragePartial, ""},
		{"ftp with an unrelated undecodable value", "ftp://example.invalid/?a=%zz", CoverageComplete, ""},
		{"http with a btih", "http://example.invalid/?xt=urn:btih:" + aa, CoverageComplete, ""},
		{"no scheme", aa, CoveragePartial, ""},
		{"no scheme, btih query", "?xt=urn:btih:" + aa, CoverageComplete, aa},
		{"empty", "", CoveragePartial, ""},
		{"magnet without xt", "magnet:?dn=name", CoveragePartial, ""},
		{"corrupt btih", "magnet:?xt=urn:btih:xyz", CoveragePartial, ""},
		{"btih of 33 base32", "magnet:?xt=urn:btih:" + b32 + "A", CoveragePartial, ""},
		{"unparsable", "magnet:?xt=%zz", CoveragePartial, ""},
		{"unparsable scheme", "1http://x", CoveragePartial, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridOffcloud}, func(_ string, r *http.Request) (int, string) {
				link, _ := json.Marshal(c.link)
				return 200, `[{"requestId":"1","originalLink":"magnet:?xt=urn:btih:` + testHash + `","status":"downloaded"},` +
					`{"requestId":"2","originalLink":` + string(link) + `,"status":"downloaded"}]`
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			want := []ObservedItem{{ObservedTorrent, "1", testHash, ObservedFinished}}
			if c.hash != "" {
				want = append(want, ObservedItem{ObservedTorrent, "2", c.hash, ObservedFinished})
			}
			if o.Coverage != c.coverage || !slices.Equal(o.Rows, want) || o.CanProveAbsence() {
				t.Errorf("%+v", o)
			}
		})
	}
}

// The accounts read are the ones active when the walk starts, as before: an
// account disabled while an earlier one is read is still in the walk and
// is refused there, so the matcher's verdict and resume digest are the
// earlier ones.
func TestKeepObservationReloadDuringReading(t *testing.T) {
	var s *Service
	var requests map[string]*atomic.Int32
	kinds := []string{config.DebridRealDebrid + "#a", config.DebridRealDebrid + "#b"}
	s, requests = obsService(t, kinds, func(kind string, r *http.Request) (int, string) {
		if kind == kinds[0] {
			cfg := s.entries[1].config()
			cfg.Enabled = false
			s.entries[1].cfg.Store(&cfg)
		}
		return 200, ""
	})
	inv := s.KeepInventories(keepReadContext(t.Context()))
	if len(inv) != 2 || inv[0].Err != nil || inv[1].ProviderID != "id-"+kinds[1] || inv[1].Err != ErrListIncomplete || requests[kinds[1]].Load() != 0 {
		t.Fatalf("%d inventories: %+v", len(inv), inv)
	}
}

// A reading's error is the provider path's own for every pause and limit:
// the breaker's own check, the same message, class and retry time (or
// none), so the matcher's view is the earlier one. Clocks are injected.
func TestKeepObservationPausesAreTheProviderPaths(t *testing.T) {
	fixed := func() time.Time { return obsTime }
	check := func(t *testing.T, o Observation, wantErr error, retry time.Time) {
		t.Helper()
		if o.Err == nil || o.Err.Error() != wantErr.Error() || !core.SourceRetryAt(o.Err).Equal(retry) {
			t.Errorf("err %v (retry %v), want %v (retry %v)", o.Err, core.SourceRetryAt(o.Err), wantErr, retry)
		}
		if inv := o.inventory(); inv.Err != o.Err {
			t.Errorf("view error %v", inv.Err)
		}
	}
	for _, kind := range obsListingKinds {
		for _, state := range []string{"backoff", "auth_failed"} {
			t.Run(kind+"/"+state, func(t *testing.T) {
				s, requests := obsService(t, []string{kind}, nil)
				s.now = fixed
				e := s.entries[0]
				until := obsTime.Add(10 * time.Minute)
				e.mu.Lock()
				e.state, e.until, e.lastError = state, until, "provider outage"
				e.mu.Unlock()
				o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
				check(t, o, e.blocked(obsTime), time.Time{})
				if errors.Is(o.Err, ErrAuth) != (state == "auth_failed") || requests[kind].Load() != 0 {
					t.Errorf("class or requests: %v, %d", o.Err, requests[kind].Load())
				}
				if _, err := o.Files(keepReadContext(t.Context()), testHash, "1"); err == nil || !core.SourceRetryAt(err).IsZero() {
					t.Errorf("detail read: %v", err)
				}
			})
		}
	}
	t.Run("pacer cooldown", func(t *testing.T) {
		s, _ := obsService(t, []string{config.DebridRealDebrid}, nil)
		s.now = fixed
		e := s.entries[0]
		e.api = &accountPacer{kind: config.DebridRealDebrid, now: fixed}
		e.api.pause(3 * time.Minute)
		e.mu.Lock()
		e.state, e.until, e.lastError = "backoff", obsTime.Add(10*time.Minute), "provider outage"
		e.mu.Unlock()
		o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
		check(t, o, e.api.cooldown(), e.api.retryAt())
	})
	for _, c := range []struct {
		name, code string
		header     http.Header
		flood      bool // the body reached the provider code
	}{
		{"flood", "floodDetected", nil, true},
		{"flood with Retry-After", "floodDetected", http.Header{"Retry-After": {"60"}}, false}, // the body is not read
		{"other limit", "maxLink", nil, false},
	} {
		t.Run("debridlink/"+c.name, func(t *testing.T) {
			s, _ := obsServiceH(t, []string{config.DebridDebridLink}, func(_ string, r *http.Request) (int, string, http.Header) {
				return http.StatusServiceUnavailable, `{"success":false,"error":"` + c.code + `"}`, c.header
			})
			s.now = fixed
			dl := s.entries[0].p.(*debridLink)
			dl.pace.now = fixed
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if !errors.Is(o.Err, ErrRateLimited) || core.SourceRetryAt(o.Err).IsZero() || !core.SourceRetryAt(o.Err).Equal(dl.pace.retryAt()) ||
				(dlCode(o.Err) == "floodDetected") != c.flood {
				t.Errorf("%v (retry %v, pacer %v)", o.Err, core.SourceRetryAt(o.Err), dl.pace.retryAt())
			}
			if inv := o.inventory(); inv.Err != o.Err {
				t.Errorf("view error %v", inv.Err)
			}
		})
	}
	// A bare rate limit (a 429 without Retry-After) on the providers that
	// are not paced per call: the time is the account pacer's own default,
	// none is invented. (No listing provider's path
	// gives a rate limit without any time: every one passes a pacer.)
	for _, kind := range []string{config.DebridTorBox, config.DebridOffcloud} {
		t.Run(kind+"/bare limit", func(t *testing.T) {
			s, _ := obsServiceH(t, []string{kind}, func(_ string, r *http.Request) (int, string, http.Header) {
				return http.StatusTooManyRequests, `{}`, http.Header{}
			})
			s.now = fixed
			e := s.entries[0]
			e.api = e.p.(interface{ apiAccount() *accountPacer }).apiAccount() // as UpdateConfig sets it
			e.api.now = fixed
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			retry := core.SourceRetryAt(o.Err)
			if !errors.Is(o.Err, ErrRateLimited) || !retry.After(obsTime) || retry.After(obsTime.Add(2*time.Minute)) {
				t.Errorf("%v (retry %v)", o.Err, retry)
			}
		})
	}
}

// Real-Debrid's detail is accepted only with some files selected and one
// link per selected file, as Play's own Acquire checks.
func TestKeepFilesRealDebridLinks(t *testing.T) {
	file := func(id, selected int) string {
		return fmt.Sprintf(`{"id":%d,"path":"/f%d.mkv","bytes":9,"selected":%d}`, id, id, selected)
	}
	for _, c := range []struct {
		name, files, links string
		ok                 bool
	}{
		{"one selected, one link", file(1, 1), `["l1"]`, true},
		{"two selected, two links", file(1, 1) + "," + file(2, 1) + "," + file(3, 0), `["l1","l2"]`, true},
		{"none selected", file(1, 0), `[]`, false},
		{"two selected, one link", file(1, 1) + "," + file(2, 1), `["l1"]`, false},
		{"one selected, two links", file(1, 1), `["l1","l2"]`, false},
		{"links missing", file(1, 1), `null`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newRealDebrid(testKey, keepReadOptions(func(*http.Request) (int, string) {
				return 200, `{"id":"7","hash":"` + testHash + `","status":"downloaded","files":[` + c.files + `],"links":` + c.links + `}`
			}))
			files, err := keepFiles(keepReadContext(t.Context()), p, testHash, "7")
			if (err == nil) != c.ok || !c.ok && !errors.Is(err, ErrListIncomplete) || c.ok && len(files) == 0 {
				t.Errorf("%v, %v", files, err)
			}
		})
	}
}

// A detail read, one that succeeds and one that reports the item gone,
// writes nothing Play reads, on every listing provider: Play's list caches
// (seeded for Real-Debrid and Torrin), remembered answers, queued downloads
// and file metadata are left as they were. Play's own detail reads still
// forget a gone item.
func TestKeepObservationFilesLeavePlayAlone(t *testing.T) {
	ok := map[string]func(r *http.Request) string{
		"/torrents/info/7": func(*http.Request) string {
			return `{"id":"7","hash":"` + testHash + `","status":"downloaded","files":[{"id":1,"path":"/m.mkv","bytes":9,"selected":1}],"links":["l"]}`
		},
		"/v4.1/magnet/status": func(r *http.Request) string {
			if r.URL.Query().Get("id") == "" {
				return `{"status":"success","data":{"magnets":[]}}`
			}
			return `{"status":"success","data":{"magnets":[{"id":7,"hash":"` + testHash + `","statusCode":4}]}}`
		},
		"/v4/magnet/files": func(*http.Request) string {
			return `{"status":"success","data":{"magnets":[{"id":7,"files":[{"n":"m.mkv","s":9,"l":"link"}]}]}}`
		},
		"/torrents/mylist": func(r *http.Request) string {
			if r.URL.Query().Get("id") == "" {
				return `{"success":true,"data":[]}`
			}
			return `{"success":true,"data":{"id":7,"hash":"` + testHash + `","download_state":"cached","download_present":true,"download_finished":true,"files":[{"name":"m.mkv","size":9}]}}`
		},
		"/queued/getqueued": func(*http.Request) string { return `{"success":true,"data":[]}` },
		torrinJobsPath + "/7": func(*http.Request) string {
			return `{"id":"7","info_hash":"` + testHash + `","status":"complete","stream_urls":[{"file_name":"m.mkv","size":9,"signed_url":"u"}]}`
		},
		torrinJobsPath: func(*http.Request) string { return `[]` },
		"/seedbox/list": func(r *http.Request) string {
			if r.URL.Query().Get("ids") == "" {
				return `{"success":true,"value":[]}`
			}
			return `{"success":true,"value":[{"id":"7","hashString":"` + testHash + `","status":100,"files":[{"name":"m.mkv","size":9}]}]}`
		},
		"/cloud/history":   func(*http.Request) string { return `[]` },
		"/cloud/status":    func(*http.Request) string { return `{"status":"downloaded"}` },
		"/cloud/explore/7": func(*http.Request) string { return `[{"path":"m.mkv","size":9,"url":"u"}]` },
	}
	// A detail read, as opposed to the listing: the gone answer goes there.
	detail := func(r *http.Request) bool {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/v4.1/magnet/status", "/torrents/mylist":
			return q.Get("id") != ""
		case "/seedbox/list":
			return q.Get("ids") != ""
		case "/torrents/info/7", "/v4/magnet/files", torrinJobsPath + "/7", "/cloud/status", "/cloud/explore/7":
			return true
		}
		return false
	}
	for _, gone := range []bool{false, true} {
		for _, kind := range obsListingKinds {
			t.Run(fmt.Sprintf("%s/gone=%t", kind, gone), func(t *testing.T) {
				opts := keepReadOptions(func(r *http.Request) (int, string) {
					if body, ok := obsAccounts[r.URL.Path]; ok {
						return 200, body
					}
					if gone && detail(r) {
						if kind == config.DebridDebridLink {
							return 200, `{"success":true,"value":[]}` // its gone answer: the id is not listed
						}
						return http.StatusNotFound, `{"success":false,"status":"error","error":"badId","error_code":7}`
					}
					if answer, found := ok[r.URL.Path]; found {
						return 200, answer(r)
					}
					return 200, ""
				})
				info, _ := LookupKind(kind)
				cfg := config.DebridProvider{Enabled: true, Kind: kind, ID: "id-" + kind, APIKey: testKey}
				p, err := info.factory(cfg, opts)
				if err != nil {
					t.Fatal(err)
				}
				s := &Service{now: func() time.Time { return obsTime }, known: map[string]knownState{}, payloadMeta: map[string]CachedFileMeta{},
					queued: map[string]queuedDownload{}, queuedByHash: map[string]string{}}
				e := newEntry(cfg, 4)
				e.p = p
				switch p := p.(type) { // as UpdateConfig sets it
				case pacedProvider:
					e.api = p.accountPace()
				case interface{ apiAccount() *accountPacer }:
					e.api = p.apiAccount()
				}
				s.entries = []*entry{e}
				switch p := p.(type) {
				case *realDebrid:
					p.list.recent.byHash = map[string]string{testHash: "7"}
					p.list.full.byHash = map[string]string{testHash: "7"}
				case *torrin:
					p.list.byHash = map[string]string{testHash: "7"}
				}
				o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
				files, err := o.Files(keepReadContext(t.Context()), testHash, "7")
				if gone && !errors.Is(err, ErrGone) || !gone && (err != nil || len(files) != 1) {
					t.Fatalf("files %v, err %v", files, err)
				}
				switch p := p.(type) {
				case *realDebrid:
					if p.list.recent.byHash[testHash] != "7" || p.list.full.byHash[testHash] != "7" {
						t.Error("Play's list cache changed")
					}
				case *torrin:
					if p.list.byHash[testHash] != "7" {
						t.Error("Play's list cache changed")
					}
				default:
					if list := reflect.ValueOf(p).Elem().FieldByName("list"); list.IsValid() && !list.IsZero() {
						t.Error("Play's list cache written")
					}
				}
				if len(s.known) != 0 || len(s.payloadMeta) != 0 || len(s.queued) != 0 || len(s.queuedByHash) != 0 {
					t.Error("Play's stores written")
				}
				if e.api == nil || e.api.learned != nil && e.api.learned.Len() != 0 {
					t.Error("learned answers written")
				}
				if !gone {
					return
				}
				// Play's own detail reads still forget the gone item.
				switch p := p.(type) {
				case *realDebrid:
					if _, err := p.info(keepReadContext(t.Context()), "7"); err == nil || p.list.recent.byHash[testHash] != "" {
						t.Errorf("Play's info: %v, cache %v", err, p.list.recent.byHash)
					}
				case *torrin:
					if _, err := p.job(keepReadContext(t.Context()), "7"); err == nil || p.list.byHash[testHash] != "" {
						t.Errorf("Play's job: %v, cache %v", err, p.list.byHash)
					}
				}
			})
		}
	}
}

// What the matcher is offered changes only here for Debrid-Link, Offcloud
// and Real-Debrid accounts. Each row fails before this change.
func TestKeepInventoryRestViewChanges(t *testing.T) {
	other := strings.Repeat("cd", 20)
	dl := func(rows ...string) string { return `{"success":true,"value":[` + strings.Join(rows, ",") + `]}` }
	dlRow := func(id, hash, state string) string {
		return fmt.Sprintf(`{"id":"%s","hashString":"%s",%s}`, id, hash, state)
	}
	oc := func(rows ...string) string { return "[" + strings.Join(rows, ",") + "]" }
	ocRow := func(id, link, status string) string {
		return fmt.Sprintf(`{"requestId":"%s","originalLink":"%s","status":"%s"}`, id, link, status)
	}
	mag := func(h string) string { return "magnet:?xt=urn:btih:" + h }
	held := dlRow("1", testHash, `"status":100`)
	for _, c := range []struct {
		name, kind string
		answer     func(r *http.Request) string
		incomplete bool
		items      map[string][]KeepItem
	}{
		{"Debrid-Link 0% row offered as pending", config.DebridDebridLink, func(*http.Request) string {
			return dl(held, dlRow("2", other, `"status":4,"downloadPercent":0`))
		}, false, map[string][]KeepItem{testHash: {{"1", false}}, other: {{"2", true}}}},
		{"Debrid-Link fractional progress offered", config.DebridDebridLink, func(*http.Request) string {
			return dl(held, dlRow("2", other, `"status":4,"downloadPercent":12.5`))
		}, false, map[string][]KeepItem{testHash: {{"1", false}}, other: {{"2", true}}}},
		{"Debrid-Link combined finished status offered as held", config.DebridDebridLink, func(*http.Request) string {
			return dl(held, dlRow("2", other, `"status":104,"downloadPercent":50`))
		}, false, map[string][]KeepItem{testHash: {{"1", false}}, other: {{"2", false}}}},
		{"Debrid-Link blank id not offered", config.DebridDebridLink, func(*http.Request) string {
			return dl(held, dlRow(" ", other, `"status":100`))
		}, true, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Debrid-Link comma id not offered", config.DebridDebridLink, func(*http.Request) string {
			return dl(held, dlRow("2,3", other, `"status":100`))
		}, true, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Debrid-Link repeated id: 0%, then the finished row", config.DebridDebridLink, func(*http.Request) string {
			return dl(dlRow("1", testHash, `"status":4,"downloadPercent":0`), held)
		}, true, map[string][]KeepItem{testHash: {{"1", true}}}},
		{"Debrid-Link unreadable progress concerns its own row", config.DebridDebridLink, func(*http.Request) string {
			return dl(held, dlRow("2", other, `"status":4,"downloadPercent":"unknown"`), dlRow("3", strings.Repeat("ef", 20), `"status":100,"downloadPercent":"x"`))
		}, true, map[string][]KeepItem{testHash: {{"1", false}}, strings.Repeat("ef", 20): {{"3", false}}}},
		{"Debrid-Link field Keep does not read keeps the row", config.DebridDebridLink, func(*http.Request) string {
			return dl(held, dlRow("2", other, `"status":4,"downloadPercent":50,"name":5,"files":[{"id":"f","name":"m","size":9,"downloadPercent":"x"}]`))
		}, false, map[string][]KeepItem{testHash: {{"1", false}}, other: {{"2", true}}}},
		{"Debrid-Link row that does not decode costs only itself", config.DebridDebridLink, func(*http.Request) string {
			return dl(held, dlRow("2", other, `"status":100,"srvMaint":"x"`))
		}, true, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Debrid-Link status written as a string costs only its row", config.DebridDebridLink, func(*http.Request) string {
			return dl(held, dlRow("2", other, `"status":"4","downloadPercent":50`))
		}, true, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Offcloud failed rows count toward the row bound", config.DebridOffcloud, func(*http.Request) string {
			rows := make([]string, 0, rdListMaxRows+1)
			for i := range rdListMaxRows {
				rows = append(rows, ocRow(strconv.Itoa(i+2), mag(testHash), "error"))
			}
			return oc(append(rows, ocRow("1", mag(other), "downloaded"))...)
		}, true, map[string][]KeepItem{}},
		{"Offcloud stalled row is failed", config.DebridOffcloud, func(*http.Request) string {
			return oc(ocRow("1", mag(testHash), "downloaded"), ocRow("2", mag(other), "stalled"))
		}, false, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Offcloud other scheme without an info hash skipped", config.DebridOffcloud, func(*http.Request) string {
			return oc(ocRow("1", mag(testHash), "downloaded"), ocRow("2", "ftp://example.invalid/f", "downloaded"))
		}, false, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Offcloud other scheme naming an unreadable hash still incomplete", config.DebridOffcloud, func(*http.Request) string {
			return oc(ocRow("1", mag(testHash), "downloaded"), ocRow("2", "ftp://example.invalid/?xt=urn:btih:%zz", "downloaded"))
		}, true, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Offcloud base32 hash offered as hex", config.DebridOffcloud, func(*http.Request) string {
			return oc(ocRow("1", mag(strings.Repeat("VK", 16)), "downloaded"))
		}, false, map[string][]KeepItem{strings.Repeat("aa", 20): {{"1", false}}}},
		{"Offcloud dot id not offered", config.DebridOffcloud, func(*http.Request) string {
			return oc(ocRow("1", mag(testHash), "downloaded"), ocRow("..", mag(other), "downloaded"))
		}, true, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Offcloud failed row with an unreadable hash", config.DebridOffcloud, func(*http.Request) string {
			return oc(ocRow("1", mag(testHash), "downloaded"), ocRow("2", mag("xyz"), "error"))
		}, true, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Offcloud repeated id: a failed row, then the finished row", config.DebridOffcloud, func(*http.Request) string {
			return oc(ocRow("1", mag(testHash), "error"), ocRow("1", mag(testHash), "downloaded"))
		}, true, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Offcloud repeated id: a stall, then the finished row", config.DebridOffcloud, func(*http.Request) string {
			return oc(ocRow("1", mag(testHash), "stalled"), ocRow("1", mag(testHash), "downloaded"))
		}, true, map[string][]KeepItem{testHash: {{"1", false}}}},
		{"Real-Debrid dot id not offered", config.DebridRealDebrid, func(*http.Request) string {
			return `[{"id":"1","hash":"` + testHash + `","status":"downloaded"},{"id":".","hash":"` + other + `","status":"downloaded"}]`
		}, true, map[string][]KeepItem{testHash: {{"1", false}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := obsService(t, []string{c.kind}, func(_ string, r *http.Request) (int, string) { return 200, c.answer(r) })
			inv := s.KeepInventories(keepReadContext(t.Context()))[0]
			if errors.Is(inv.Err, ErrListIncomplete) != c.incomplete {
				t.Errorf("err %v", inv.Err)
			}
			if !reflect.DeepEqual(inv.Items, c.items) {
				t.Errorf("items %v", inv.Items)
			}
		})
	}
}

// Torrin's detail read for Keep keeps Play's job rules: an id with no job
// path is gone without a request, a job answering for another id is
// refused as transient, and a job reported gone stays gone.
func TestKeepFilesTorrinJob(t *testing.T) {
	for _, c := range []struct {
		name, id string
		status   int
		body     string
		is       error
		requests int
	}{
		{"dot id", "..", 200, "", ErrGone, 0},
		{"another id", "7", 200, `{"id":"8","info_hash":"` + testHash + `","status":"complete"}`, ErrTransient, 1},
		{"gone", "7", http.StatusNotFound, `{"error":"job not found"}`, ErrGone, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			requests := 0
			p := newTorrin(testKey, keepReadOptions(func(*http.Request) (int, string) {
				requests++
				return c.status, c.body
			}))
			if _, err := keepFiles(keepReadContext(t.Context()), p, testHash, c.id); !errors.Is(err, c.is) || requests != c.requests {
				t.Errorf("%v, %d requests", err, requests)
			}
		})
	}
}
