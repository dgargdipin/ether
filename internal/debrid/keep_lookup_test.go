package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// cutBody starts a scripted body whose read fails after the rest.
const cutBody = "\x00cut:"

// lookupAnswer is one scripted provider answer.
type lookupAnswer struct {
	status int
	body   string
}

// lookupService configures one account of kind (id "id-<kind>") whose
// requests are answered from answers by path ("" when no answer is
// scripted: 500). Every request must be a read on the kept background
// lane; requests counts them.
func lookupService(t *testing.T, kind string, answers map[string]lookupAnswer) (*Service, *entry, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	opts := keepReadOptions(func(r *http.Request) (int, string) {
		requests.Add(1)
		if r.Method == http.MethodDelete || lane.Of(r.Context()).Lane != lane.BackgroundKept || core.IndexerPurpose(r.Context()) != core.IndexerPurposeKeep {
			t.Errorf("%s: request off the kept background lane: %s %s", kind, r.Method, r.URL.Path)
		}
		a, ok := answers[r.URL.Path]
		if !ok {
			return http.StatusInternalServerError, `{}`
		}
		return a.status, a.body
	})
	read := opts.HTTPClient.Transport
	opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := read.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		if b, _ := io.ReadAll(resp.Body); bytes.HasPrefix(b, []byte(cutBody)) {
			// The answer is cut: its body fails after the rest is read.
			resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(b[len(cutBody):]), iotest.ErrReader(io.ErrUnexpectedEOF)))
		} else {
			resp.Body = io.NopCloser(bytes.NewReader(b))
		}
		return resp, nil
	})}
	info, ok := LookupKind(kind)
	if !ok {
		t.Fatalf("kind %q is not registered", kind)
	}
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
	return s, e, requests
}

// The by-id lookup's answers, provider by provider. Gone is one rule: the
// answer was read whole, has the status the provider's "no such item"
// answer comes with, is exactly that answer, and the provider's own
// classifier reads it as gone and as nothing else. Real-Debrid's 404
// unknown_ressource and TorBox's 404 ITEM_NOT_FOUND were measured after a
// delete; AllDebrid's 200 MAGNET_INVALID_ID and Torrin's 404 "job not found"
// are documented. Offcloud has no confirmed absence response. Every neighbour (the same
// status with another code, the same code with another status, an empty,
// HTML or cut body, an auth error, a throttle) and every answer naming
// another id is Unknown, whatever Play makes of it.
func TestKeepLookupAnswers(t *testing.T) {
	upper := strings.ToUpper(testHash)
	rdInfo := "/torrents/info/7"
	tbList := "/torrents/mylist"
	tbItem := func(id, state string) string {
		return `{"success":true,"data":{"id":` + id + `,"hash":"` + upper + `","download_state":"` + state + `","download_present":true,"download_finished":true}}`
	}
	adStatus := "/v4.1/magnet/status"
	ocStatus, ocHistory := "/cloud/status", "/cloud/history"
	ocHeld := lookupAnswer{200, `[{"requestId":"7","originalLink":"magnet:?xt=urn:btih:` + upper + `","status":"downloaded"}]`}
	tjob := torrinJobsPath + "/7"
	for _, tc := range []struct {
		kind, name, id string
		answers        map[string]lookupAnswer
		want           KeepAnswer
		state          ObservedState
	}{
		{config.DebridRealDebrid, "finished", "7", map[string]lookupAnswer{rdInfo: {200, `{"id":"7","hash":"` + upper + `","status":"downloaded"}`}}, KeepPresent, ObservedFinished},
		{config.DebridRealDebrid, "measured before delete", "7", map[string]lookupAnswer{rdInfo: {200, `{"id":"7","hash":"` + testHash + `","status":"waiting_files_selection"}`}}, KeepPresent, ObservedAwaitSelection},
		{config.DebridRealDebrid, "measured after delete", "7", map[string]lookupAnswer{rdInfo: {404, "{\n\t\"error\": \"unknown_ressource\",\n\t\"error_code\": 7\n}"}}, KeepGone, 0},
		{config.DebridRealDebrid, "other code on 404", "7", map[string]lookupAnswer{rdInfo: {404, `{"error":"unavailable_file","error_code":24}`}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "code 7 not on 404", "7", map[string]lookupAnswer{rdInfo: {503, `{"error":"unknown_ressource","error_code":7}`}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "bare 404", "7", map[string]lookupAnswer{rdInfo: {404, `<html>not found</html>`}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "another id", "7", map[string]lookupAnswer{rdInfo: {200, `{"id":"8","hash":"` + testHash + `","status":"downloaded"}`}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "no hash", "7", map[string]lookupAnswer{rdInfo: {200, `{"id":"7","hash":"zz","status":"downloaded"}`}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "malformed", "7", map[string]lookupAnswer{rdInfo: {200, `{"id":`}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "bad token", "7", map[string]lookupAnswer{rdInfo: {401, `{"error":"bad_token","error_code":8}`}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "code 7 named bad_token", "7", map[string]lookupAnswer{rdInfo: {404, `{"error":"bad_token","error_code":7}`}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "empty 404", "7", map[string]lookupAnswer{rdInfo: {404, ``}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "cut 404", "7", map[string]lookupAnswer{rdInfo: {404, cutBody + `{"error":"unknown_ressource","error_code":7}`}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "throttled", "7", map[string]lookupAnswer{rdInfo: {429, `{}`}}, KeepUnknown, 0},
		{config.DebridRealDebrid, "dot id", "..", nil, KeepUnknown, 0},

		{config.DebridTorBox, "finished", "7", map[string]lookupAnswer{tbList: {200, tbItem("7", "cached")}}, KeepPresent, ObservedFinished},
		{config.DebridTorBox, "measured after delete", "7", map[string]lookupAnswer{tbList: {404, `{"success":true,"error":"ITEM_NOT_FOUND","detail":"No torrents found for this user.","data":{}}`}}, KeepGone, 0},
		{config.DebridTorBox, "measured malformed id", "7", map[string]lookupAnswer{tbList: {422, `{"success":false,"error":"VALIDATION_ERROR","detail":"The request contains invalid values. See data for each problem.","data":[{}]}`}}, KeepUnknown, 0},
		{config.DebridTorBox, "measured plan refusal", "7", map[string]lookupAnswer{tbList: {403, `{"success":false,"error":"PLAN_RESTRICTED_FEATURE","detail":"API feature not available on your plan.","data":null}`}}, KeepUnknown, 0},
		{config.DebridTorBox, "malformed answer", "7", map[string]lookupAnswer{tbList: {200, `{"success":true,"data":"none"}`}}, KeepUnknown, 0},
		{config.DebridTorBox, "no id", "7", map[string]lookupAnswer{tbList: {200, `{"success":true,"data":{}}`}}, KeepUnknown, 0},
		{config.DebridTorBox, "another not-found code", "7", map[string]lookupAnswer{tbList: {404, `{"success":false,"error":"DOWNLOAD_NOT_FOUND","data":null}`}}, KeepUnknown, 0},
		{config.DebridTorBox, "not found off 404", "7", map[string]lookupAnswer{tbList: {500, `{"success":false,"error":"ITEM_NOT_FOUND","data":null}`}}, KeepUnknown, 0},
		{config.DebridTorBox, "database error", "7", map[string]lookupAnswer{tbList: {500, `{"success":false,"error":"DATABASE_ERROR","data":null}`}}, KeepUnknown, 0},
		{config.DebridTorBox, "empty 404", "7", map[string]lookupAnswer{tbList: {404, ``}}, KeepUnknown, 0},
		{config.DebridTorBox, "404 page", "7", map[string]lookupAnswer{tbList: {404, `<html>not found</html>`}}, KeepUnknown, 0},
		{config.DebridTorBox, "cut 404", "7", map[string]lookupAnswer{tbList: {404, cutBody + `{"success":false,"error":"ITEM_NOT_FOUND","data":null}`}}, KeepUnknown, 0},
		{config.DebridTorBox, "bad token", "7", map[string]lookupAnswer{tbList: {401, `{"success":false,"error":"BAD_TOKEN","data":null}`}}, KeepUnknown, 0},
		{config.DebridTorBox, "throttled", "7", map[string]lookupAnswer{tbList: {429, `{}`}}, KeepUnknown, 0},
		{config.DebridTorBox, "another id", "7", map[string]lookupAnswer{tbList: {200, tbItem("8", "cached")}}, KeepUnknown, 0},
		{config.DebridTorBox, "inexact id", "7", map[string]lookupAnswer{tbList: {200, tbItem("7.0", "cached")}}, KeepUnknown, 0},
		{config.DebridTorBox, "not a number", "x7", nil, KeepUnknown, 0},

		{config.DebridAllDebrid, "finished", "7", map[string]lookupAnswer{adStatus: {200, `{"status":"success","data":{"magnets":{"id":7,"hash":"` + upper + `","statusCode":4}}}`}}, KeepPresent, ObservedFinished},
		{config.DebridAllDebrid, "one in a list", "7", map[string]lookupAnswer{adStatus: {200, `{"status":"success","data":{"magnets":[{"id":7,"hash":"` + testHash + `","statusCode":1}]}}`}}, KeepPresent, ObservedTransfer},
		{config.DebridAllDebrid, "invalid id", "7", map[string]lookupAnswer{adStatus: {200, `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"Magnet ID is invalid"}}`}}, KeepGone, 0},
		{config.DebridAllDebrid, "invalid id on a 5xx", "7", map[string]lookupAnswer{adStatus: {503, `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "empty answer", "7", map[string]lookupAnswer{adStatus: {200, `{"status":"success","data":{"magnets":[]}}`}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "another not-found code", "7", map[string]lookupAnswer{adStatus: {200, `{"status":"error","error":{"code":"MAGNET_NOT_FOUND","message":"x"}}`}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "another id", "7", map[string]lookupAnswer{adStatus: {200, `{"status":"success","data":{"magnets":{"id":8,"hash":"` + testHash + `","statusCode":4}}}`}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "two magnets", "7", map[string]lookupAnswer{adStatus: {200, `{"status":"success","data":{"magnets":[{"id":7,"hash":"` + testHash + `","statusCode":4},{"id":7,"hash":"` + testHash + `","statusCode":4}]}}`}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "bad key", "7", map[string]lookupAnswer{adStatus: {200, `{"status":"error","error":{"code":"AUTH_BAD_APIKEY","message":"x"}}`}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "invalid id on a 401", "7", map[string]lookupAnswer{adStatus: {401, `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "invalid id on a 404", "7", map[string]lookupAnswer{adStatus: {404, `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "empty body", "7", map[string]lookupAnswer{adStatus: {200, ``}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "page", "7", map[string]lookupAnswer{adStatus: {200, `<html>`}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "cut", "7", map[string]lookupAnswer{adStatus: {200, cutBody + `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`}}, KeepUnknown, 0},
		{config.DebridAllDebrid, "throttled", "7", map[string]lookupAnswer{adStatus: {429, `{}`}}, KeepUnknown, 0},

		{config.DebridOffcloud, "finished", "7", map[string]lookupAnswer{ocStatus: {200, `{"status":{"status":"downloaded","requestId":"7"}}`}, ocHistory: ocHeld}, KeepPresent, ObservedFinished},
		{config.DebridOffcloud, "flat status", "7", map[string]lookupAnswer{ocStatus: {200, `{"status":"downloading"}`}, ocHistory: ocHeld}, KeepPresent, ObservedTransfer},
		{config.DebridOffcloud, "not found", "7", map[string]lookupAnswer{ocStatus: {404, `{"error":"not found"}`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "route not found", "7", map[string]lookupAnswer{ocStatus: {404, `{"error":"route not found"}`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "not found, empty body", "7", map[string]lookupAnswer{ocStatus: {404, ``}}, KeepUnknown, 0},
		{config.DebridOffcloud, "no auth on a 404", "7", map[string]lookupAnswer{ocStatus: {404, `{"error":"NOAUTH"}`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "plan on a 404", "7", map[string]lookupAnswer{ocStatus: {404, `{"not_available":"cloud"}`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "throttle on a 404", "7", map[string]lookupAnswer{ocStatus: {404, `{"error":"too many requests"}`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "not found and premium", "7", map[string]lookupAnswer{ocStatus: {404, `{"error":"not found: premium only"}`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "other error on a 404", "7", map[string]lookupAnswer{ocStatus: {404, `{"error":"route missing"}`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "empty object on a 404", "7", map[string]lookupAnswer{ocStatus: {404, `{}`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "cut 404", "7", map[string]lookupAnswer{ocStatus: {404, cutBody + `{"error":"not found"}`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "status of another request", "7", map[string]lookupAnswer{ocStatus: {200, `{"status":{"status":"downloaded","requestId":"8"}}`}, ocHistory: ocHeld}, KeepUnknown, 0},
		{config.DebridOffcloud, "flat status of another request", "7", map[string]lookupAnswer{ocStatus: {200, `{"status":"downloaded","requestId":"8"}`}, ocHistory: ocHeld}, KeepUnknown, 0},
		{config.DebridOffcloud, "flat status of expected request", "7", map[string]lookupAnswer{ocStatus: {200, `{"status":"downloaded","requestId":"7"}`}, ocHistory: ocHeld}, KeepPresent, ObservedFinished},
		{config.DebridOffcloud, "404 page", "7", map[string]lookupAnswer{ocStatus: {404, `<html>`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "not found off 404", "7", map[string]lookupAnswer{ocStatus: {200, `{"error":"not found"}`}}, KeepUnknown, 0},
		{config.DebridOffcloud, "unreadable status", "7", map[string]lookupAnswer{ocStatus: {200, `{"status":5}`}, ocHistory: ocHeld}, KeepUnknown, 0},
		{config.DebridOffcloud, "not in the history", "7", map[string]lookupAnswer{ocStatus: {200, `{"status":"downloaded"}`}, ocHistory: {200, `[]`}}, KeepUnknown, 0},

		{config.DebridTorrin, "finished", "7", map[string]lookupAnswer{tjob: {200, `{"id":"7","info_hash":"` + upper + `","status":"complete"}`}}, KeepPresent, ObservedFinished},
		{config.DebridTorrin, "job not found", "7", map[string]lookupAnswer{tjob: {404, `{"error":"job not found"}`}}, KeepGone, 0},
		{config.DebridTorrin, "another 404", "7", map[string]lookupAnswer{tjob: {404, `{"error":"route not found"}`}}, KeepUnknown, 0},
		{config.DebridTorrin, "gone status", "7", map[string]lookupAnswer{tjob: {410, `{"error":"job not found"}`}}, KeepUnknown, 0},
		{config.DebridTorrin, "empty 404", "7", map[string]lookupAnswer{tjob: {404, ``}}, KeepUnknown, 0},
		{config.DebridTorrin, "404 page", "7", map[string]lookupAnswer{tjob: {404, `<html>job not found</html>`}}, KeepUnknown, 0},
		{config.DebridTorrin, "cut 404", "7", map[string]lookupAnswer{tjob: {404, cutBody + `{"error":"job not found"}`}}, KeepUnknown, 0},
		{config.DebridTorrin, "unauthorized", "7", map[string]lookupAnswer{tjob: {401, `{"error":"job not found"}`}}, KeepUnknown, 0},
		{config.DebridTorrin, "throttled", "7", map[string]lookupAnswer{tjob: {429, `{}`}}, KeepUnknown, 0},
		{config.DebridTorrin, "another id", "7", map[string]lookupAnswer{tjob: {200, `{"id":"8","info_hash":"` + testHash + `","status":"complete"}`}}, KeepUnknown, 0},
		{config.DebridTorrin, "dot id", ".", nil, KeepUnknown, 0},
	} {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			s, e, requests := lookupService(t, tc.kind, tc.answers)
			got := s.LookupKeepItem(t.Context(), "id-"+tc.kind, e.accountFP(), ObservedTorrent, tc.id)
			if got.Answer != tc.want {
				t.Fatalf("answer %v (err %v), want %v", got.Answer, got.Err, tc.want)
			}
			switch tc.want {
			case KeepPresent:
				if got.Hash != testHash || got.State != tc.state || got.Err != nil {
					t.Fatalf("present as %q %v (err %v), want %q %v", got.Hash, got.State, got.Err, testHash, tc.state)
				}
			case KeepUnknown:
				if got.Err == nil || got.Hash != "" {
					t.Fatalf("unknown with hash %q and no reason", got.Hash)
				}
			}
			if tc.answers == nil && requests.Load() != 0 {
				t.Fatalf("an id the provider cannot address sent %d requests", requests.Load())
			}
		})
	}
}

func TestKeepLookupDuplicateIdentity(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		ns     ItemKind
		path   string
		format string
	}{
		{config.DebridTorBox, ObservedQueue, "/queued/getqueued", `{"success":true,"data":[{"id":7,"hash":"%s"},{"id":7,"hash":"%s"}]}`},
		{config.DebridOffcloud, ObservedTorrent, "/cloud/history", `[{"requestId":"7","status":"downloaded","originalLink":"magnet:?xt=urn:btih:%s"},{"requestId":"7","status":"downloaded","originalLink":"magnet:?xt=urn:btih:%s"}]`},
	} {
		other := strings.Repeat("cd", 20)
		for _, hashes := range []struct {
			name, first, second string
			want                KeepAnswer
		}{
			{"conflict", testHash, other, KeepUnknown},
			{"conflict reversed", other, testHash, KeepUnknown},
			{"same hash", testHash, strings.ToUpper(testHash), KeepPresent},
		} {
			t.Run(tc.kind+"/"+hashes.name, func(t *testing.T) {
				body := fmt.Sprintf(tc.format, hashes.first, hashes.second)
				s, e, _ := lookupService(t, tc.kind, map[string]lookupAnswer{
					tc.path:         {200, body},
					"/cloud/status": {200, `{"status":"downloaded","requestId":"7"}`},
				})
				got := s.LookupKeepItem(t.Context(), "id-"+tc.kind, e.accountFP(), tc.ns, "7")
				if got.Answer != hashes.want || hashes.want == KeepUnknown && (got.Hash != "" || !errors.Is(got.Err, errKeepLookupAnswer)) ||
					hashes.want == KeepPresent && (got.Hash != testHash || got.Err != nil) {
					t.Fatalf("duplicate lookup = %+v, want %v", got, hashes.want)
				}
				obs, _ := obsService(t, []string{tc.kind}, func(_ string, r *http.Request) (int, string) {
					if r.URL.Path == tc.path {
						return 200, body
					}
					return 200, ""
				})
				listing := obs.ObserveKeepAccounts(t.Context(), obsClock)[0]
				if listing.Coverage != CoveragePartial || listing.CanProveAbsence() ||
					hashes.want == KeepUnknown && len(listing.Rows) != 0 ||
					hashes.want == KeepPresent && (len(listing.Rows) != 1 || listing.Rows[0].Hash != testHash) {
					t.Fatalf("duplicate listing = %+v, lookup = %v", listing, hashes.want)
				}
			})
		}
	}
}

// A queue id is looked up in TorBox's queue, never as a torrent id. In the
// queue it is present (a transfer); missing from a queue read is not the
// provider's "no such item" answer (the entry may have become a torrent):
// unknown. Only a queue read that succeeded and does not hold the entry
// says so (IsKeepNotQueued); a failed or malformed read does not.
func TestKeepLookupTorBoxQueue(t *testing.T) {
	for _, tc := range []struct {
		name      string
		queue     lookupAnswer
		want      KeepAnswer
		notQueued bool
	}{
		{"queued", lookupAnswer{200, `{"success":true,"data":[{"id":9,"hash":"` + testHash + `","type":"torrent"}]}`}, KeepPresent, false},
		{"not queued", lookupAnswer{200, `{"success":true,"data":[{"id":8,"hash":"` + testHash + `","type":"torrent"}]}`}, KeepUnknown, true},
		{"empty queue", lookupAnswer{200, `{"success":true,"data":[]}`}, KeepUnknown, true},
		{"another type", lookupAnswer{200, `{"success":true,"data":[{"id":9,"hash":"` + testHash + `","type":"usenet"}]}`}, KeepUnknown, true},
		{"a queued torrent without an id", lookupAnswer{200, `{"success":true,"data":[{"hash":"` + testHash + `","type":"torrent"}]}`}, KeepUnknown, false},
		{"a queued torrent without an id, the entry listed too", lookupAnswer{200, `{"success":true,"data":[{"hash":"` + testHash + `","type":"torrent"},{"id":9,"hash":"` + testHash + `","type":"torrent"}]}`}, KeepPresent, false},
		{"the entry listed, then a queued torrent without an id", lookupAnswer{200, `{"success":true,"data":[{"id":9,"hash":"` + testHash + `","type":"torrent"},{"hash":"` + testHash + `","type":"torrent"}]}`}, KeepPresent, false},
		{"queued with a hash that cannot be read", lookupAnswer{200, `{"success":true,"data":[{"id":9,"hash":"zz","type":"torrent"}]}`}, KeepUnknown, false},
		{"no data", lookupAnswer{200, `{"success":true,"data":{}}`}, KeepUnknown, false},
		{"not found", lookupAnswer{404, `{"success":true,"error":"ITEM_NOT_FOUND","data":{}}`}, KeepUnknown, false},
		{"throttled", lookupAnswer{429, `{"success":false,"error":"TOO_MANY_REQUESTS"}`}, KeepUnknown, false},
		{"server error", lookupAnswer{500, `oops`}, KeepUnknown, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, e, _ := lookupService(t, config.DebridTorBox, map[string]lookupAnswer{
				"/queued/getqueued": tc.queue,
				"/torrents/mylist":  {200, `{"success":true,"data":{"id":9,"hash":"` + testHash + `","download_state":"cached","download_present":true,"download_finished":true}}`},
			})
			got := s.LookupKeepItem(t.Context(), "id-torbox", e.accountFP(), ObservedQueue, "9")
			if got.Answer != tc.want || tc.want == KeepPresent && (got.Hash != testHash || got.State != ObservedTransfer) || IsKeepNotQueued(got.Err) != tc.notQueued {
				t.Fatalf("got %+v, want %v, not queued %v", got, tc.want, tc.notQueued)
			}
		})
	}
	// The lookup reads the queue as the account reading does, with its
	// limit: a full page that holds the id is still present, and a full
	// page without it is an incomplete read, never the queue's last word
	// (never "not queued").
	full := func(extra string) lookupAnswer {
		rows := make([]string, 0, keepQueueLimit+1)
		for i := range keepQueueLimit {
			rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","type":"torrent"}`, 1000+i, i+1))
		}
		if extra != "" {
			rows = append(rows[:keepQueueLimit-1], extra)
		}
		return lookupAnswer{200, `{"success":true,"data":[` + strings.Join(rows, ",") + `]}`}
	}
	for _, tc := range []struct {
		name  string
		queue lookupAnswer
		want  KeepAnswer
	}{
		{"full page holding the id", full(`{"id":9,"hash":"` + testHash + `","type":"torrent"}`), KeepPresent},
		{"full page without the id", full(""), KeepUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var limits []string
			s, e, _ := lookupService(t, config.DebridTorBox, nil)
			e.p.(*torBox).opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				limits = append(limits, r.URL.Query().Get("limit"))
				return &http.Response{StatusCode: tc.queue.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.queue.body)), Request: r}, nil
			})}
			got := s.LookupKeepItem(t.Context(), "id-torbox", e.accountFP(), ObservedQueue, "9")
			if got.Answer != tc.want || fmt.Sprint(limits) != fmt.Sprintf("[%d]", keepQueueLimit) || IsKeepNotQueued(got.Err) ||
				tc.want == KeepUnknown && !errors.Is(got.Err, ErrListIncomplete) {
				t.Fatalf("got %+v after requests with limits %q, want %v", got, limits, tc.want)
			}
		})
	}
	// Every other kind has no queue namespace.
	s, e, requests := lookupService(t, config.DebridRealDebrid, nil)
	if got := s.LookupKeepItem(t.Context(), "id-realdebrid", e.accountFP(), ObservedQueue, "9"); got.Answer != KeepUnsupported || requests.Load() != 0 {
		t.Fatalf("a queue id on Real-Debrid: %+v after %d requests", got, requests.Load())
	}
}

// The lookup asks nothing when it cannot be about the account named: an
// account that is not configured, configured under other credentials, a
// kind with no lookup, explicit Play, or a refused account. It answers
// Unknown (Unsupported for a kind without a lookup), never Gone.
func TestKeepLookupRefusals(t *testing.T) {
	answers := map[string]lookupAnswer{"/torrents/info/7": {404, `{"error":"unknown_ressource","error_code":7}`}}
	for _, tc := range []struct {
		name string
		run  func(s *Service, e *entry) KeepLookup
		want KeepAnswer
	}{
		{"not configured", func(s *Service, e *entry) KeepLookup {
			return s.LookupKeepItem(context.Background(), "id-other", e.accountFP(), ObservedTorrent, "7")
		}, KeepUnknown},
		{"other credentials", func(s *Service, e *entry) KeepLookup {
			return s.LookupKeepItem(context.Background(), "id-realdebrid", "another", ObservedTorrent, "7")
		}, KeepUnknown},
		{"no credentials named", func(s *Service, e *entry) KeepLookup {
			return s.LookupKeepItem(context.Background(), "id-realdebrid", "", ObservedTorrent, "7")
		}, KeepUnknown},
		{"explicit play", func(s *Service, e *entry) KeepLookup {
			return s.LookupKeepItem(core.WithExplicitPlay(context.Background()), "id-realdebrid", e.accountFP(), ObservedTorrent, "7")
		}, KeepUnknown},
		{"paused account", func(s *Service, e *entry) KeepLookup {
			e.mu.Lock()
			e.until, e.state = obsTime.Add(time.Hour), "auth_failed"
			e.mu.Unlock()
			return s.LookupKeepItem(context.Background(), "id-realdebrid", e.accountFP(), ObservedTorrent, "7")
		}, KeepUnknown},
		{"no item kind", func(s *Service, e *entry) KeepLookup {
			return s.LookupKeepItem(context.Background(), "id-realdebrid", e.accountFP(), 0, "7")
		}, KeepUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, e, requests := lookupService(t, config.DebridRealDebrid, answers)
			got := tc.run(s, e)
			if got.Answer != tc.want || got.Err == nil || requests.Load() != 0 {
				t.Fatalf("got %+v after %d requests, want %v with a reason and no request", got, requests.Load(), tc.want)
			}
		})
	}
	// Debrid-Link has no by-id lookup until its answer to an unknown id is
	// measured: its ids= list can answer with the whole account.
	for _, kind := range []string{config.DebridPremiumize, config.DebridDebridge, config.DebridDebridLink} {
		t.Run(kind, func(t *testing.T) {
			s, e, requests := lookupService(t, kind, nil)
			got := s.LookupKeepItem(context.Background(), "id-"+kind, e.accountFP(), ObservedTorrent, "7")
			if got.Answer != KeepUnsupported || !errors.Is(got.Err, ErrUnsupported) || requests.Load() != 0 {
				t.Fatalf("got %+v after %d requests", got, requests.Load())
			}
		})
	}
}

// A lookup writes nothing Play reads, on every provider, present or gone:
// Play's list caches (seeded for Real-Debrid and Torrin) and its stores
// are left as they were. Play's own reads keep their behaviour: TorBox's
// detail read still reports a malformed answer as gone, and Real-Debrid's
// and Torrin's still forget a gone item.
func TestKeepLookupLeavesPlayAlone(t *testing.T) {
	answers := func(kind string, gone bool) map[string]lookupAnswer {
		if gone {
			return map[string]lookupAnswer{
				"/torrents/info/7":    {404, `{"error":"unknown_ressource","error_code":7}`},
				"/torrents/mylist":    {404, `{"success":true,"error":"ITEM_NOT_FOUND","data":{}}`},
				"/v4.1/magnet/status": {200, `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`},
				"/cloud/status":       {404, `{"error":"not found"}`},
				torrinJobsPath + "/7": {404, `{"error":"job not found"}`},
			}
		}
		return map[string]lookupAnswer{
			"/torrents/info/7":    {200, `{"id":"7","hash":"` + testHash + `","status":"downloaded"}`},
			"/torrents/mylist":    {200, `{"success":true,"data":{"id":7,"hash":"` + testHash + `","download_state":"cached","download_present":true,"download_finished":true}}`},
			"/v4.1/magnet/status": {200, `{"status":"success","data":{"magnets":{"id":7,"hash":"` + testHash + `","statusCode":4}}}`},
			"/cloud/status":       {200, `{"status":"downloaded"}`},
			"/cloud/history":      {200, `[{"requestId":"7","originalLink":"magnet:?xt=urn:btih:` + testHash + `","status":"downloaded"}]`},
			torrinJobsPath + "/7": {200, `{"id":"7","info_hash":"` + testHash + `","status":"complete"}`},
		}
	}
	for _, gone := range []bool{false, true} {
		for _, kind := range obsListingKinds {
			t.Run(fmt.Sprintf("%s/gone=%t", kind, gone), func(t *testing.T) {
				s, e, _ := lookupService(t, kind, answers(kind, gone))
				switch p := e.p.(type) {
				case *realDebrid:
					p.list.recent.byHash = map[string]string{testHash: "7"}
					p.list.full.byHash = map[string]string{testHash: "7"}
				case *torrin:
					p.list.byHash = map[string]string{testHash: "7"}
				}
				want := KeepPresent
				switch {
				case kind == config.DebridDebridLink:
					want = KeepUnsupported // no by-id lookup
				case gone && kind == config.DebridOffcloud:
					want = KeepUnknown // a generic 404 does not identify the missing item
				case gone:
					want = KeepGone
				}
				if got := s.LookupKeepItem(t.Context(), "id-"+kind, e.accountFP(), ObservedTorrent, "7"); got.Answer != want {
					t.Fatalf("got %+v, want %v", got, want)
				}
				switch p := e.p.(type) {
				case *realDebrid:
					if p.list.recent.byHash[testHash] != "7" || p.list.full.byHash[testHash] != "7" {
						t.Error("Play's list cache changed")
					}
				case *torrin:
					if p.list.byHash[testHash] != "7" {
						t.Error("Play's list cache changed")
					}
				}
				if len(s.known) != 0 || len(s.payloadMeta) != 0 || len(s.queued) != 0 || len(s.queuedByHash) != 0 {
					t.Error("Play's stores written")
				}
				if e.api != nil && e.api.learned != nil && e.api.learned.Len() != 0 {
					t.Error("learned answers written")
				}
				if !gone {
					return
				}
				ctx := keepReadContext(t.Context())
				switch p := e.p.(type) {
				case *realDebrid:
					if _, err := p.info(ctx, "7"); !errors.Is(err, ErrGone) || p.list.recent.byHash[testHash] != "" {
						t.Errorf("Play's info: %v, cache %v", err, p.list.recent.byHash)
					}
				case *torrin:
					if _, err := p.job(ctx, "7"); !errors.Is(err, ErrGone) || p.list.byHash[testHash] != "" {
						t.Errorf("Play's job: %v, cache %v", err, p.list.byHash)
					}
				}
			})
		}
	}
	// Play's TorBox detail read still calls a malformed answer gone.
	s, e, _ := lookupService(t, config.DebridTorBox, map[string]lookupAnswer{"/torrents/mylist": {200, `{"success":true,"data":"none"}`}})
	if got := s.LookupKeepItem(t.Context(), "id-torbox", e.accountFP(), ObservedTorrent, "7"); got.Answer != KeepUnknown {
		t.Fatalf("lookup %+v", got)
	}
	if _, err := e.p.(*torBox).torrent(keepReadContext(t.Context()), "7"); !errors.Is(err, ErrGone) {
		t.Fatalf("Play's TorBox read of a malformed answer: %v, want gone", err)
	}
}

func TestKeepLookupAccountConfigured(t *testing.T) {
	for kind := range keepPolicies {
		t.Run(kind, func(t *testing.T) {
			cfg := config.DebridProvider{ID: "p", Kind: kind, APIKey: testKey, Enabled: true}
			e := newEntry(cfg, 1)
			s := &Service{entries: []*entry{e}}
			fp := e.accountFP()
			// Even a provider that failed to start is still configured.
			e.err = errors.New("unavailable")
			if !s.KeepAccountConfigured("p", kind, fp) || s.KeepAccountConfigured("missing", kind, fp) ||
				s.KeepAccountConfigured("p", "changed", fp) || s.KeepAccountConfigured("p", kind, "rotated") {
				t.Fatal("wrong account identity")
			}
			cfg.Enabled = false
			s.entries = []*entry{newEntry(cfg, 1)}
			if s.KeepAccountConfigured("p", kind, fp) {
				t.Fatal("disabled account")
			}
		})
	}
}
