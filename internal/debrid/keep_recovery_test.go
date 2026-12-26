package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeepUnsettled(t *testing.T) {
	for _, failure := range []error{errListUnsettled, errRDListBudget} {
		for _, path := range []string{"find", "since", "other"} {
			t.Run(path+"/"+failure.Error(), func(t *testing.T) {
				now := time.Now()
				clock := func() time.Time { return now }
				var c rdLists
				recent := func(context.Context) (rdList, error) { return rdList{byHash: map[string]string{}, more: true}, nil }
				full := func(ctx context.Context) (rdList, error) {
					if core.KeepWork(ctx) {
						return rdList{}, failure
					}
					return rdList{byHash: map[string]string{testHash: "winner"}}, nil
				}
				lookup := func(ctx context.Context) (string, error) {
					switch path {
					case "find":
						return c.find(ctx, clock, testHash, recent, full)
					case "since":
						return c.findSince(ctx, clock, testHash, now, full)
					default:
						id, _, err := c.findOther(ctx, clock, testHash, "old", recent, full)
						return id, err
					}
				}
				if _, err := lookup(keepAdmitted(t.Context())); !errors.Is(err, failure) {
					t.Fatal(err)
				}
				if id, err := lookup(t.Context()); err != nil || id != "winner" {
					t.Fatal("inherited Keep list failure", id, err)
				}
			})
		}
	}
}

func TestKeepAbandonedAdmission(t *testing.T) {
	db := store.OpenTest(t)
	for _, persist := range []bool{false, true} {
		p := newRealDebrid(testKey, fastOpts("http://127.0.0.1:1"))
		p.pace.configureRDAdds(time.Hour, nil)
		if persist {
			p.pace.answers = &answerStore{db: db}
		}
		ctx := context.WithValue(keepAdmittedOn(t.Context(), p.pace, "rd", testHash), keepGuardKey{}, &keepGuard{db: db, provider: "rd", hash: testHash, token: "keep/lost"})
		if err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/torrents/addMagnet", hash: testHash}, nil); !errors.Is(err, core.ErrBudgetExhausted) {
			t.Fatal(err)
		}
		state := p.pace.rdAdds
		if persist {
			var err error
			state, err = readRDAddState(t.Context(), db, p.pace.identity)
			if err != nil {
				t.Fatal(err)
			}
		}
		if len(state.Admissions)+len(state.KeepAdmissions) != 0 {
			t.Errorf("persisted=%t abandoned slot: %v", persist, state.Admissions)
		}
	}
}

func TestKeepPlaySpacing(t *testing.T) {
	for _, persist := range []bool{false, true} {
		p := &accountPacer{kind: "realdebrid", identity: "rd", addSpacing: time.Hour}
		if persist {
			p.answers = &answerStore{db: store.OpenTest(t)}
		}
		_, release, err := p.reserve(keepAdmitted(t.Context()), true)
		if err != nil {
			t.Fatal(err)
		}
		release()
		play := core.WithDebridPlaybackDeadline(t.Context(), time.Now())
		_, release, err = p.reserve(play, true)
		if err != nil {
			t.Errorf("persisted=%t ordinary Play spaced behind Keep: %v", persist, err)
			continue
		}
		release()
		if _, _, err = p.reserve(play, true); !errors.Is(err, core.ErrDebridAddPaced) {
			t.Error("lost ordinary spacing", err)
		}
		for range rdAddsPerMinute - 2 {
			_, release, err = p.reserve(core.WithExplicitPlay(play), true)
			if err != nil {
				t.Fatal(err)
			}
			release()
		}
		if _, _, err = p.reserve(core.WithExplicitPlay(play), true); !errors.Is(err, core.ErrDebridAddPaced) {
			t.Error("Keep no longer counted against minute cap", err)
		}
	}
}

// An older sender can be gone before Play ever starts. Retry must still
// consult the account, even on providers without a reusable item ID.
func TestKeepReleasedSend(t *testing.T) {
	p := &accountPacer{kind: "torbox"}
	hash := testHash
	ctx, owner, err := p.lockHash(keepAdmittedOn(t.Context(), p, "tb", hash), hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := guardDispatch(ctx); err != nil {
		t.Fatal(err)
	}
	owner.release()
	for range 2 {
		_, err := p.acquireRemembered(t.Context(), AcquireRequest{InfoHash: hash}, time.Now, func(ctx context.Context, r AcquireRequest) (*Acquired, error) {
			t.Error("entered provider without confirming earlier send")
			return nil, ErrTransient
		})
		if !errors.Is(err, core.ErrSourceUnavailable) || errors.Is(err, core.ErrPreparing) {
			t.Error(err)
		}
	}
}

func TestKeepTorBoxTakeover(t *testing.T) {
	f := &fakeTorBox{cached: true}
	base := f.handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("unexpected mutation", r.URL.Path)
			http.Error(w, "duplicate", http.StatusConflict)
			return
		}
		if r.URL.Path == "/torrents/mylist" && r.URL.Query().Get("id") == "" {
			fmt.Fprintf(w, `{"success":true,"data":[{"id":77,"hash":"%s"}]}`, testHash)
			return
		}
		base.ServeHTTP(w, r)
	}))
	defer srv.Close()
	p := newTorBox(testKey, fastOpts(srv.URL))
	ctx, owner, err := p.api.lockHash(keepAdmittedOn(t.Context(), p.api, "tb", testHash), testHash)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.release()
	if err := guardDispatch(ctx); err != nil {
		t.Fatal(err)
	}
	req := acquireReq(true)
	req.provider = p
	got, err := p.api.acquireRemembered(core.WithExplicitPlay(t.Context()), req, time.Now, p.Acquire)
	if err != nil || got == nil || got.Added || got.TorrentID != "77" {
		t.Fatal("did not recover pending item", got, err)
	}
}
