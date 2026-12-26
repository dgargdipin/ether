package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// The receipt names no provider link: AllDebrid identifies a file by its
// link, absolute or relative; the receipt names the returned file by its
// path, and leaves out a path that is the link itself.
func TestKeepReceiptNamesNoLink(t *testing.T) {
	for _, c := range []struct{ name, link, want string }{
		{"Film.mkv", "https://alldebrid.com/f/film", "Film.mkv"},
		{"Film.mkv", "/download/token", "Film.mkv"},
		{"Film.mkv", "download/token", "Film.mkv"},
		{"download/token.mkv", "/download/token.mkv", ""},
	} {
		t.Run(c.link, func(t *testing.T) {
			f := newLifecycle(t, "alldebrid", "ready")
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/v4/magnet/files" {
					return false
				}
				fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":"77","files":[{"n":%q,"s":2000000000,"l":%q}]}]}}`, c.name, c.link)
				return true
			})
			s := keepAll(f.service(nil, nil))
			r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			if r.Chosen != (KeepReceiptFile{c.want, 2000000000}) || r.ItemID != "77" || r.Outcome != KeepReady || err != nil {
				t.Fatalf("receipt %+v, %v", r, err)
			}
		})
	}
}

// An AllDebrid upload answer that names no magnet id is followed by the
// adapter as before, to its success; the receipt names no item and the
// outcome is open.
func TestKeepReceiptNoItemID(t *testing.T) {
	f := newLifecycle(t, "alldebrid", "ready")
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v4/magnet/upload" {
			return false
		}
		f.adds.Add(1)
		fmt.Fprint(w, `{"status":"success","data":{"magnets":[{"ready":true}]}}`)
		return true
	})
	s := keepAll(f.service(nil, nil))
	r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if !r.Sent || r.Outcome != KeepUncertain || r.ItemID != "" || err != nil {
		t.Fatalf("an answer without an id: receipt %+v, %v", r, err)
	}
}

// An item already on the account that the adapter follows as pending, with
// no add, is named by the id the adapter followed.
func TestKeepReceiptReusedPending(t *testing.T) {
	for _, row := range []parityRow{
		{kind: "alldebrid", download: true, files: []string{"Film.mkv"}, states: []string{"4", "1"}},
		{kind: "torbox", download: true, files: []string{"Film.mkv"}, states: []string{"cached:1:1", "downloading:0:0"}},
	} {
		t.Run(row.kind, func(t *testing.T) {
			var last KeepReceipt
			runParity(t, row, false, func(ctx context.Context, s *Service, id string, req KeepAdd) error {
				r, err := s.AcquireForKeep(ctx, id, keepAuthorized(req))
				last = r
				return err
			})
			if last.Sent || last.Outcome != KeepPending || last.ItemID != "77" || last.ItemKind != itemTorrent {
				t.Fatalf("the followed item: receipt %+v", last)
			}
		})
	}
}

// A Real-Debrid item found listed (not created by the add) is not
// selected: the selection is refused before it leaves, nothing is added,
// and the receipt names no item and none of its files.
func TestKeepReceiptListedItemNotSelected(t *testing.T) {
	var last KeepReceipt
	var lastErr error
	runParity(t, parityRow{kind: "realdebrid", download: true, files: []string{"Film.mkv"}, states: []string{"waiting_files_selection", "downloading"}, special: "regone"}, false,
		func(ctx context.Context, s *Service, id string, req KeepAdd) error {
			last, lastErr = s.AcquireForKeep(ctx, id, keepAuthorized(req))
			return lastErr
		})
	if last.Sent || last.Outcome != KeepUnsent || last.ItemID != "" || last.Chosen != (KeepReceiptFile{}) ||
		!errors.Is(lastErr, ErrKeepDenied) || !errors.Is(lastErr, errKeepSelectOwner) {
		t.Fatalf("listed item: receipt %+v, %v", last, lastErr)
	}
}

// tbItem answers TorBox's read of item 77 with the given id and state.
func tbItem(f *lifecycleAccount, id, state string, present, finished bool, files string) string {
	return fmt.Sprintf(`{"id":%s,"hash":"%s","created_at":"%s","download_state":"%s","download_present":%t,"download_finished":%t,"files":%s}`,
		id, f.cur(), f.clock.now().UTC().Format(time.RFC3339), state, present, finished, files)
}

// Keep's inventory names each account's credential fingerprint, as a Keep
// add's receipt does.
func TestKeepInventoryCredential(t *testing.T) {
	f := newLifecycle(t, "realdebrid", "ready")
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/user" {
			return false
		}
		fmt.Fprint(w, `{"id":1,"username":"fixture","type":"premium","premium":100,"expiration":"2030-01-01T00:00:00.000Z"}`)
		return true
	})
	s := keepAll(f.service(nil, nil))
	invs := s.KeepInventories(t.Context())
	if len(invs) != 1 || invs[0].CredentialFP == "" || invs[0].CredentialFP != s.active()[0].accountFP() {
		t.Fatalf("inventories %+v", invs)
	}
	r, _ := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if r.CredentialFP != invs[0].CredentialFP {
		t.Fatalf("receipt %q, inventory %q", r.CredentialFP, invs[0].CredentialFP)
	}
}
