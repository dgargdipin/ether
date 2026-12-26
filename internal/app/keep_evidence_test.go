package app

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Except for shared release-title aliases, only the second column is proof. A synchronous verifier may close the
// gap immediately, so take the source offline for the second read.
func TestKeepStoredEvidence(t *testing.T) {
	for _, row := range []string{"anime key", "SeaDex payload", "title ID", "TVmaze", "map index", "release-title alias"} {
		for _, writer := range []string{"Play", "Keep complete", "Keep incomplete", "restart", "different question"} {
			t.Run(row+"/"+writer, func(t *testing.T) {
				want := writer == "Keep complete"
				first := core.WithKeptBackground(t.Context())
				if writer == "Play" {
					first = core.WithExplicitPlay(t.Context())
				}
				complete := writer != "Keep incomplete"
				other := writer == "different question"
				restart := writer == "restart"
				keep := core.WithKeptBackground(t.Context())
				var proven bool
				switch row {
				case "release-title alias":
					// Shared with Play, not independently confirmed. The durable
					// format has no writer marker. Failed lookups leave no row.
					want = complete && !other
					db := store.OpenTest(t)
					cfg := config.Defaults(t.TempDir())
					now := time.Unix(1800000000, 0)
					name := "Los Simpsons S07E03 HDTV Castellano"
					rel := core.Release{ID: "alias", Name: name, Info: releaseparse.Parse(name), Size: 1500 << 20}
					if complete {
						_, err := db.ExecContext(first, `INSERT INTO resolver_release_titles(media_type,language,normalized_title,tmdb_id,imdb_id,tvdb_id,updated_at,expires_at) VALUES (?,?,?,456,'',0,?,?)`, core.TypeShow, cfg.Catalog.Language, releaseparse.NormalizeTitle(rel.Info.Title), now.Unix(), now.Add(24*time.Hour).Unix())
						if err != nil {
							t.Fatal(err)
						}
					}
					fresh := func() *resolver.Service {
						return resolver.New(nil, nil, db, cfg, resolver.Options{Now: func() time.Time { return now }, SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }})
					}
					s := fresh()
					if restart {
						s.Close()
						s = fresh()
					}
					defer s.Close()
					title := &core.Title{Key: core.EpisodeKey(456, 7, 3), Type: core.TypeEpisode, ShowTitle: "Los Simpson", ShowOriginalTitle: "The Simpsons", ShowYear: 1989, ShowIDs: core.IDs{TMDB: 456}, Season: 7, Episode: 3, Title: "Episodio", Language: "en"}
					if other {
						title.ShowIDs.TMDB++
					}
					for _, ctx := range []context.Context{keep, core.WithExplicitPlay(t.Context())} {
						ctx, cov := core.WithSearchCoverage(ctx)
						_, reason, err := s.FeedCandidate(ctx, title, rel)
						if err != nil || cov.MissingEvidence() || (reason == "") != want {
							t.Fatalf("reason %q, gap %t, error %v", reason, cov.MissingEvidence(), err)
						}
						proven = reason == ""
					}
				case "title ID":
					opts := resolver.Options{VerifyTitleIDs: func(context.Context, core.MediaType, core.IDs, core.IDs) (resolver.TitleIDVerdict, error) {
						if !complete {
							return resolver.TitleIDConflict, core.ErrSourceUnavailable
						}
						return resolver.TitleIDVerified, nil
					}}
					fresh := func() *resolver.Service { return resolver.New(nil, nil, nil, config.Defaults(t.TempDir()), opts) }
					s := fresh()
					title := &core.Title{Type: core.TypeMovie, Key: core.MovieKey(1), IDs: core.IDs{TMDB: 1}, Title: "Signal", Year: 2020}
					name := "Signal.2020.1080p.WEB-DL.H264-GRP"
					r := core.Release{ID: "movie", Name: name, Info: releaseparse.Parse(name), TitleIDs: core.IDs{TMDB: 2}}
					check := func(ctx context.Context) bool {
						ctx, cov := core.WithSearchCoverage(ctx)
						if _, _, err := s.FeedCandidate(ctx, title, r); err != nil {
							t.Fatal(err)
						}
						return !cov.MissingEvidence()
					}
					if check(first) != complete {
						t.Fatal("unexpected first verification")
					}
					complete = false
					if restart {
						s.Close()
						s = fresh()
					}
					defer s.Close()
					if other {
						r.TitleIDs.TMDB++
					}
					proven = check(keep)
				case "TVmaze":
					client := &http.Client{Transport: keepTransport(func(r *http.Request) (*http.Response, error) {
						body := raisingDionTVmaze
						switch r.URL.Path {
						case "/tv/93392":
							body = `{"id":93392,"external_ids":{"imdb_id":"tt7826108","tvdb_id":473968}}`
						case "/find/335985", "/find/335986":
							body = "{}"
						default:
							if !complete {
								return nil, core.ErrSourceUnavailable
							}
						}
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
					})}
					old := tvmazeHTTP
					tvmazeHTTP = client
					defer func() { tvmazeHTTP = old }()
					a := &App{tmdb: tmdb.New("fixture", quietLog(), tmdb.WithBaseURL("https://fixture.invalid"), tmdb.WithTestTransport(client.Transport))}
					defer a.tmdb.Close()
					verify := func(ctx context.Context, id int64) bool {
						got, err := a.verifyTitleIDsWithTVmaze(ctx, core.TypeShow, core.IDs{TVDB: id}, core.IDs{TVDB: 473968, TMDB: 93392, IMDB: "tt7826108"}, "https://fixture.invalid")
						return err == nil && got == resolver.TitleIDVerified
					}
					if verify(first, 335985) != complete {
						t.Fatal("unexpected first alias")
					}
					if restart {
						a = &App{tmdb: a.tmdb}
					}
					complete = false
					id := int64(335985)
					if other {
						id++
					}
					proven = verify(keep, id)
				case "map index":
					now := time.Unix(1800000000, 0)
					opts := animemap.Options{URL: "https://fixture.invalid/map", CacheDir: t.TempDir(), Now: func() time.Time { return now }, TTL: time.Hour, Client: &http.Client{Transport: keepTransport(func(*http.Request) (*http.Response, error) {
						if !complete {
							return nil, core.ErrSourceUnavailable
						}
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[{"type":"TV","anilist_id":1,"anidb_id":23,"themoviedb_id":{"tv":30991},"season":{"tmdb":1}}]`))}, nil
					})}}
					m := animemap.New(opts)
					req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{TMDB: 30991}, Season: 1, Episode: 1, Anime: true}
					if _, _, ok, err := m.Lookup(first, req, animemap.AniList); ok != complete || (err != nil) == complete {
						t.Fatal(ok, err)
					}
					if restart {
						m = animemap.New(opts)
						m.WarmTitleCache()
					}
					if other {
						now = now.Add(time.Hour)
					} // A new snapshot is due.
					_, gen := m.EntriesMemory(req)
					proven = gen != 0
				default:
					var db *sql.DB
					if writer == "Play" || restart {
						db = store.OpenTest(t)
						if store.DialectOf(db) == store.Postgres {
							// A driver timer created under virtual time must also close there.
							db.SetMaxIdleConns(0)
						}
					}
					dir := t.TempDir()
					synctest.Test(t, func(t *testing.T) {
						keep := core.WithKeptBackground(t.Context())

						opts := resolver.Options{AnimeIDs: matrixMapping{row == "SeaDex payload", complete, new(atomic.Bool)}, SeaDexClient: &http.Client{Transport: keepTransport(func(*http.Request) (*http.Response, error) {
							if !complete {
								return nil, core.ErrSourceUnavailable
							}
							return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"items":[]}`))}, nil
						})}}
						fresh := func() *resolver.Service { return resolver.New(nil, nil, db, config.Defaults(dir), opts) }
						s := fresh()
						title := &core.Title{Type: core.TypeMovie, Key: core.MovieKey(1), IDs: core.IDs{TMDB: 1}, Title: "Signal", Year: 2020, Keywords: []string{"anime"}}
						name := "Signal.2020.1080p.WEB-DL.H264-GRP"
						r := core.Release{ID: "movie", Name: name, Info: releaseparse.Parse(name)}
						check := func(ctx context.Context) bool {
							ctx, cov := core.WithSearchCoverage(ctx)
							if err := s.CheckReleaseChoice(ctx, core.ResolveRequest{Title: title}, r, core.MediaInfo{}); err != nil && !errors.Is(err, core.ErrVersionUnavailable) {
								t.Fatal(err)
							}
							synctest.Wait()
							return !cov.MissingEvidence()
						}
						if writer == "Play" {
							// Seed the ordinary durable representation. Neither row records provenance.
							if _, err := db.ExecContext(t.Context(), "INSERT INTO resolver_seadex_keys(lookup_key,anilist_id,updated_at) VALUES (?,?,?)", "m:1:", 1, time.Now().Unix()); err != nil {
								t.Fatal(err)
							}
							if _, err := db.ExecContext(t.Context(), "INSERT INTO resolver_seadex(anilist_id,payload,fetched_at,expires_at) VALUES (?,?,?,?)", 1, "{}", time.Now().Unix(), time.Now().Add(time.Hour).Unix()); err != nil {
								t.Fatal(err)
							}
						} else if check(keep) {
							t.Fatal("cold input treated as proof")
						}
						if restart {
							s.Close()
							s = fresh()
						}
						defer s.Close()
						if other {
							title.IDs.TMDB++
						}
						proven = check(keep)
					})
				}
				if proven != want {
					t.Fatalf("confirmed=%t, want %t", proven, want)
				}
			})
		}
	}
}

// matrixMapping acts like the real map: a complete map gets a Keep
// generation only once a Keep lookup has checked it.
type matrixMapping struct {
	mapped, complete bool
	checked          *atomic.Bool
}

func (m matrixMapping) LookupWithGeneration(ctx context.Context, r core.SearchRequest, db string) (int64, int, uint64, bool, error) {
	id, ep, ok, err := m.Lookup(ctx, r, db)
	if err == nil && core.KeepWork(ctx) {
		m.checked.Store(true)
	}
	return id, ep, m.KeepGeneration(), ok, err
}

func (m matrixMapping) KeepGeneration() uint64 {
	if m.checked.Load() {
		return 1
	}
	return 0
}

func (m matrixMapping) Lookup(_ context.Context, r core.SearchRequest, _ string) (int64, int, bool, error) {
	if !m.complete {
		return 0, 0, false, core.ErrSourceUnavailable
	}
	if m.mapped {
		return r.IDs.TMDB, 0, true, nil
	}
	return 0, 0, false, nil
}
func (matrixMapping) LookupCached(core.SearchRequest, string) (int64, int, bool) { return 0, 0, false }
