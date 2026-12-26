package match

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cardigann"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

const signedInHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type sessionSources struct {
	*newznab.Client
	lower bool
}

func (s sessionSources) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	rows, err := s.Client.Search(ctx, q)
	if s.lower {
		rows = append(rows, core.Release{IndexerID: "other", ID: "lower", Name: "The.Signal.1999.720p.WEB-DL.x264-GRP", Size: 1 << 30, Protocol: core.ProtocolTorrent, InfoHash: fixtureHash})
	}
	return rows, err
}

// A site whose session is missing refuses Keep by policy: Keep never signs
// in. The pass is complete without it and records "signed-out" coverage.
// With nothing else held the title waits as awaiting add and matches once
// playback has signed in. A held alternative is bound at once; that match is
// final and keeps its coverage after playback signs in (revisiting such
// titles is the upgrade step's work, not the matcher's).
// Session availability and torrent privacy are independent. The authenticated
// source offers a public torrent so that only the login policy affects rank.
func TestKeepRevisitsAfterPlayLogin(t *testing.T) {
	for _, lower := range []bool{false, true} {
		t.Run(fmt.Sprintf("lower=%t", lower), func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			st := keep.NewStore(db, nil)
			v := must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
			title := &core.Title{Key: core.MovieKey(603), Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}, Title: "The Signal", Year: 1999}
			k := must(st.Add(ctx, keep.Keep{TitleKey: title.Key, Profile: "1080p"}, keep.Reason{Reason: "owner"}))
			j := must(st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
			// Stop each walk at a second title, after the first transaction commits.
			end := must(st.Add(ctx, keep.Keep{TitleKey: core.MovieKey(604), Profile: k.Profile}, keep.Reason{Reason: "owner"}))
			must(st.AddJob(ctx, keep.Job{KeepID: end.ID, Kind: keep.JobAdd}))
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/login" {
					http.SetCookie(w, &http.Cookie{Name: "session", Value: "active", Path: "/"})
				} else if c, err := r.Cookie("session"); err != nil || c.Value != "active" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				fmt.Fprint(w, `<a class="logout">out</a>`)
				if r.URL.Path == "/search" {
					fmt.Fprintf(w, `<li><b>The.Signal.1999.1080p.BluRay.x264-GRP</b><a href="magnet:?xt=urn:btih:%s">m</a><span>4 GB</span></li>`, signedInHash)
				}
			}))
			defer site.Close()
			service := cardigann.New(cardigann.Options{HTTPClient: site.Client()})
			must(service.Install(ctx, []byte(`id: session
name: Session
type: public
links: [https://example.invalid/]
caps:
  categorymappings:
    - {id: 1, cat: Movies}
  modes:
    search: [q]
login:
  path: login
  method: post
  inputs:
    remember: 1
  test: {path: index, selector: a.logout}
search:
  paths:
    - path: search
  inputs:
    q: "{{ .Keywords }}"
  rows:
    selector: li
  fields:
    title: {selector: b}
    magnet: {selector: a, attribute: href}
    size: {selector: span}
`), "", ""))
			cfg := config.Indexer{ID: "best", Name: "Best", Kind: config.IndexerKindCardigann, Definition: "session", URL: site.URL, Enabled: true, Protocol: core.ProtocolTorrent}
			source := newznab.New(cfg, nil, newznab.Options{Backend: service.Backend})
			res := resolver.New(sessionSources{source, lower}, nil, db, config.Defaults(t.TempDir()), resolver.Options{})
			defer res.Close()
			s := Sources{RemovalStarted: noRemoval, Store: st, Vault: v, Search: res.SearchForKeep, Inventories: func(context.Context) []debrid.KeepInventory {
				return []debrid.KeepInventory{{ProviderID: "one", CredentialFP: "cred", Fingerprint: "fp", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "lower"}}, signedInHash: {{ID: "best"}}}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
					return []debrid.KeepFile{file("The.Signal.1999.mkv")}, nil
				}}}
			}}
			run := func() keep.Job {
				walk, stop := context.WithCancel(ctx)
				defer stop()
				s.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
					if key != title.Key {
						stop()
						return nil, context.Canceled
					}
					return title, nil
				}
				c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
				runner.Runner{Store: st, Cluster: c, NewPass: s.LeaderPass}.Run(walk)
				return must(st.Job(ctx, j.ID))
			}
			first := run()
			if first.Coverage != core.KeepCoverageSignedOut {
				t.Fatalf("signed-out coverage: %+v", first)
			}
			if lower && (first.Status != keep.JobDone || first.Reason != "") || !lower && first.Reason != keep.ReasonAwaitingAdd {
				t.Fatalf("signed-out verdict: %+v", first)
			}
			play := core.WithIndexerPurpose(core.WithExplicitPlay(ctx), core.IndexerPurposePlayback)
			rows, err := source.Search(play, core.SearchRequest{Type: title.Type, Title: title.Title, Year: title.Year, IDs: title.IDs})
			if err != nil || len(rows) != 1 || rows[0].TorrentInfoHash() != signedInHash {
				t.Fatalf("Play sign-in: rows=%d err=%v", len(rows), err)
			}
			// Verify the newly visible release really outranks the alternative.
			ranked, err := s.Search(ctx, title, k.Profile)
			if err != nil || len(ranked) == 0 || ranked[0].TorrentInfoHash() != signedInHash {
				t.Fatalf("rank after login: rows=%v err=%v", ranked, err)
			}
			if first.Status == keep.JobParked {
				// Move only the due time, without changing the verdict or creating work.
				first.WaitUntil, first.RetryAt = time.Time{}, time.Time{}
				first = must(st.UpdateJob(ctx, first))
			}
			second := run()
			b := must(st.Bindings(ctx, k.ID))[0]
			if second.Status != keep.JobDone || b.HoldID == 0 {
				t.Fatalf("second pass: %+v", second)
			}
			h := must(st.Hold(ctx, b.HoldID))
			if lower {
				// The completed match is not reopened.
				if second.Revision != first.Revision || second.Coverage != core.KeepCoverageSignedOut || h.ContentKey != fixtureHash {
					t.Fatalf("reopened: first=%+v second=%+v bound=%s", first, second, h.ContentKey)
				}
				return
			}
			if h.ContentKey != signedInHash || second.Coverage != "" {
				t.Fatalf("after Play sign-in: second=%+v bound=%s want best", second, h.ContentKey)
			}
		})
	}
}
