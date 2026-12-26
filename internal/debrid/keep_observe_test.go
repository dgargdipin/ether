package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// The expectations below are stated apart from keepPolicies: which kinds
// have a library listing Keep reads, and which listings can prove absence.
var (
	obsListingKinds = []string{config.DebridRealDebrid, config.DebridTorBox, config.DebridTorrin, config.DebridAllDebrid, config.DebridDebridLink, config.DebridOffcloud}
	obsAbsenceKinds = []string{config.DebridRealDebrid, config.DebridTorrin, config.DebridAllDebrid}
)

// list fills the matcher's view from one reading of p, as KeepInventories
// does for an account.
func (inv *KeepInventory) list(ctx context.Context, p Provider) error {
	var o Observation
	o.Err = o.list(ctx, p)
	view := o.inventory()
	inv.Items = view.Items
	return view.Err
}

// obsAccounts answers each listing provider's account lookup.
var obsAccounts = map[string]string{
	"/user":          `{"username":"owner","type":"premium"}`,
	"/v4/user":       `{"status":"success","data":{"user":{"username":"owner","isPremium":true}}}`,
	"/user/me":       `{"success":true,"data":{"email":"owner","plan":1}}`,
	"/account/infos": `{"success":true,"value":{"username":"owner","accountType":1}}`,
	"/account/info":  `{"user_id":"owner","is_premium":true}`,
	"/api/me":        `{"email":"owner"}`,
}

// obsEmpty is each provider's empty listing.
var obsEmpty = map[string]string{
	"/torrents":           `[]`,
	"/v4.1/magnet/status": `{"status":"success","data":{"magnets":[]}}`,
	"/torrents/mylist":    `{"success":true,"data":[]}`,
	"/queued/getqueued":   `{"success":true,"data":[]}`,
	"/seedbox/list":       `{"success":true,"value":[]}`,
	"/cloud/history":      `[]`,
	torrinJobsPath:        `[]`,
}

// obsService configures one account per kind (id "id-<kind>"; "kind#n"
// configures another account of that kind), each with a scripted transport.
// listing answers a listing request; nil, or a "" body with status 200,
// answers the empty listing; status 0 is a transport failure and 429 asks
// for a retry in 120 s. requests counts every request per account. A
// "plugin:" kind is given a listing adapter, so only its kind can keep it
// from being read.
func obsService(t *testing.T, kinds []string, listing func(kind string, r *http.Request) (int, string)) (*Service, map[string]*atomic.Int32) {
	return obsServiceH(t, kinds, func(kind string, r *http.Request) (int, string, http.Header) {
		if listing == nil {
			return 200, "", nil
		}
		status, body := listing(kind, r)
		return status, body, nil
	})
}

func obsServiceH(t *testing.T, kinds []string, listing func(kind string, r *http.Request) (int, string, http.Header)) (*Service, map[string]*atomic.Int32) {
	t.Helper()
	s := &Service{now: time.Now, known: map[string]knownState{}, payloadMeta: map[string]CachedFileMeta{},
		queued: map[string]queuedDownload{}, queuedByHash: map[string]string{}}
	requests := map[string]*atomic.Int32{}
	for _, name := range kinds {
		kind, _, _ := strings.Cut(name, "#")
		n := &atomic.Int32{}
		requests[name] = n
		opts := ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			n.Add(1)
			if r.Method != http.MethodGet || lane.Of(r.Context()).Lane != lane.BackgroundKept || core.IndexerPurpose(r.Context()) != core.IndexerPurposeKeep {
				t.Errorf("%s: request off the kept background lane: %s %s", kind, r.Method, r.URL.Path)
			}
			status, body, h := 200, obsAccounts[r.URL.Path], http.Header(nil)
			if body == "" {
				status, body, h = listing(name, r)
			}
			if body == "" && status == 200 {
				body = obsEmpty[r.URL.Path]
			}
			if status == 0 {
				return nil, errors.New("connection reset")
			}
			if h == nil {
				h = http.Header{}
				if r.URL.Path == "/torrents" {
					h.Set("X-Total-Count", fmt.Sprint(strings.Count(body, `"id"`)))
				}
				if status == http.StatusTooManyRequests {
					h.Set("Retry-After", "120")
				}
			}
			return &http.Response{Request: r, StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
		cfg := config.DebridProvider{Enabled: true, Kind: kind, ID: "id-" + name, APIKey: testKey}
		var p Provider
		if strings.HasPrefix(kind, "plugin:") {
			p = newRealDebrid(testKey, opts)
		} else {
			info, ok := LookupKind(kind)
			if !ok {
				t.Fatalf("kind %q is not registered", kind)
			}
			var err error
			if p, err = info.factory(cfg, opts); err != nil {
				t.Fatal(err)
			}
		}
		e := newEntry(cfg, 4)
		e.p = p
		s.entries = append(s.entries, e)
	}
	return s, requests
}

var obsTime = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

func obsClock(context.Context) (time.Time, error) { return obsTime, nil }

// Every kind Ether can configure has a Keep policy; a kind without one (a
// plugin) is Unsupported. An Unsupported kind is named and costs no request,
// no slot and no clock read; it never reaches the matcher's view.
func TestKeepObservationEveryKind(t *testing.T) {
	for _, kind := range config.DebridKinds {
		if _, ok := keepPolicies[kind]; !ok {
			t.Errorf("kind %q has no Keep observation policy", kind)
		}
	}
	kinds := append(slices.Clone(config.DebridKinds), "plugin:fixture")
	s, requests := obsService(t, kinds, nil)
	clocks := 0
	obs := s.ObserveKeepAccounts(keepReadContext(t.Context()), func(ctx context.Context) (time.Time, error) {
		clocks++
		return obsClock(ctx)
	})
	if len(obs) != len(kinds) {
		t.Fatalf("%d observations for %d accounts", len(obs), len(kinds))
	}
	for i, o := range obs {
		kind := kinds[i]
		lists, absence := slices.Contains(obsListingKinds, kind), slices.Contains(obsAbsenceKinds, kind)
		if policy := keepPolicies[kind]; policy.lists != lists || policy.absence != absence {
			t.Errorf("%s: policy %+v, want lists %t, absence %t", kind, policy, lists, absence)
		}
		// For every configured kind, the policy table and the adapter list name
		// the same readable kinds. (The plugin fixture is a Real-Debrid adapter
		// under a kind with no policy: the kind gate, not the adapter, refuses it.)
		if got := keepLists(s.entries[i].p); slices.Contains(config.DebridKinds, kind) && got != keepPolicies[kind].lists {
			t.Errorf("%s: adapter list says %t, policy table says %t", kind, got, keepPolicies[kind].lists)
		}
		if o.ProviderID != "id-"+kind || o.Kind != kind || o.CredentialFP != s.entries[i].accountFP() {
			t.Errorf("%s: unnamed observation %+v", kind, o)
		}
		if !lists {
			if o.Coverage != CoverageUnsupported || !errors.Is(o.Err, ErrUnsupported) || requests[kind].Load() != 0 || !o.At.IsZero() || len(o.Rows) != 0 || o.CanShowPresence() || o.CanProveAbsence() {
				t.Errorf("%s: unsupported kind read: %+v, %d requests", kind, o, requests[kind].Load())
			}
			continue
		}
		// The account lookup and the listing; TorBox reads its queue too.
		want := map[string]int32{config.DebridRealDebrid: 2, config.DebridAllDebrid: 2, config.DebridTorBox: 3,
			config.DebridDebridLink: 2, config.DebridOffcloud: 2, config.DebridTorrin: 2}[kind]
		if o.Coverage != CoverageComplete || o.Err != nil || !o.At.Equal(obsTime) || o.AccountFP == "" || requests[kind].Load() != want || len(o.Rows) != 0 {
			t.Errorf("%s: empty account not read in full: %+v, %d requests, want %d", kind, o, requests[kind].Load(), want)
		}
		if o.Absence != absence || !o.CanShowPresence() || o.CanProveAbsence() != absence {
			t.Errorf("%s: absence %t, can prove %t, want %t", kind, o.Absence, o.CanProveAbsence(), absence)
		}
	}
	if clocks != len(obsListingKinds) {
		t.Errorf("%d clock reads for %d listing accounts", clocks, len(obsListingKinds))
	}
	var viewed []string
	for _, inv := range s.KeepInventories(keepReadContext(t.Context())) {
		viewed = append(viewed, strings.TrimPrefix(inv.ProviderID, "id-"))
		if inv.Kind != strings.TrimPrefix(inv.ProviderID, "id-") {
			t.Errorf("missing provider kind for %s", inv.ProviderID)
		}
		if inv.Err != nil || inv.Fingerprint == "" {
			t.Errorf("%s: view %+v", inv.ProviderID, inv)
		}
	}
	want := slices.DeleteFunc(slices.Clone(kinds), func(k string) bool { return !slices.Contains(obsListingKinds, k) })
	if !slices.Equal(viewed, want) {
		t.Errorf("view lists %v, want %v", viewed, want)
	}
}

// The clock is read once per reading, before the account's first request;
// a clock error ends the reading before any request. Without a clock (the
// matcher's view) At is zero, and a zero At never proves absence.
func TestKeepObservationClock(t *testing.T) {
	errClock := errors.New("clock unavailable")
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			s, requests := obsService(t, []string{kind}, nil)
			ctx := keepReadContext(t.Context())
			calls := 0
			e := s.entries[0]
			e.sem = newLimiter(2) // one slot for kept work, one held back
			o := s.ObserveKeepAccounts(ctx, func(context.Context) (time.Time, error) {
				calls++
				if requests[kind].Load() != 0 {
					t.Error("clock read after a provider request")
				}
				// The slot kept work may use is still free while the clock answers.
				if err := e.acquire(ctx); err != nil {
					t.Errorf("clock read with the slot held: %v", err)
				} else {
					e.release()
				}
				return obsTime.Add(time.Duration(calls) * time.Hour), nil
			})[0]
			if calls != 1 || !o.At.Equal(obsTime.Add(time.Hour)) || o.Coverage != CoverageComplete {
				t.Errorf("clock read %d times, at %v, coverage %d", calls, o.At, o.Coverage)
			}
			before := requests[kind].Load()
			o = s.ObserveKeepAccounts(ctx, func(context.Context) (time.Time, error) { return time.Time{}, errClock })[0]
			if requests[kind].Load() != before || o.Coverage != CoverageFailed || !errors.Is(o.Err, errClock) || o.CanShowPresence() {
				t.Errorf("clock error: %d requests, %+v", requests[kind].Load()-before, o)
			}
			o = s.ObserveKeepAccounts(ctx, nil)[0]
			if o.Coverage != CoverageComplete || !o.At.IsZero() || o.CanShowPresence() || o.CanProveAbsence() {
				t.Errorf("no clock: %+v", o)
			}
		})
	}
}

// Readings keep the existing isolation: refused during explicit Play and
// when the account's slots are taken, with no request in either case.
func TestKeepObservationIsolation(t *testing.T) {
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			s, requests := obsService(t, []string{kind}, nil)
			o := s.ObserveKeepAccounts(core.WithExplicitPlay(t.Context()), obsClock)[0]
			if requests[kind].Load() != 0 || o.Coverage != CoverageFailed || o.CanShowPresence() {
				t.Errorf("explicit Play: %d requests, %+v", requests[kind].Load(), o)
			}
			e := s.entries[0]
			for range 4 {
				if err := e.sem.acquire(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			o = s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if requests[kind].Load() != 0 || o.Coverage != CoverageFailed || !errors.Is(o.Err, core.ErrWaitingForSlot) {
				t.Errorf("slots taken: %d requests, %+v", requests[kind].Load(), o)
			}
		})
	}
}

// Zero values grant no authority: every field CanProveAbsence relies on
// is needed, and presence needs all but completeness and Absence.
func TestKeepObservationAuthority(t *testing.T) {
	valid := func() Observation {
		return Observation{ProviderID: "rd", Kind: config.DebridRealDebrid, AccountFP: "a", CredentialFP: "c", At: obsTime,
			Coverage: CoverageComplete, Absence: true, Current: func() bool { return true }}
	}
	if o := valid(); !o.CanShowPresence() || !o.CanProveAbsence() {
		t.Fatal("valid observation grants nothing")
	}
	if (Observation{}).CanShowPresence() || (Observation{}).CanProveAbsence() {
		t.Fatal("the zero observation grants authority")
	}
	for _, c := range []struct {
		name             string
		edit             func(*Observation)
		presence, absent bool
	}{
		{"no provider", func(o *Observation) { o.ProviderID = "" }, false, false},
		{"no kind", func(o *Observation) { o.Kind = "" }, false, false},
		{"no account", func(o *Observation) { o.AccountFP = "" }, false, false},
		{"no credential", func(o *Observation) { o.CredentialFP = "" }, false, false},
		{"zero at", func(o *Observation) { o.At = time.Time{} }, false, false},
		{"no current", func(o *Observation) { o.Current = nil }, false, false},
		{"replaced", func(o *Observation) { o.Current = func() bool { return false } }, false, false},
		{"unsupported", func(o *Observation) { o.Coverage = CoverageUnsupported }, false, false},
		{"failed", func(o *Observation) { o.Coverage = CoverageFailed }, false, false},
		{"partial", func(o *Observation) { o.Coverage = CoveragePartial }, true, false},
		{"presence only", func(o *Observation) { o.Absence = false }, true, false},
		{"error", func(o *Observation) { o.Err = ErrListIncomplete }, true, false},
	} {
		o := valid()
		c.edit(&o)
		if o.CanShowPresence() != c.presence || o.CanProveAbsence() != c.absent {
			t.Errorf("%s: presence %t, absence %t", c.name, o.CanShowPresence(), o.CanProveAbsence())
		}
	}
}

// A reading writes nothing Play reads: no provider list cache, no
// remembered answers, no queued downloads or file metadata.
func TestKeepObservationWritesNothingPlayReads(t *testing.T) {
	s, _ := obsService(t, obsListingKinds, func(kind string, r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/torrents":
			return 200, `[{"id":"1","hash":"` + testHash + `","status":"downloaded"}]`
		case "/v4.1/magnet/status":
			return 200, `{"status":"success","data":{"magnets":[{"id":1,"hash":"` + testHash + `","statusCode":4}]}}`
		case "/torrents/mylist":
			return 200, `{"success":true,"data":[{"id":1,"hash":"` + testHash + `","download_present":true,"download_finished":true}]}`
		case "/seedbox/list":
			return 200, `{"success":true,"value":[{"id":"1","hashString":"` + testHash + `","downloadPercent":100}]}`
		case "/cloud/history":
			return 200, `[{"requestId":"1","originalLink":"magnet:?xt=urn:btih:` + testHash + `","status":"downloaded"}]`
		case torrinJobsPath:
			return 200, `[{"id":"1","info_hash":"` + testHash + `","status":"complete"}]`
		}
		return 200, ""
	})
	for _, o := range s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock) {
		if o.Coverage != CoverageComplete || len(o.Rows) != 1 {
			t.Errorf("%s: %+v", o.Kind, o)
		}
	}
	s.KeepInventories(keepReadContext(t.Context()))
	for _, e := range s.entries {
		if list := reflect.ValueOf(e.p).Elem().FieldByName("list"); !list.IsValid() || !list.IsZero() {
			t.Errorf("%s: Play's list cache written", e.config().Kind)
		}
	}
	if len(s.known) != 0 || len(s.payloadMeta) != 0 || len(s.queued) != 0 || len(s.queuedByHash) != 0 {
		t.Error("Play's stores written")
	}
}

// obsRowProvider describes one provider whose rows follow the state rules:
// its listing, a row in it, and its statuses with the state each maps to.
type obsRowProvider struct {
	kind   string
	list   func(rows ...string) string
	row    func(id, hash, status string) string
	states map[string]ObservedState
	// badIDs are ids that cannot name a row exactly; goodIDs, as written in
	// the listing, and the id each must be kept under.
	badIDs  []string
	goodIDs [][2]string
	// pagedIDs: the provider's paging itself refuses a page with a blank or
	// repeated id, so no row of that page is kept.
	pagedIDs bool
}

func obsRowProviders() []obsRowProvider {
	torrinAt := obsTime
	return []obsRowProvider{
		{kind: config.DebridRealDebrid, pagedIDs: true, badIDs: []string{" ", ".", "..", strings.Repeat("a", 257)},
			goodIDs: [][2]string{{strings.Repeat("a", 256), strings.Repeat("a", 256)}},
			list:    func(rows ...string) string { return "[" + strings.Join(rows, ",") + "]" },
			row: func(id, hash, status string) string {
				return fmt.Sprintf(`{"id":"%s","hash":"%s","status":"%s"}`, id, hash, status)
			},
			states: map[string]ObservedState{
				"downloaded": ObservedFinished, "waiting_files_selection": ObservedAwaitSelection,
				"magnet_conversion": ObservedTransfer, "queued": ObservedTransfer, "downloading": ObservedTransfer, "compressing": ObservedTransfer, "uploading": ObservedTransfer,
				"error": ObservedFailed, "magnet_error": ObservedFailed, "virus": ObservedFailed, "dead": ObservedFailed,
				"other": ObservedUnknown, "": ObservedUnknown,
			}},
		{kind: config.DebridAllDebrid, badIDs: []string{"0", "-1", "1.5", "1.0", "1e3", "1" + strings.Repeat("0", 256)},
			// Exact past 2^53, any length, and a quoted integer (json.Number
			// takes it; the text is the id).
			goodIDs: [][2]string{{"9007199254740993", "9007199254740993"}, {"12345678901234567890", "12345678901234567890"}, {`"7"`, "7"},
				{"1" + strings.Repeat("0", 255), "1" + strings.Repeat("0", 255)}},
			list: func(rows ...string) string {
				return `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`
			},
			row: func(id, hash, status string) string {
				if id == "" {
					return fmt.Sprintf(`{"hash":"%s","statusCode":%s}`, hash, status)
				}
				return fmt.Sprintf(`{"id":%s,"hash":"%s","statusCode":%s}`, id, hash, status)
			},
			states: map[string]ObservedState{
				"0": ObservedTransfer, "1": ObservedTransfer, "2": ObservedTransfer, "3": ObservedTransfer, "4": ObservedFinished,
				"5": ObservedFailed, "6": ObservedFailed, "7": ObservedFailed, "8": ObservedFailed, "9": ObservedFailed, "10": ObservedFailed,
				"11": ObservedFailed, "12": ObservedFailed, "13": ObservedFailed, "14": ObservedFailed, "15": ObservedFailed,
				"16": ObservedUnknown, "99": ObservedUnknown, "-1": ObservedUnknown, "null": ObservedUnknown,
			}},
		{kind: config.DebridTorBox, badIDs: []string{"0", "-1", "1.5", "1.0", "1e3", "1" + strings.Repeat("0", 256), obsBigNumber(20)},
			goodIDs: [][2]string{{"9223372036854775808", "9223372036854775808"}, {"12345678901234567890", "12345678901234567890"}, {`"7"`, "7"},
				{"1" + strings.Repeat("0", 255), "1" + strings.Repeat("0", 255)}},
			list: func(rows ...string) string { return `{"success":true,"data":[` + strings.Join(rows, ",") + `]}` },
			row: func(id, hash, status string) string {
				if id == "" {
					return fmt.Sprintf(`{"hash":"%s",%s}`, hash, status)
				}
				return fmt.Sprintf(`{"id":%s,"hash":"%s",%s}`, id, hash, status)
			},
			states: obsTorBoxStates},
		{kind: config.DebridDebridLink, badIDs: []string{" ", "a,b", strings.Repeat("a", 257)},
			goodIDs: [][2]string{{".", "."}, {"a/b", "a/b"}, {strings.Repeat("a", 256), strings.Repeat("a", 256)}},
			list:    func(rows ...string) string { return `{"success":true,"value":[` + strings.Join(rows, ",") + `]}` },
			row: func(id, hash, state string) string {
				return fmt.Sprintf(`{"id":"%s","hashString":"%s",%s}`, id, hash, state)
			},
			// Written by hand; the full table is TestKeepDebridLinkStateTable.
			states: map[string]ObservedState{
				`"status":100`: ObservedFinished, `"status":104`: ObservedFinished, `"downloadPercent":100`: ObservedFinished,
				`"status":4,"downloadPercent":50`: ObservedTransfer, `"status":0,"downloadPercent":0`: ObservedTransfer,
				`"downloadPercent":0`: ObservedTransfer, `"status":4`: ObservedTransfer,
				`"status":-1`: ObservedUnknown, `"srvMaint":true,"status":100`: ObservedUnknown, `"status":4,"downloadPercent":1e400`: ObservedUnknown,
			}},
		{kind: config.DebridOffcloud, badIDs: []string{" ", ".", "..", " .. ", strings.Repeat("a", 257)},
			goodIDs: [][2]string{{"a,b", "a,b"}, {strings.Repeat("a", 256), strings.Repeat("a", 256)}},
			list:    func(rows ...string) string { return "[" + strings.Join(rows, ",") + "]" },
			row: func(id, hash, status string) string {
				return fmt.Sprintf(`{"requestId":"%s","originalLink":"magnet:?xt=urn:btih:%s","status":"%s"}`, id, hash, status)
			},
			states: map[string]ObservedState{
				"downloaded": ObservedFinished, "DOWNLOADED": ObservedFinished,
				"created": ObservedTransfer, "queued": ObservedTransfer, "downloading": ObservedTransfer,
				"stalled": ObservedFailed, "Stalled": ObservedFailed, "error": ObservedFailed, "failed": ObservedFailed, "canceled": ObservedFailed, "cancelled": ObservedFailed,
				"other": ObservedUnknown, "": ObservedUnknown,
			}},
		{kind: config.DebridTorrin, badIDs: []string{" ", ".", "..", strings.Repeat("a", 257)}, goodIDs: [][2]string{{"a/b", "a/b"}, {strings.Repeat("a", 256), strings.Repeat("a", 256)}},
			list: func(rows ...string) string { return "[" + strings.Join(rows, ",") + "]" },
			row: func(id, hash, status string) string {
				return fmt.Sprintf(`{"id":"%s","info_hash":"%s","status":"%s","created_at":"%s"}`, id, hash, status, torrinAt.Format(time.RFC3339))
			},
			states: map[string]ObservedState{
				"complete": ObservedFinished, "seeding": ObservedFinished,
				"pending": ObservedTransfer, "queued": ObservedTransfer, "downloading": ObservedTransfer, "processing": ObservedTransfer, "publishing": ObservedTransfer,
				"failed": ObservedFailed, "evicted": ObservedFailed, "other": ObservedUnknown,
			}},
	}
}

// obsTorBoxStates is TorBox's state table: the state string decides, a
// stall can recover, and a finished row not (yet) present is still moving
// unless its state says it expired.
var obsTorBoxStates = map[string]ObservedState{
	`"download_state":"cached","download_present":true,"download_finished":true`:       ObservedFinished,
	`"download_state":"downloading","download_present":true,"download_finished":false`: ObservedTransfer,
	`"download_state":"downloading"`:                                                   ObservedTransfer,
	`"download_state":"queued"`:                                                        ObservedTransfer,
	`"download_state":"paused"`:                                                        ObservedTransfer,
	`"download_state":"metaDL"`:                                                        ObservedTransfer,
	`"download_state":"stalled (no seeds)"`:                                            ObservedTransfer,
	`"download_state":"stalledDL"`:                                                     ObservedTransfer,
	`"download_state":"completed","download_present":false,"download_finished":true`:   ObservedTransfer,
	`"download_state":"cached","download_present":false,"download_finished":true`:      ObservedTransfer,
	`"download_state":"seeding","download_present":false,"download_finished":true`:     ObservedTransfer,
	`"download_state":"downloaded","download_present":false,"download_finished":true`:  ObservedTransfer,
	`"download_state":"expired","download_present":false,"download_finished":true`:     ObservedFailed,
	`"download_state":"error"`:                                                         ObservedFailed,
	`"download_state":"failed"`:                                                        ObservedFailed,
	`"download_state":"missingFiles"`:                                                  ObservedFailed,
	`"download_state":"reported missing"`:                                              ObservedFailed,
	`"download_state":"cancelled"`:                                                     ObservedFailed,
	`"download_state":"canceled"`:                                                      ObservedFailed,
	`"download_state":"other"`:                                                         ObservedUnknown,
	`"download_state":"stalledUP","download_present":true`:                             ObservedTransfer,
	`"download_state":"stalledUP","download_present":true,"download_finished":true`:    ObservedFinished,
	`"download_state":"expired","download_present":true,"download_finished":true`:      ObservedFailed,
	`"download_state":"completed","download_present":true,"download_finished":false`:   ObservedFinished,
	`"download_state":"other","download_present":false,"download_finished":true`:       ObservedUnknown,
	`"download_state":"cached","download_present":false,"download_finished":false`:     ObservedUnknown,
}

func obsHeld(kind string) string {
	switch kind {
	case config.DebridRealDebrid:
		return "downloaded"
	case config.DebridAllDebrid:
		return "4"
	case config.DebridTorBox:
		return `"download_state":"cached","download_present":true,"download_finished":true`
	case config.DebridDebridLink:
		return `"status":100`
	case config.DebridOffcloud:
		return "downloaded"
	}
	return "complete"
}

// Generated over every status and identity case of each listing provider,
// checked against these invariants (TorBox, Debrid-Link and Offcloud show
// presence only, so they never prove absence):
//   - a row with a valid id and v1 hash is kept, whatever its state: a row
//     never disappears because it failed;
//   - such a row, Unknown included, changes nothing concluded about another
//     hash: the reading stays complete and can still prove absence;
//   - a row whose identity cannot be read (blank, corrupt or v2-only-invalid
//     hash, blank, inexact or repeated id) leaves the reading Partial, never
//     proving absence, and is not kept;
//   - a valid v2-only hash is skipped without poisoning the reading;
//   - the matcher's view never offers a failed row and keeps the
//     account-level error for an Unknown one.
func TestKeepObservationRowRules(t *testing.T) {
	hashB := strings.Repeat("cd", 20)
	for _, pv := range obsRowProviders() {
		type identity struct {
			name, id, hash string
			valid, skip    bool
			want           string // the id a valid row is kept under
		}
		ids := []identity{
			{"valid", "2", hashB, true, false, "2"},
			{"upper", "2", strings.ToUpper(hashB), true, false, "2"},
			{"v2", "2", strings.Repeat("a", 64), false, true, ""},
			{"blank hash", "2", "", false, false, ""},
			{"corrupt hash", "2", "xyz", false, false, ""},
			{"bad v2", "2", strings.Repeat("z", 64), false, false, ""},
			{"blank id", "", hashB, false, false, ""},
			{"repeated id", "1", hashB, false, false, ""},
		}
		for _, bad := range pv.badIDs {
			ids = append(ids, identity{"id " + bad, bad, hashB, false, false, ""})
		}
		for _, good := range pv.goodIDs {
			ids = append(ids, identity{"id " + good[0], good[0], hashB, true, false, good[1]})
		}
		for status, want := range pv.states {
			for _, id := range ids {
				t.Run(fmt.Sprintf("%s/%s/%s", pv.kind, status, id.name), func(t *testing.T) {
					body := pv.list(pv.row("1", testHash, obsHeld(pv.kind)), pv.row(id.id, id.hash, status))
					s, _ := obsService(t, []string{pv.kind}, func(_ string, r *http.Request) (int, string) {
						if r.URL.Path == "/queued/getqueued" {
							return 200, "" // empty queue
						}
						return 200, body
					})
					o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
					first := ObservedItem{ObservedTorrent, "1", testHash, ObservedFinished}
					absence := slices.Contains(obsAbsenceKinds, pv.kind)
					switch {
					case id.valid:
						second := ObservedItem{ObservedTorrent, id.want, hashB, want}
						if o.Coverage != CoverageComplete || o.Err != nil || o.CanProveAbsence() != absence || !slices.Equal(o.Rows, []ObservedItem{first, second}) {
							t.Errorf("valid row: %+v", o)
						}
					case id.skip:
						if o.Coverage != CoverageComplete || o.CanProveAbsence() != absence || !slices.Equal(o.Rows, []ObservedItem{first}) {
							t.Errorf("v2 row: %+v", o)
						}
					default:
						kept := []ObservedItem{first}
						if pv.pagedIDs && (strings.TrimSpace(id.id) == "" || id.id == "1") || pv.kind == config.DebridOffcloud && id.name == "repeated id" {
							kept = nil
						}
						if o.Coverage != CoveragePartial || o.Err == nil || o.CanProveAbsence() || !slices.Equal(o.Rows, kept) {
							t.Errorf("unreadable identity: %+v", o)
						}
					}
					inv := o.inventory()
					err := inv.Err
					if got := inv.Items[hashB]; id.valid && want != ObservedFailed && want != ObservedUnknown && !slices.Equal(got, []KeepItem{{id.want, want != ObservedFinished}}) ||
						(!id.valid || want == ObservedFailed || want == ObservedUnknown) && len(got) != 0 {
						t.Errorf("view rows %v", got)
					}
					if id.valid && want == ObservedUnknown && !errors.Is(err, ErrListIncomplete) || id.valid && want != ObservedUnknown && err != nil {
						t.Errorf("view error %v", err)
					}
				})
			}
		}
	}
}

// AllDebrid proves an empty account only with an explicit []. Play's own
// decoder still reads every empty form as empty.
func TestKeepObservationAllDebridEmpty(t *testing.T) {
	for _, c := range []struct {
		data  string
		empty bool
	}{
		{`{"magnets":[]}`, true}, {`{"magnets": [ ] }`, true},
		{`{}`, false}, {`{"magnets":null}`, false}, {`{"magnets":{}}`, false},
	} {
		t.Run(c.data, func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridAllDebrid}, func(string, *http.Request) (int, string) {
				return 200, `{"status":"success","data":` + c.data + `}`
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if (o.Coverage == CoverageComplete) != c.empty || o.CanProveAbsence() != c.empty || !c.empty && (o.Coverage != CoveragePartial || !errors.Is(o.Err, ErrListIncomplete)) {
				t.Errorf("%+v", o)
			}
			if rows, err := adMagnetList([]byte(c.data)); err != nil || len(rows) != 0 {
				t.Errorf("Play's decoder: %v, %v", rows, err)
			}
		})
	}
}

// Torrin's keyset walk is complete only when it ends on a short page that
// kept to the cursor. After the first page any row, skipped ones included,
// without a time, newer than the cursor or repeating the cursor's own id
// ends the walk on that page as Partial; so do a null page and the page
// budget. The rows read are kept.
func TestKeepObservationTorrinWalk(t *testing.T) {
	// rows answers ids from..to, each one second older than the last.
	rows := func(from, to int, newest time.Time) string {
		var out []string
		for i := from; i <= to; i++ {
			out = append(out, fmt.Sprintf(`{"id":"j%d","info_hash":"%040x","status":"complete","created_at":"%s"}`, i, i, newest.Add(-time.Duration(i)*time.Second).Format(time.RFC3339Nano)))
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	// tied answers ids from..to, all created at the same time.
	tied := func(from, to int, at time.Time) string {
		var out []string
		for i := from; i <= to; i++ {
			out = append(out, fmt.Sprintf(`{"id":"j%d","info_hash":"%040x","status":"complete","created_at":"%s"}`, i, i, at.Format(time.RFC3339Nano)))
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	twoPages := map[string]bool{"page repeated": true, "page of v2 rows repeated": true, "repeated id": true,
		"short final page newer": true, "cursor row repeated at its own time": true, "short final page without time": true, "full page, newer first row": true}
	for _, c := range []struct {
		name     string
		page     func(n int) string
		complete bool
		kept     int
	}{
		{"two pages", func(n int) string {
			if n == 0 {
				return rows(1, 50, obsTime)
			}
			return rows(51, 52, obsTime)
		}, true, 52},
		{"empty", func(int) string { return "[]" }, true, 0},
		{"null first page", func(int) string { return "null" }, false, 0},
		{"null second page", func(n int) string {
			if n == 0 {
				return rows(1, 50, obsTime)
			}
			return "null"
		}, false, 50},
		{"cursor newer", func(n int) string {
			if n == 0 {
				return rows(1, 50, obsTime)
			}
			return rows(51, 100, obsTime.Add(time.Hour))
		}, false, 100},
		{"equal time, next id", func(n int) string {
			switch n {
			case 0:
				return rows(1, 50, obsTime)
			case 1:
				// Every row at the cursor's own time: ties move on by id.
				return tied(51, 100, obsTime.Add(-50*time.Second))
			}
			return "[]"
		}, true, 100},
		{"page repeated", func(int) string { return rows(1, 50, obsTime) }, false, 50},
		{"page of v2 rows repeated", func(int) string {
			return strings.ReplaceAll(rows(1, 50, obsTime), `"info_hash":"`, `"info_hash":"`+strings.Repeat("0", 24))
		}, false, 0},
		{"cursor row repeated at its own time", func(n int) string {
			if n == 0 {
				return rows(1, 50, obsTime)
			}
			// The cursor's own row again, at the cursor's time, with a hash
			// the reading skips: only the cursor id gives it away.
			return `[{"id":"j50","info_hash":"` + strings.Repeat("ab", 32) + `","status":"complete","created_at":"` + obsTime.Add(-50*time.Second).Format(time.RFC3339Nano) + `"}]`
		}, false, 50},
		{"short final page newer", func(n int) string {
			if n == 0 {
				return rows(1, 50, obsTime)
			}
			return rows(51, 52, obsTime.Add(time.Hour))
		}, false, 52},
		{"short final page without time", func(n int) string {
			if n == 0 {
				return rows(1, 50, obsTime)
			}
			return `[{"id":"j51","info_hash":"` + strings.Repeat("e", 40) + `","status":"complete"}]`
		}, false, 51},
		{"full page, newer first row", func(n int) string {
			if n == 0 {
				return rows(1, 50, obsTime)
			}
			page := rows(51, 100, obsTime)
			return strings.Replace(page, obsTime.Add(-51*time.Second).Format(time.RFC3339Nano), obsTime.Add(time.Hour).Format(time.RFC3339Nano), 1)
		}, false, 100},
		{"repeated id", func(n int) string {
			if n == 0 {
				return rows(1, 50, obsTime)
			}
			return `[{"id":"j50","info_hash":"` + testHash + `","status":"complete","created_at":"` + obsTime.Format(time.RFC3339) + `"}]`
		}, false, 50},
		{"page budget", func(n int) string { return rows(n*50+1, n*50+50, obsTime) }, false, 800},
	} {
		t.Run(c.name, func(t *testing.T) {
			pages := 0
			var cursor string
			var cursorAt time.Time
			s, _ := obsService(t, []string{config.DebridTorrin}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path != torrinJobsPath {
					return 404, ""
				}
				if got := r.URL.Query().Get("before_id"); got != cursor {
					t.Errorf("page %d asked before %q, want %q", pages, got, cursor)
				}
				if got, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("before")); cursor != "" && (err != nil || !got.Equal(cursorAt)) {
					t.Errorf("page %d asked before time %v (%v), want %v", pages, got, err, cursorAt)
				}
				body := c.page(pages)
				pages++
				if i := strings.LastIndex(body, `"id":"`); i >= 0 {
					cursor = body[i+6 : i+6+strings.IndexByte(body[i+6:], '"')]
				}
				if i := strings.LastIndex(body, `"created_at":"`); i >= 0 {
					cursorAt, _ = time.Parse(time.RFC3339Nano, body[i+14:i+14+strings.IndexByte(body[i+14:], '"')])
				}
				return 200, body
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if (o.Coverage == CoverageComplete) != c.complete || o.CanProveAbsence() != c.complete || !c.complete && o.Coverage != CoveragePartial || len(o.Rows) != c.kept {
				t.Errorf("coverage %d, %d rows, err %v", o.Coverage, len(o.Rows), o.Err)
			}
			// A second page that breaks the cursor ends the walk there.
			if pages > 16 || twoPages[c.name] && pages != 2 {
				t.Errorf("%d pages", pages)
			}
		})
	}
}

// TorBox's queue is read first but its rows are admitted after the list's,
// in a namespace of their own; the view spells them "queued:<id>" and omits
// the failed row.
func TestKeepObservationTorBoxQueueKind(t *testing.T) {
	s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/torrents/mylist":
			return 200, `{"success":true,"data":[{"id":7,"hash":"` + testHash + `","download_state":"downloading"},{"id":8,"hash":"` + testHash + `","download_state":"error"}]}`
		case "/queued/getqueued":
			return 200, `{"success":true,"data":[{"id":7,"hash":"` + testHash + `","type":"torrent"}]}`
		}
		return 200, ""
	})
	o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
	want := []ObservedItem{{ObservedTorrent, "7", testHash, ObservedTransfer}, {ObservedTorrent, "8", testHash, ObservedFailed}, {ObservedQueue, "7", testHash, ObservedTransfer}}
	if o.Coverage != CoverageComplete || o.Absence || o.CanProveAbsence() || !slices.Equal(o.Rows, want) {
		t.Errorf("%+v", o)
	}
	inv := o.inventory()
	if inv.Err != nil || !slices.Equal(inv.Items[testHash], []KeepItem{{"7", true}, {"queued:7", true}}) {
		t.Errorf("view %v, %v", inv.Items, inv.Err)
	}
}

// The matcher's view changes only where the new rules say so: each of
// these listings was read as a complete account before, and is now an
// incomplete one. A Real-Debrid selection wait stays a pending item.
func TestKeepInventoryViewChanges(t *testing.T) {
	torrinPage := func(from, to int, newest time.Time) string {
		var out []string
		for i := from; i <= to; i++ {
			out = append(out, fmt.Sprintf(`{"id":"j%d","info_hash":"%040x","status":"complete","created_at":"%s"}`, i, i, newest.Add(-time.Duration(i)*time.Second).Format(time.RFC3339Nano)))
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	ad := func(magnets string) string { return `{"status":"success","data":{` + magnets + `}}` }
	for _, c := range []struct {
		name       string
		make       func(ProviderOptions) Provider
		pages      []string
		incomplete bool
		items      []KeepItem // when set, the matcher is still offered exactly these
	}{
		{"AllDebrid code after the documented errors", func(o ProviderOptions) Provider { return newAllDebrid(testKey, o) },
			[]string{ad(`"magnets":[{"id":1,"hash":"` + testHash + `","statusCode":16}]`)}, true, nil},
		{"AllDebrid id zero", func(o ProviderOptions) Provider { return newAllDebrid(testKey, o) },
			[]string{ad(`"magnets":[{"id":0,"hash":"` + testHash + `","statusCode":4}]`)}, true, nil},
		{"AllDebrid fractional id", func(o ProviderOptions) Provider { return newAllDebrid(testKey, o) },
			[]string{ad(`"magnets":[{"id":1.5,"hash":"` + testHash + `","statusCode":4}]`)}, true, nil},
		{"AllDebrid null magnets", func(o ProviderOptions) Provider { return newAllDebrid(testKey, o) }, []string{ad(`"magnets":null`)}, true, nil},
		{"AllDebrid missing magnets", func(o ProviderOptions) Provider { return newAllDebrid(testKey, o) }, []string{ad(``)}, true, nil},
		{"AllDebrid failed row without hash", func(o ProviderOptions) Provider { return newAllDebrid(testKey, o) },
			[]string{ad(`"magnets":[{"id":1,"statusCode":5}]`)}, true, nil},
		{"Real-Debrid failed row with corrupt hash", func(o ProviderOptions) Provider { return newRealDebrid(testKey, o) },
			[]string{`[{"id":"1","hash":"xyz","status":"dead"}]`}, true, nil},
		{"Torrin failed row with corrupt hash", func(o ProviderOptions) Provider { return newTorrin(testKey, o) },
			[]string{`[{"id":"1","info_hash":"xyz","status":"failed"}]`}, true, nil},
		{"Torrin null page", func(o ProviderOptions) Provider { return newTorrin(testKey, o) }, []string{"null"}, true, nil},
		{"Torrin cursor newer", func(o ProviderOptions) Provider { return newTorrin(testKey, o) },
			[]string{torrinPage(1, 50, obsTime), torrinPage(51, 100, obsTime.Add(time.Hour)), "[]"}, true, nil},
		{"Torrin short final page newer", func(o ProviderOptions) Provider { return newTorrin(testKey, o) },
			[]string{torrinPage(1, 50, obsTime), torrinPage(51, 52, obsTime.Add(time.Hour))}, true, nil},
		{"Torrin id the detail read refuses", func(o ProviderOptions) Provider { return newTorrin(testKey, o) },
			[]string{`[{"id":"..","info_hash":"` + testHash + `","status":"complete"}]`}, true, []KeepItem{}},
		{"Torrin blank id", func(o ProviderOptions) Provider { return newTorrin(testKey, o) },
			[]string{`[{"id":" ","info_hash":"` + testHash + `","status":"complete"}]`}, true, []KeepItem{}},
		{"AllDebrid failed row, then a finished row with its id", func(o ProviderOptions) Provider { return newAllDebrid(testKey, o) },
			[]string{ad(`"magnets":[{"id":1,"hash":"` + testHash + `","statusCode":5},{"id":1,"hash":"` + testHash + `","statusCode":4}]`)}, true, []KeepItem{{"1", false}}},
		{"Torrin finished row, then a failed row with its id", func(o ProviderOptions) Provider { return newTorrin(testKey, o) },
			[]string{`[{"id":"1","info_hash":"` + testHash + `","status":"complete"},{"id":"1","info_hash":"` + testHash + `","status":"failed"}]`}, true, []KeepItem{{"1", false}}},
		{"Real-Debrid selection wait", func(o ProviderOptions) Provider { return newRealDebrid(testKey, o) },
			[]string{`[{"id":"1","hash":"` + testHash + `","status":"waiting_files_selection"}]`}, false, []KeepItem{{"1", true}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			page := 0
			p := c.make(keepReadOptions(func(*http.Request) (int, string) {
				body := c.pages[min(page, len(c.pages)-1)]
				page++
				return 200, body
			}))
			inv := KeepInventory{Items: map[string][]KeepItem{}}
			err := inv.list(keepReadContext(t.Context()), p)
			if errors.Is(err, ErrListIncomplete) != c.incomplete || c.items != nil && !slices.Equal(inv.Items[testHash], c.items) {
				t.Errorf("items %v, err %v", inv.Items, err)
			}
		})
	}
}

// A failed read is never a complete walk: before any row it is Failed,
// after rows it is Partial with the rows kept; either way the original error
// and its retry time survive. Real-Debrid's budget stop is Partial.
func TestKeepObservationReadErrors(t *testing.T) {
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
			rows = append(rows, fmt.Sprintf(`{"id":"j%d","info_hash":"%040x","status":"complete","created_at":"%s"}`, i, i, obsTime.Add(-time.Duration(i)*time.Second).Format(time.RFC3339)))
		}
		return "[" + strings.Join(rows, ",") + "]"
	}
	one := map[string]string{
		config.DebridRealDebrid: `[{"id":"1","hash":"` + testHash + `","status":"downloaded"}]`,
		config.DebridAllDebrid:  `{"status":"success","data":{"magnets":[{"id":1,"hash":"` + testHash + `","statusCode":4}]}}`,
		config.DebridDebridLink: `{"success":true,"value":[{"id":"1","hashString":"` + testHash + `","status":100}]}`,
		config.DebridOffcloud:   `[{"requestId":"1","originalLink":"magnet:?xt=urn:btih:` + testHash + `","status":"downloaded"}]`,
	}
	type step struct {
		kind string
		page func(n int) string // a page before the failure
		at   int                // the failing listing request
		kept int
	}
	var steps []step
	for kind, body := range one {
		steps = append(steps, step{kind: kind, page: func(int) string { return body }, at: 0})
	}
	steps = append(steps,
		step{kind: config.DebridRealDebrid, page: func(int) string {
			var rows []string
			for i := 1; i <= rdListPage; i++ {
				rows = append(rows, fmt.Sprintf(`{"id":"%d","hash":"%040x","status":"downloaded"}`, i, i))
			}
			return "[" + strings.Join(rows, ",") + "]"
		}, at: 1, kept: rdListPage},
		step{kind: config.DebridTorBox, page: func(int) string { return tbRows(1, 1000) }, at: 0},
		step{kind: config.DebridTorBox, page: func(int) string { return tbRows(1, 1000) }, at: 1, kept: 1000},
		step{kind: config.DebridTorrin, page: func(int) string { return trRows(1, 50) }, at: 0},
		step{kind: config.DebridTorrin, page: func(int) string { return trRows(1, 50) }, at: 1, kept: 50},
	)
	for _, st := range steps {
		for _, f := range []struct {
			name   string
			status int
			is     error
		}{{"auth", http.StatusUnauthorized, ErrAuth}, {"cooldown", http.StatusTooManyRequests, nil}, {"outage", http.StatusServiceUnavailable, nil}, {"transport", 0, nil}} {
			t.Run(fmt.Sprintf("%s/page%d/%s", st.kind, st.at+1, f.name), func(t *testing.T) {
				listed := 0
				s, _ := obsServiceH(t, []string{st.kind}, func(_ string, r *http.Request) (int, string, http.Header) {
					if r.URL.Path == "/queued/getqueued" {
						return 200, "", nil
					}
					if listed == st.at {
						listed++
						return f.status, `{"success":false,"status":"error","error":"failure"}`, nil
					}
					listed++
					if st.kind == config.DebridRealDebrid && st.at > 0 {
						// Real-Debrid asks for page two only when the total says so.
						return 200, st.page(listed - 1), http.Header{"X-Total-Count": {fmt.Sprint(rdListPage + 1)}}
					}
					return 200, st.page(listed - 1), nil
				})
				o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
				want := CoverageFailed
				if st.kept > 0 {
					want = CoveragePartial
				}
				if o.Coverage != want || len(o.Rows) != st.kept || o.CanProveAbsence() || f.is != nil && !errors.Is(o.Err, f.is) || errors.Is(o.Err, ErrListIncomplete) {
					t.Errorf("coverage %d, %d rows, err %v", o.Coverage, len(o.Rows), o.Err)
				}
				if f.status == http.StatusTooManyRequests && core.SourceRetryAt(o.Err).IsZero() {
					t.Errorf("retry time lost: %v", o.Err)
				}
			})
		}
	}
	t.Run("realdebrid budget", func(t *testing.T) {
		s, _ := obsServiceH(t, []string{config.DebridRealDebrid}, func(_ string, r *http.Request) (int, string, http.Header) {
			offset, limit := 0, 0
			fmt.Sscan(r.URL.Query().Get("offset"), &offset)
			fmt.Sscan(r.URL.Query().Get("limit"), &limit)
			var rows []string
			for i := offset + 1; i <= offset+limit; i++ {
				rows = append(rows, fmt.Sprintf(`{"id":"%d","hash":"%040x","status":"downloaded"}`, i, i))
			}
			return 200, "[" + strings.Join(rows, ",") + "]", http.Header{"X-Total-Count": {fmt.Sprint(rdListMaxRows + 4000)}}
		})
		o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
		if o.Coverage != CoveragePartial || len(o.Rows) == 0 || o.CanProveAbsence() || !errors.Is(o.Err, errRDListBudget) || !IsListBudgetStop(o.Err) {
			t.Errorf("coverage %d, %d rows, err %v", o.Coverage, len(o.Rows), o.Err)
		}
		// Only the budget stop: a list whose pages do not add up, a bad row
		// and any other failure are not a clean prefix.
		for _, err := range []error{errListUnsettled, errRDListCountMissing, ErrListIncomplete, fmt.Errorf("%w: %w", ErrListIncomplete, errListUnsettled), nil} {
			if IsListBudgetStop(err) {
				t.Errorf("budget stop: %v", err)
			}
		}
	})
	// Zero validated rows at the budget: an incomplete listing, not a budget
	// stop (the predicate's contract is "after validated pages").
	pad := strings.Repeat("x", 50<<10)
	row := func(i int) string {
		return fmt.Sprintf(`{"id":"%d","hash":"%040x","status":"downloaded","pad":"%s"}`, i, i, pad)
	}
	exact := func(n, size int) string { // n rows, the body exactly size bytes
		var rows []string
		for i := 1; i <= n; i++ {
			rows = append(rows, fmt.Sprintf(`{"id":"%d","hash":"%040x","status":"downloaded","pad":""}`, i, i))
		}
		body := "[" + strings.Join(rows, ",") + "]"
		fill := size - len(body)
		return strings.Replace(body, `"pad":""`, `"pad":"`+strings.Repeat("x", fill)+`"`, 1)
	}
	for _, tc := range []struct {
		name   string
		answer func(limit int) (string, http.Header)
	}{
		{"realdebrid budget: first page and its smaller retry over the byte budget", func(int) (string, http.Header) {
			var rows []string
			for i := 1; i <= 100; i++ {
				rows = append(rows, row(i))
			}
			return "[" + strings.Join(rows, ",") + "]", http.Header{"X-Total-Count": {fmt.Sprint(rdListMaxRows + 4000)}}
		}},
		{"realdebrid budget: no count, then the head probe out of budget", func(limit int) (string, http.Header) {
			if limit == rdListPage {
				var rows []string
				for i := 1; i <= 100; i++ {
					rows = append(rows, row(i))
				}
				return "[" + strings.Join(rows, ",") + "]", http.Header{"X-Total-Count": {fmt.Sprint(rdListMaxRows + 4000)}}
			}
			// The smaller retry fills what is left of the budget exactly and
			// carries no count: the head probe has nothing left to read.
			return exact(limit, rdListMaxBytes-rdListPageBytes-1), http.Header{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := obsServiceH(t, []string{config.DebridRealDebrid}, func(_ string, r *http.Request) (int, string, http.Header) {
				limit := 0
				fmt.Sscan(r.URL.Query().Get("limit"), &limit)
				body, h := tc.answer(limit)
				return 200, body, h
			})
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if len(o.Rows) != 0 || IsListBudgetStop(o.Err) || !errors.Is(o.Err, ErrListIncomplete) || o.Coverage == CoverageComplete {
				t.Errorf("coverage %d, %d rows, err %v", o.Coverage, len(o.Rows), o.Err)
			}
		})
	}
	t.Run("realdebrid budget with a row that cannot be identified", func(t *testing.T) {
		// The prefix skipped a row (a blank hash): an incomplete listing, not a
		// clean newest-first prefix.
		s, _ := obsServiceH(t, []string{config.DebridRealDebrid}, func(_ string, r *http.Request) (int, string, http.Header) {
			offset, limit := 0, 0
			fmt.Sscan(r.URL.Query().Get("offset"), &offset)
			fmt.Sscan(r.URL.Query().Get("limit"), &limit)
			var rows []string
			for i := offset + 1; i <= offset+limit; i++ {
				hash := fmt.Sprintf("%040x", i)
				if i == 2 {
					hash = ""
				}
				rows = append(rows, fmt.Sprintf(`{"id":"%d","hash":"%s","status":"downloaded"}`, i, hash))
			}
			return 200, "[" + strings.Join(rows, ",") + "]", http.Header{"X-Total-Count": {fmt.Sprint(rdListMaxRows + 4000)}}
		})
		o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
		if o.Coverage != CoveragePartial || len(o.Rows) == 0 || IsListBudgetStop(o.Err) || !errors.Is(o.Err, ErrListIncomplete) {
			t.Errorf("coverage %d, %d rows, err %v", o.Coverage, len(o.Rows), o.Err)
		}
	})
}

// At most sixteen listing accounts are read; the next gets the anonymous
// incomplete entry and no request, and the walk ends there. A cancelled
// context reads nothing. Unsupported accounts are named either way.
func TestKeepObservationAccountBound(t *testing.T) {
	var kinds []string
	for i := 1; i <= 17; i++ {
		kinds = append(kinds, fmt.Sprintf("%s#%d", config.DebridRealDebrid, i))
	}
	kinds = append([]string{config.DebridPremiumize}, kinds...)
	s, requests := obsService(t, kinds, nil)
	obs := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)
	if len(obs) != 18 || obs[0].Coverage != CoverageUnsupported {
		t.Fatalf("%d observations", len(obs))
	}
	for i, o := range obs[1:17] {
		if o.Coverage != CoverageComplete || o.ProviderID != "id-"+kinds[i+1] {
			t.Errorf("account %d: %+v", i+1, o)
		}
	}
	if last := obs[17]; last.Coverage != CoverageFailed || last.ProviderID != "" || !errors.Is(last.Err, ErrListIncomplete) || requests[kinds[17]].Load() != 0 {
		t.Errorf("seventeenth: %+v, %d requests", last, requests[kinds[17]].Load())
	}
	ctx, cancel := context.WithCancel(keepReadContext(t.Context()))
	cancel()
	before := requests[kinds[1]].Load()
	obs = s.ObserveKeepAccounts(ctx, obsClock)
	if len(obs) != 2 || obs[0].Coverage != CoverageUnsupported || obs[1].Coverage != CoverageFailed || requests[kinds[1]].Load() != before {
		t.Errorf("cancelled: %+v", obs)
	}
}

// obsDupBase is the matcher's view the earlier inventory gave for rows that
// share one hash, in order: a failed row was dropped before its id was
// looked at, an unknown row made the account incomplete without taking its
// id, the first other row with an id won, and the row bound counted the ids
// kept. With boundAll the bound counts every distinct id read instead,
// failed and unknown ones included (the listed change).
func obsDupBase(rows []ObservedItem, boundAll bool) ([]KeepItem, bool) {
	var items []KeepItem
	seen, read := map[string]bool{}, map[string]bool{}
	incomplete := false
	for _, r := range rows {
		if boundAll && !read[r.ID] {
			if len(read) >= rdListMaxRows {
				incomplete = true
				continue
			}
			read[r.ID] = true
		}
		switch {
		case r.State == ObservedFailed:
		case r.State == ObservedUnknown:
			incomplete = true
		case seen[r.ID]:
			incomplete = true
		case !boundAll && len(seen) >= rdListMaxRows:
			incomplete = true
		default:
			seen[r.ID] = true
			items = append(items, KeepItem{r.ID, r.State != ObservedFinished})
		}
	}
	return items, incomplete
}

// A repeated id makes the reading incomplete but never costs the matcher a
// row the earlier inventory offered, in the same order, up to the row bound
// (the pair is also read with the bound's worth of other ids between).
// Where a failed row shares the id the account is now incomplete, and past
// the bound failed and unknown ids count too (listed changes).
func TestKeepInventoryDuplicateIDs(t *testing.T) {
	states := []ObservedState{ObservedFinished, ObservedTransfer, ObservedFailed, ObservedUnknown}
	ad := map[ObservedState]string{ObservedFinished: "4", ObservedTransfer: "1", ObservedFailed: "5", ObservedUnknown: "null"}
	tr := map[ObservedState]string{ObservedFinished: "complete", ObservedTransfer: "queued", ObservedFailed: "failed", ObservedUnknown: "other"}
	dl := map[ObservedState]string{ObservedFinished: `"status":100`, ObservedTransfer: `"status":4,"downloadPercent":50`, ObservedUnknown: `"status":-1`}
	oc := map[ObservedState]string{ObservedFinished: "downloaded", ObservedTransfer: "downloading", ObservedFailed: "error", ObservedUnknown: "other"}
	tb := map[ObservedState]string{ObservedFinished: `"download_state":"cached","download_present":true,"download_finished":true`,
		ObservedTransfer: `"download_state":"downloading"`, ObservedFailed: `"download_state":"error"`, ObservedUnknown: `"download_state":"other"`}
	for _, a := range states {
		for _, b := range states {
			for _, between := range []int{0, 1, rdListMaxRows - 1, rdListMaxRows} {
				rows := []ObservedItem{{ObservedTorrent, "1", testHash, a}}
				for i := range between {
					rows = append(rows, ObservedItem{ObservedTorrent, fmt.Sprint(i + 2), testHash, ObservedFinished})
				}
				rows = append(rows, ObservedItem{ObservedTorrent, "1", testHash, b})
				wantItems, wantIncomplete := obsDupBase(rows, true)
				if earlier, _ := obsDupBase(rows, false); between < rdListMaxRows && !slices.Equal(earlier, wantItems) {
					t.Fatalf("below the bound the view must equal the earlier one: %d rows between", between)
				}
				listed := a == ObservedFailed || b == ObservedFailed
				for _, pv := range []struct {
					name string
					make func(ProviderOptions) Provider
					body func([]ObservedItem) string
				}{
					{"AllDebrid", func(o ProviderOptions) Provider { return newAllDebrid(testKey, o) }, func(rs []ObservedItem) string {
						var out []string
						for _, r := range rs {
							out = append(out, fmt.Sprintf(`{"id":%s,"hash":"%s","statusCode":%s}`, r.ID, r.Hash, ad[r.State]))
						}
						return `{"status":"success","data":{"magnets":[` + strings.Join(out, ",") + `]}}`
					}},
					{"TorBox", func(o ProviderOptions) Provider { return newTorBox(testKey, o) }, func(rs []ObservedItem) string {
						var out []string
						for _, r := range rs {
							out = append(out, fmt.Sprintf(`{"id":%s,"hash":"%s",%s}`, r.ID, r.Hash, tb[r.State]))
						}
						return `{"success":true,"data":[` + strings.Join(out, ",") + `]}`
					}},
					{"DebridLink", func(o ProviderOptions) Provider { return newDebridLink(testKey, o) }, func(rs []ObservedItem) string {
						var out []string
						for _, r := range rs {
							out = append(out, fmt.Sprintf(`{"id":"%s","hashString":"%s",%s}`, r.ID, r.Hash, dl[r.State]))
						}
						return `{"success":true,"value":[` + strings.Join(out, ",") + `]}`
					}},
					{"Offcloud", func(o ProviderOptions) Provider { return newOffcloud(testKey, o) }, func(rs []ObservedItem) string {
						var out []string
						for _, r := range rs {
							out = append(out, fmt.Sprintf(`{"requestId":"%s","originalLink":"magnet:?xt=urn:btih:%s","status":"%s"}`, r.ID, r.Hash, oc[r.State]))
						}
						return "[" + strings.Join(out, ",") + "]"
					}},
					{"Torrin", func(o ProviderOptions) Provider { return newTorrin(testKey, o) }, func(rs []ObservedItem) string {
						var out []string
						for _, r := range rs {
							out = append(out, fmt.Sprintf(`{"id":"%s","info_hash":"%s","status":"%s"}`, r.ID, r.Hash, tr[r.State]))
						}
						return "[" + strings.Join(out, ",") + "]"
					}},
				} {
					if (pv.name == "Torrin" || pv.name == "DebridLink") && between > 1 {
						continue // their page budgets end far below the bound
					}
					if pv.name == "DebridLink" && (a == ObservedFailed || b == ObservedFailed) {
						continue // Debrid-Link has no failed state
					}
					t.Run(fmt.Sprintf("%s/%d-%d/%d", pv.name, a, b, between), func(t *testing.T) {
						t.Parallel()
						body := pv.body(rows)
						p := pv.make(keepReadOptions(func(r *http.Request) (int, string) {
							switch {
							case r.URL.Path == "/queued/getqueued":
								return 200, `{"success":true,"data":[]}`
							case pv.name == "TorBox":
								// TorBox pages by offset and limit.
								off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
								limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
								off = min(off, len(rows))
								return 200, pv.body(rows[off:min(off+limit, len(rows))])
							}
							return 200, body
						}))
						var o Observation
						o.Err = o.list(keepReadContext(t.Context()), p)
						inv := o.inventory()
						err := inv.Err
						if !slices.Equal(inv.Items[testHash], wantItems) {
							t.Errorf("%d items, earlier inventory %d", len(inv.Items[testHash]), len(wantItems))
						}
						if errors.Is(err, ErrListIncomplete) != (wantIncomplete || listed) {
							t.Errorf("err %v, earlier incomplete %t, listed change %t", err, wantIncomplete, listed)
						}
						if !errors.Is(o.Err, ErrListIncomplete) {
							t.Errorf("a repeated id read as complete: %v", o.Err)
						}
						// The reading keeps, per id, its first usable row if it has
						// one and otherwise its first row, in the order read; only
						// the first distinct ids up to the bound are read.
						usable := func(s ObservedState) bool { return s != ObservedFailed && s != ObservedUnknown }
						first, firstUsable := map[string]int{}, map[string]int{}
						for j, q := range rows {
							if _, ok := first[q.ID]; !ok {
								first[q.ID] = j
							}
							if _, ok := firstUsable[q.ID]; !ok && usable(q.State) {
								firstUsable[q.ID] = j
							}
						}
						var wantRows []ObservedItem
						admitted := map[string]bool{}
						for i, r := range rows {
							if i == first[r.ID] {
								admitted[r.ID] = len(admitted) < rdListMaxRows
							}
							fu, ok := firstUsable[r.ID]
							if admitted[r.ID] && (ok && i == fu || !ok && i == first[r.ID]) {
								wantRows = append(wantRows, r)
							}
						}
						if !slices.Equal(o.Rows, wantRows) {
							t.Errorf("%d rows, want %d", len(o.Rows), len(wantRows))
						}
					})
				}
			}
		}
	}
}

// Refusals come before the clock: a replaced account or explicit Play is
// refused with no clock read and no request.
func TestKeepObservationRefusedBeforeClock(t *testing.T) {
	s, requests := obsService(t, []string{config.DebridRealDebrid, config.DebridAllDebrid}, nil)
	clocks := 0
	obs := s.ObserveKeepAccounts(core.WithExplicitPlay(t.Context()), func(context.Context) (time.Time, error) {
		clocks++
		return obsTime, nil
	})
	if clocks != 0 || obs[0].Coverage != CoverageFailed || obs[1].Coverage != CoverageFailed {
		t.Errorf("explicit Play: %d clock reads, %+v", clocks, obs)
	}
	// The first account's clock read replaces the second account's entry.
	second := s.entries[1]
	obs = s.ObserveKeepAccounts(keepReadContext(t.Context()), func(context.Context) (time.Time, error) {
		clocks++
		s.mu.Lock()
		replaced := newEntry(second.config(), 4)
		replaced.p = second.p
		s.entries[1] = replaced
		s.mu.Unlock()
		return obsTime, nil
	})
	if clocks != 1 || obs[0].Coverage != CoverageComplete || obs[1].Coverage != CoverageFailed || requests[config.DebridAllDebrid].Load() != 0 {
		t.Errorf("replaced account: %d clock reads, %d requests, %+v", clocks, requests[config.DebridAllDebrid].Load(), obs)
	}
	// After the reading, a replaced entry withdraws all authority.
	if !obs[0].CanShowPresence() || !obs[0].CanProveAbsence() {
		t.Fatalf("current reading: %+v", obs[0])
	}
	s.mu.Lock()
	s.entries[0] = newEntry(s.entries[0].config(), 4)
	s.entries[0].p = second.p
	s.mu.Unlock()
	if obs[0].CanShowPresence() || obs[0].CanProveAbsence() {
		t.Error("a replaced account keeps its authority")
	}
}

// No account identity, no reading: a failed lookup or a blank user is
// Failed, never Partial.
func TestKeepObservationAccountIdentity(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
	}{{"lookup fails", http.StatusServiceUnavailable, `{}`}, {"blank user", 200, `{"username":"","type":"premium"}`}} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridRealDebrid}, nil)
			s.entries[0].p = newRealDebrid(testKey, keepReadOptions(func(r *http.Request) (int, string) {
				if r.URL.Path == "/user" {
					return c.status, c.body
				}
				return 200, `[{"id":"1","hash":"` + testHash + `","status":"downloaded"}]`
			}))
			o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
			if o.Coverage != CoverageFailed || o.AccountFP != "" || len(o.Rows) != 0 || o.CanShowPresence() {
				t.Errorf("%+v", o)
			}
			// A failed lookup keeps its own error.
			if c.status != 200 && errors.Is(o.Err, ErrListIncomplete) {
				t.Errorf("lookup error lost: %v", o.Err)
			}
		})
	}
}

// The entry's breaker and the account's pause refuse a reading before any
// request, with their retry time; a rate limit met during the reading ends
// it with a retry time, from the provider's pacer or, where the provider
// answers without one (TorBox), from the account's pause.
func TestKeepObservationEntryPauses(t *testing.T) {
	now := func() time.Time { return obsTime }
	setup := func(t *testing.T) (*Service, *entry, *atomic.Int32) {
		s, requests := obsService(t, []string{config.DebridAllDebrid}, nil)
		s.now = now
		e := s.entries[0]
		e.api = &accountPacer{identity: "id-alldebrid", kind: config.DebridAllDebrid, now: now}
		return s, e, requests[config.DebridAllDebrid]
	}
	t.Run("breaker", func(t *testing.T) {
		s, e, requests := setup(t)
		e.until, e.state, e.lastError = obsTime.Add(time.Hour), "auth_failed", "rejected"
		o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
		if requests.Load() != 0 || o.Coverage != CoverageFailed || !errors.Is(o.Err, ErrAuth) {
			t.Errorf("%d requests, %+v", requests.Load(), o)
		}
	})
	t.Run("paused", func(t *testing.T) {
		s, e, requests := setup(t)
		e.api.pause(time.Hour)
		o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
		if until := e.api.retryAt(); requests.Load() != 0 || o.Coverage != CoverageFailed || !until.After(obsTime) || !core.SourceRetryAt(o.Err).Equal(until) {
			t.Errorf("%d requests, %+v, retry %v", requests.Load(), o, core.SourceRetryAt(o.Err))
		}
	})
	t.Run("rate limited", func(t *testing.T) {
		// A rate limit answered in the body still ends the reading with a
		// retry time (the provider's pacer attaches it).
		s, e, _ := setup(t)
		e.p = newAllDebrid(testKey, keepReadOptions(func(r *http.Request) (int, string) {
			if r.URL.Path == "/v4/user" {
				return 200, obsAccounts[r.URL.Path]
			}
			e.api.pause(2 * time.Hour)
			return 200, `{"status":"error","error":{"code":"TOO_MANY_REQUESTS","message":"slow down"}}`
		}))
		o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
		if o.Coverage != CoverageFailed || core.SourceRetryAt(o.Err).IsZero() {
			t.Errorf("%+v, retry %v", o, core.SourceRetryAt(o.Err))
		}
	})
	t.Run("TorBox rate limit without retry time", func(t *testing.T) {
		// TorBox answers a rate limit without a retry time; the account
		// was paused meanwhile (by Play, say): the pause is the retry time.
		var e *entry
		s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
			e.api.pause(time.Hour)
			return 200, `{"success":false,"error":"RATE_LIMITED","detail":"slow down"}`
		})
		e = s.entries[0]
		e.api = e.p.(interface{ apiAccount() *accountPacer }).apiAccount() // as the service wires it
		o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
		if o.Coverage != CoverageFailed || core.SourceRetryAt(o.Err).IsZero() {
			t.Errorf("%+v, retry %v", o, core.SourceRetryAt(o.Err))
		}
	})
}

// Files reads an item's files under the reading's isolation: on the kept
// background lane, refused during explicit Play and once the entry is
// replaced.
func TestKeepObservationFiles(t *testing.T) {
	s, _ := obsService(t, []string{config.DebridTorrin}, func(_ string, r *http.Request) (int, string) {
		switch r.URL.Path {
		case torrinJobsPath:
			return 200, `[{"id":"7","info_hash":"` + testHash + `","status":"complete"}]`
		case torrinJobsPath + "/7":
			return 200, `{"id":"7","info_hash":"` + testHash + `","status":"complete","stream_urls":[{"file_name":"Film.mkv","size":9}]}`
		}
		return 404, ""
	})
	o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
	files, err := o.Files(t.Context(), testHash, "7")
	if err != nil || !slices.Equal(files, []KeepFile{{"Film.mkv", 9, true}}) {
		t.Fatalf("files %v, %v", files, err)
	}
	if _, err := o.Files(core.WithExplicitPlay(t.Context()), testHash, "7"); err == nil {
		t.Error("explicit Play read files")
	}
	s.mu.Lock()
	s.entries = nil
	s.mu.Unlock()
	if _, err := o.Files(t.Context(), testHash, "7"); err == nil {
		t.Error("a replaced account read files")
	}
}

// A listing kind whose adapter the reading cannot walk (here a wrapped
// provider) is Unsupported, with no request.
func TestKeepObservationUnwalkableAdapter(t *testing.T) {
	s, requests := obsService(t, []string{config.DebridRealDebrid}, nil)
	s.entries[0].p = struct{ Provider }{s.entries[0].p}
	o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
	if o.Coverage != CoverageUnsupported || !errors.Is(o.Err, ErrUnsupported) || requests[config.DebridRealDebrid].Load() != 0 {
		t.Errorf("%d requests, %+v", requests[config.DebridRealDebrid].Load(), o)
	}
}

// An AllDebrid id with a leading zero never reaches the id rule: JSON has no
// such number and json.Number refuses such a string, so the listing fails.
func TestKeepObservationAllDebridLeadingZero(t *testing.T) {
	for _, id := range []string{`01`, `"01"`} {
		s, _ := obsService(t, []string{config.DebridAllDebrid}, func(string, *http.Request) (int, string) {
			return 200, `{"status":"success","data":{"magnets":[{"id":` + id + `,"hash":"` + testHash + `","statusCode":4}]}}`
		})
		if o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]; o.Coverage != CoverageFailed || len(o.Rows) != 0 || o.CanShowPresence() {
			t.Errorf("%s: %+v", id, o)
		}
	}
}

// obsBigNumber is a valid JSON number of n bytes that neither integer nor
// float conversion can hold.
func obsBigNumber(n int) string { return "1" + strings.Repeat("0", n-5) + "e400" }
