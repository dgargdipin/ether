package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func keepReadOptions(answer func(*http.Request) (int, string)) ProviderOptions {
	return ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := answer(r)
		h := http.Header{}
		if r.URL.Path == "/torrents" {
			h.Set("X-Total-Count", fmt.Sprint(strings.Count(body, `"id"`)))
		}
		return &http.Response{Request: r, StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
}

func keepReadContext(ctx context.Context) context.Context {
	return core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
}

func TestKeepInventoryStates(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		provider                                  func(ProviderOptions) Provider
		list, row, held, pending, failed, unknown string
	}{
		{"RealDebrid", func(o ProviderOptions) Provider { return newRealDebrid(testKey, o) }, `[%s]`, `{"id":"%d","hash":"%s","status":"%s"}`, "downloaded", "magnet_conversion", "magnet_error", "other"},
		{"AllDebrid", func(o ProviderOptions) Provider { return newAllDebrid(testKey, o) }, `{"status":"success","data":{"magnets":[%s]}}`, `{"id":%d,"hash":"%s","statusCode":%s}`, "4", "2", "5", "-1"},
		{"TorBox", func(o ProviderOptions) Provider { return newTorBox(testKey, o) }, `{"success":true,"data":[%s]}`, `{"id":%d,"hash":"%s","download_state":%s}`, `"cached","download_present":true`, `"downloading","active":true`, `"error"`, `"other"`},
		{"DebridLink", func(o ProviderOptions) Provider { return newDebridLink(testKey, o) }, `{"success":true,"value":[%s]}`, `{"id":"%d","hashString":"%s",%s}`, `"status":100`, `"downloadPercent":35`, `"status":-1`, `"srvMaint":true`},
		{"Offcloud", func(o ProviderOptions) Provider { return newOffcloud(testKey, o) }, `[%s]`, `{"requestId":"%d","originalLink":"magnet:?xt=urn:btih:%s","status":"%s"}`, "downloaded", "downloading", "canceled", "other"},
		{"Torrin", func(o ProviderOptions) Provider { return newTorrin(testKey, o) }, `[%s]`, `{"id":"%d","info_hash":"%s","status":"%s"}`, "complete", "publishing", "evicted", "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := keepReadContext(t.Context())
			var body string
			p := tc.provider(keepReadOptions(func(r *http.Request) (int, string) {
				if r.URL.Path == "/queued/getqueued" {
					return 200, `{"success":true,"data":[]}`
				}
				return 200, body
			}))
			type rowCase struct {
				name, hash, state         string
				pending, skip, incomplete bool
			}
			cases := []rowCase{
				{"pending", testHash, tc.pending, true, false, false},
				{"failed", testHash, tc.failed, false, true, tc.name == "DebridLink"},
				{"unknown", testHash, tc.unknown, false, true, true},
				{"empty", "", tc.pending, false, true, true},
				{"corrupt", "bad", tc.pending, false, true, true},
				{"v2", strings.Repeat("a", 64), tc.pending, false, true, false},
				{"bad-v2", strings.Repeat("z", 64), tc.pending, false, true, true},
			}
			switch tc.name {
			case "TorBox":
				// A TorBox stall can recover: the row is followed as pending.
				cases = append(cases, rowCase{"stalled", testHash, `"stalled (no seeds)"`, true, false, false})
			case "DebridLink":
				// A row at 0% is moving, not unknown.
				cases = append(cases, rowCase{"zero", testHash, `"status":4,"downloadPercent":0`, true, false, false})
			case "Offcloud":
				// An Offcloud stall is failed, as before: no end is documented.
				cases = append(cases, rowCase{"stalled", testHash, "stalled", false, true, false})
			}
			for _, state := range cases {
				body = fmt.Sprintf(tc.list, fmt.Sprintf(tc.row, 1, testHash, tc.held)+","+fmt.Sprintf(tc.row, 2, state.hash, state.state))
				inv := KeepInventory{Items: map[string][]KeepItem{}}
				err := inv.list(ctx, p)
				rows := inv.Items[testHash]
				if (err != nil) != state.incomplete || len(inv.Items) != 1 || len(rows) == 0 || rows[0] != (KeepItem{"1", false}) || state.skip && len(rows) != 1 || state.pending && (len(rows) != 2 || rows[1] != (KeepItem{"2", true})) {
					t.Errorf("%s: items %v, err %v", state.name, inv.Items, err)
				}
			}
			// A ready row can change while Keep is choosing which details to read.
			states := []string{tc.pending, tc.failed, tc.unknown}
			if tc.name == "TorBox" {
				states = append(states, `"completed","download_finished":true,"download_present":false`, `"stalled (no seeds)"`)
			}
			for _, state := range append(states, tc.held) {
				row := fmt.Sprintf(tc.row, 1, testHash, state)
				detail := tc.provider(keepReadOptions(func(r *http.Request) (int, string) {
					switch r.URL.Path {
					case "/torrents/info/1":
						return 200, strings.TrimSuffix(row, "}") + `,"files":[{"id":1,"path":"movie.mkv","bytes":9,"selected":1}],"links":["link"]}`
					case "/v4.1/magnet/status":
						return 200, fmt.Sprintf(tc.list, row)
					case "/v4/magnet/files":
						return 200, `{"status":"success","data":{"magnets":[{"id":1,"files":[{"n":"movie.mkv","s":9,"l":"link"}]}]}}`
					case "/torrents/mylist":
						return 200, `{"success":true,"data":` + strings.TrimSuffix(row, "}") + `,"files":[{"name":"movie.mkv","size":9}]}}`
					case "/seedbox/list":
						return 200, fmt.Sprintf(tc.list, strings.TrimSuffix(row, "}")+`,"files":[{"name":"movie.mkv","size":9}]}`)
					case "/cloud/status":
						return 200, row
					case "/cloud/explore/1":
						return 200, `[{"path":"movie.mkv","size":9,"url":"link"}]`
					case "/api/jobs/1":
						return 200, strings.TrimSuffix(row, "}") + `,"stream_urls":[{"file_name":"movie.mkv","size":9}]}`
					default:
						t.Fatal(r.URL.Path)
						return 500, ""
					}
				}))
				files, err := keepFiles(ctx, detail, testHash, "1")
				if state == tc.held {
					if err != nil || len(files) != 1 || files[0] != (KeepFile{"movie.mkv", 9, true}) {
						t.Errorf("held: %v, %v", files, err)
					}
				} else if err == nil || len(files) > 0 {
					t.Errorf("accepted %s detail %v", state, files)
				}
			}

		})
	}
}

func TestKeepAllDebridIdentity(t *testing.T) {
	for _, mismatch := range []string{"status id", "status hash", "files id", "files hash"} {
		t.Run(mismatch, func(t *testing.T) {
			bad := true
			p := newAllDebrid(testKey, keepReadOptions(func(r *http.Request) (int, string) {
				id, hash := 7, testHash
				source := "status"
				if r.Method == http.MethodPost {
					source = "files"
				}
				if bad && mismatch == source+" id" {
					id = 8
				}
				if bad && mismatch == source+" hash" {
					hash = strings.Repeat("e", 40)
				}
				return 200, fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":%d,"hash":"%s","statusCode":4,"files":[{"n":"movie.mkv","s":9,"l":"link"}]}]}}`, id, hash)
			}))
			ctx := keepReadContext(t.Context())
			if files, err := keepFiles(ctx, p, testHash, "7"); err == nil || len(files) != 0 {
				t.Errorf("accepted wrong identity: %v, %v", files, err)
			}
			bad = false
			if files, err := keepFiles(ctx, p, testHash, "7"); err != nil || len(files) != 1 || files[0] != (KeepFile{"movie.mkv", 9, true}) {
				t.Fatal(files, err)
			}
		})
	}
}

func TestKeepAccountPurpose(t *testing.T) {
	opts := keepReadOptions(func(r *http.Request) (int, string) {
		if core.IndexerPurpose(r.Context()) != core.IndexerPurposeKeep {
			t.Errorf("%s lost purpose", r.URL.Path)
		}
		switch r.URL.Path {
		case "/user":
			return 200, `{"username":"owner","type":"premium"}`
		case "/v4/user":
			return 200, `{"status":"success","data":{"user":{"username":"owner","isPremium":true}}}`
		default:
			return 200, `{"success":true,"value":{"username":"owner","accountType":1}}`
		}
	})
	for _, p := range []Provider{newRealDebrid(testKey, opts), newAllDebrid(testKey, opts), newDebridLink(testKey, opts)} {
		if a, err := p.Account(keepReadContext(t.Context())); err != nil || a.User != "owner" {
			t.Error(a, err)
		}
	}
}

func TestKeepPacerWait(t *testing.T) {
	ctx := keepReadContext(t.Context())
	p := &accountPacer{kind: "realdebrid", now: time.Now}
	_, release, err := p.reserve(core.WithExplicitPlay(t.Context()), false)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = p.reserve(ctx, false)
	release()
	if !errors.Is(err, core.ErrWaitingForSlot) {
		t.Errorf("Play active: %v", err)
	}
	for range 200 {
		_, done, err := p.reserve(ctx, false)
		if err != nil {
			if !errors.Is(err, core.ErrWaitingForSlot) || core.SourceRetryAt(err).IsZero() {
				t.Errorf("window: %v", err)
			}
			return
		}
		done()
	}
	t.Fatal("window never filled")
}

func TestKeepTorBoxQueue(t *testing.T) {
	for _, q := range []struct {
		status int
		body   string
		empty  bool
	}{
		{200, `{"success":true,"data":[]}`, true}, {200, `{"success":true,"data":null}`, true}, {200, "null", true}, {204, "", true},
		{200, `{"success":true,"data":{"message":"bad"}}`, false}, {404, `{"success":false,"error":"ITEM_NOT_FOUND"}`, false}, {404, "", false},
	} {
		p := newTorBox(testKey, keepReadOptions(func(r *http.Request) (int, string) {
			if r.URL.Path == "/queued/getqueued" {
				return q.status, q.body
			}
			return 200, `{"success":true,"data":[]}`
		}))
		inv := KeepInventory{Items: map[string][]KeepItem{}}
		if err := inv.list(keepReadContext(t.Context()), p); (err == nil) != q.empty || len(inv.Items) != 0 {
			t.Errorf("%d %q: %v %v", q.status, q.body, err, inv.Items)
		}
	}
}

func TestKeepTorBoxPages(t *testing.T) {
	for _, shifts := range []int{0, 1, 3} {
		t.Run(fmt.Sprint(shifts), func(t *testing.T) {
			starts := 0
			p := newTorBox(testKey, keepReadOptions(func(r *http.Request) (int, string) {
				if r.URL.Path == "/queued/getqueued" {
					return 200, `{"success":true,"data":[]}`
				}
				q := r.URL.Query()
				if q.Get("limit") != "1000" {
					t.Error("unbounded page")
				}
				start, end := 1, 1000
				switch q.Get("offset") {
				case "0", "":
					starts++
				case "950":
					start, end = 951, 1001
					if starts <= shifts {
						start--
					}
				default:
					t.Fatal("offset", q.Get("offset"))
				}
				var rows []string
				for i := start; i <= end; i++ {
					rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","download_present":true,"download_finished":true}`, i, i))
				}
				return 200, `{"success":true,"data":[` + strings.Join(rows, ",") + `]}`
			}))
			inv := KeepInventory{Items: map[string][]KeepItem{}}
			err := inv.list(keepReadContext(t.Context()), p)
			if starts != min(3, shifts+1) || (err != nil) != (shifts == 3) || err == nil && (len(inv.Items) != 1001 || len(inv.Items[fmt.Sprintf("%040x", 1001)]) != 1) {
				t.Errorf("attempts %d, got %d, err %v", starts, len(inv.Items), err)
			}
		})
	}
}

// A failed read ends the account's listing: the caller sees that error, with
// its retry time, and no later request can replace it. Rows already read stay.
func TestKeepInventoryReadErrors(t *testing.T) {
	tbRows := func(from, to int) string {
		var rows []string
		for i := from; i <= to; i++ {
			rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","download_present":true,"download_finished":true}`, i, i))
		}
		return `{"success":true,"data":[` + strings.Join(rows, ",") + `]}`
	}
	trRows := func(from, to int) string {
		var rows []string
		for i := from; i <= to; i++ {
			rows = append(rows, fmt.Sprintf(`{"id":"j%d","info_hash":"%040x","status":"complete","created_at":"2026-12-01T00:00:%02dZ"}`, i, i, 59-i))
		}
		return "[" + strings.Join(rows, ",") + "]"
	}
	rdRows := func(from, to int) string {
		var rows []string
		for i := from; i <= to; i++ {
			rows = append(rows, fmt.Sprintf(`{"id":"%d","hash":"%040x","status":"downloaded"}`, i, i))
		}
		return "[" + strings.Join(rows, ",") + "]"
	}
	one := func(format string) func(int) string {
		return func(int) string { return fmt.Sprintf(format, testHash) }
	}
	providers := []struct {
		name    string
		make    func(ProviderOptions) Provider
		page    func(n int) string
		pageTwo bool // the listing reads a second page
	}{
		// A full first page and one more row, read with one row of overlap.
		{"RealDebrid", func(o ProviderOptions) Provider { return newRealDebrid(testKey, o) }, func(n int) string {
			if n == 0 {
				return rdRows(1, rdListPage)
			}
			return rdRows(rdListPage, rdListPage+1)
		}, true},
		{"AllDebrid", func(o ProviderOptions) Provider { return newAllDebrid(testKey, o) }, one(`{"status":"success","data":{"magnets":[{"id":1,"hash":"%s","statusCode":4}]}}`), false},
		{"TorBox", func(o ProviderOptions) Provider { return newTorBox(testKey, o) }, func(n int) string {
			if n == 0 {
				return tbRows(1, 1000)
			}
			return tbRows(951, 1001)
		}, true},
		{"DebridLink", func(o ProviderOptions) Provider { return newDebridLink(testKey, o) }, one(`{"success":true,"value":[{"id":"1","hashString":"%s","status":100}]}`), false},
		{"Offcloud", func(o ProviderOptions) Provider { return newOffcloud(testKey, o) }, one(`[{"requestId":"1","originalLink":"magnet:?xt=urn:btih:%s","status":"downloaded"}]`), false},
		{"Torrin", func(o ProviderOptions) Provider { return newTorrin(testKey, o) }, func(n int) string {
			if n == 0 {
				return trRows(1, 50)
			}
			return trRows(51, 52)
		}, true},
	}
	failures := []struct {
		name       string
		status     int
		retryAfter string
		is         error
	}{
		{"auth", http.StatusUnauthorized, "", ErrAuth},
		{"cooldown", http.StatusTooManyRequests, "120", nil},
		{"outage", http.StatusServiceUnavailable, "", nil},
		{"transport", 0, "", nil},
	}
	for _, pv := range providers {
		for _, f := range failures {
			for _, at := range []int{0, 1} {
				if at == 1 && !pv.pageTwo {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/page%d", pv.name, f.name, at+1), func(t *testing.T) {
					listed, failed, after := 0, false, 0
					p := pv.make(ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						status, body, h := 200, "", http.Header{}
						switch {
						case failed:
							after++
							// A malformed queued row would mark the listing incomplete.
							body = `{"success":true,"data":[{"id":7,"hash":"bad","download_state":"queued"}]}`
						case r.URL.Path == "/queued/getqueued":
							// TorBox reads its queue first; the pages counted are the list's.
							body = `{"success":true,"data":[]}`
						case listed == at:
							failed = true
							if f.status == 0 {
								return nil, errors.New("connection reset")
							}
							status, body = f.status, `{"success":false,"status":"error","error":"failure"}`
							if f.retryAfter != "" {
								h.Set("Retry-After", f.retryAfter)
							}
						default:
							body = pv.page(listed)
							listed++
						}
						if r.URL.Path == "/torrents" {
							h.Set("X-Total-Count", fmt.Sprint(strings.Count(body, `"id"`)))
							if pv.name == "RealDebrid" {
								h.Set("X-Total-Count", fmt.Sprint(rdListPage+1))
							}
						}
						return &http.Response{Request: r, StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
					})}})
					inv := KeepInventory{Items: map[string][]KeepItem{}}
					err := inv.list(keepReadContext(t.Context()), p)
					if err == nil || errors.Is(err, ErrListIncomplete) || f.is != nil && !errors.Is(err, f.is) {
						t.Errorf("error %v, want the read failure", err)
					}
					if f.retryAfter != "" && core.SourceRetryAt(err).IsZero() {
						t.Errorf("retry time lost: %v", err)
					}
					if after != 0 {
						t.Errorf("%d requests after the failed read", after)
					}
					if at == 1 && len(inv.Items) == 0 {
						t.Error("rows read before the failure were dropped")
					}
				})
			}
		}
	}
}

// Both TorBox reads count: queued rows survive an incomplete main listing,
// and a queue failure is reported as itself.
func TestKeepTorBoxQueueAndList(t *testing.T) {
	for _, tc := range []struct {
		name, main       string
		queueStatus      int
		queue            string
		queued           bool
		incomplete, auth bool
	}{
		{"unknown listed row beside a queued row", `{"success":true,"data":[{"id":1,"hash":"` + testHash + `","download_state":"other"}]}`, 200,
			`{"success":true,"data":[{"id":7,"hash":"` + strings.Repeat("b", 40) + `","download_state":"queued"}]}`, true, true, false},
		// The main listing itself ends incomplete (no page it can confirm).
		{"incomplete listing beside a queued row", `{"success":true,"data":null}`, 200,
			`{"success":true,"data":[{"id":7,"hash":"` + strings.Repeat("b", 40) + `","download_state":"queued"}]}`, true, true, false},
		{"queue refused before the list", `{"success":true,"data":[{"id":1,"hash":"` + testHash + `","download_present":true,"download_finished":true}]}`, 401,
			`{"success":false,"error":"AUTH_ERROR"}`, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTorBox(testKey, keepReadOptions(func(r *http.Request) (int, string) {
				if r.URL.Path == "/queued/getqueued" {
					return tc.queueStatus, tc.queue
				}
				return 200, tc.main
			}))
			inv := KeepInventory{Items: map[string][]KeepItem{}}
			err := inv.list(keepReadContext(t.Context()), p)
			got := len(inv.Items[strings.Repeat("b", 40)]) == 1
			if got != tc.queued || errors.Is(err, ErrListIncomplete) != tc.incomplete || errors.Is(err, ErrAuth) != tc.auth {
				t.Errorf("items %v, err %v", inv.Items, err)
			}
		})
	}
}
