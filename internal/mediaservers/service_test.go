package mediaservers

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type fakeCatalog struct{}

func (fakeCatalog) KeysByProviderID(_ context.Context, provider, id string, _ []core.MediaType) ([]core.RatingKey, error) {
	switch provider + ":" + id {
	case "tmdb:10":
		return []core.RatingKey{core.MovieKey(10)}, nil
	case "tvdb:20":
		return []core.RatingKey{core.ShowKey(20)}, nil
	default:
		return nil, nil
	}
}
func (fakeCatalog) EpisodeKeys(_ context.Context, show core.RatingKey) (map[[2]int]core.RatingKey, error) {
	return map[[2]int]core.RatingKey{{1, 1}: core.EpisodeKey(show.TMDB(), 1, 1)}, nil
}
func (fakeCatalog) StepAsideEpisodeVersions(context.Context, []core.RatingKey) (map[core.RatingKey]uint64, error) {
	return nil, nil
}
func (fakeCatalog) StepAsideAiredEpisodes(context.Context, []core.RatingKey) (map[core.RatingKey]core.StepAsideSchedule, error) {
	return map[core.RatingKey]core.StepAsideSchedule{core.ShowKey(20): {Aired: core.StepAsideAired{core.EpisodeKey(20, 1, 1): {Season: 1, Episode: 1}, core.EpisodeKey(20, 1, 2): {Season: 1, Episode: 2}}}}, nil
}

type fakeTransport func(*http.Request) (int, string)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := f(r)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
}

func testService(t *testing.T, server fakeTransport) *Service {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := New(db, cfg, fakeCatalog{}, slog.Default())
	s.client.Transport = server
	return s
}

func TestMediaBrowserSync(t *testing.T) {
	for _, tc := range []struct {
		protocol                     core.Protocol
		token, authorization, legacy string
	}{
		{"jellyfin", `secret"with\escapes`, `MediaBrowser Token="secret\"with\\escapes"`, ""},
		{"emby", "secret", "", "secret"},
	} {
		protocol := tc.protocol
		t.Run(string(protocol), func(t *testing.T) {
			var empty, fail bool
			s := testService(t, func(r *http.Request) (int, string) {
				if r.Header.Get("Authorization") != tc.authorization || r.Header.Get("X-Emby-Token") != tc.legacy ||
					r.URL.Query().Get("Fields") != "ProviderIds" {
					return 401, ""
				}
				if protocol == "emby" && r.URL.Path == "/Items" {
					return 404, ""
				}
				if fail {
					return 503, ""
				}
				if empty {
					return 200, `{"Items":[],"TotalRecordCount":0}`
				}
				item := map[string]string{
					"0": `{"Id":"1","Type":"Movie","ProviderIds":{"Tmdb":"10"}}`,
					"1": `{"Id":"2","Type":"Series","ProviderIds":{"Tvdb":"20"}}`,
					"2": `{"Id":"3","Type":"Episode","SeriesId":"2","ParentIndexNumber":1,"IndexNumber":1}`,
				}[r.URL.Query().Get("StartIndex")]
				return 200, fmt.Sprintf(`{"Items":[%s],"TotalRecordCount":3}`, item)
			})
			ctx := t.Context()
			v, err := s.Save(ctx, 0, Settings{Protocol: protocol, URL: "https://test.invalid", Token: tc.token})
			if err != nil {
				t.Fatal(err)
			}
			var stored string
			if err := s.db.QueryRow("SELECT secret FROM media_servers WHERE id=?", v.ID).Scan(&stored); err != nil || !config.IsSealed(stored) {
				t.Fatalf("credential seal: %v", err)
			}
			if _, err = s.SetStepAside(ctx, v.ID, true); err != nil {
				t.Fatal(err)
			}
			if err = s.sync(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
			h := s.Held(protocol)
			if len(h.Movies) != 1 || len(h.Episodes) != 1 || len(s.Held("silo").Movies) != 0 {
				t.Fatalf("unexpected held snapshot: %+v", h)
			}
			index, err := s.compileIndex(ctx, *s.held.Load(), make(map[core.Protocol]*core.StepAsideTVIndex))
			if err != nil || len(index[protocol]) != 1 {
				t.Fatalf("partial show must remain visible: %v, %v", index, err)
			}
			if err := s.updateIndex(ctx, nil, index); err != nil {
				t.Fatal(err)
			}
			fail = true
			if err = s.sync(ctx, v.ID); err == nil || s.Held(protocol).Rev != h.Rev {
				t.Fatal("failed scan changed held titles")
			}
			fail, empty = false, true
			if err = s.sync(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
			if len(s.Held(protocol).Movies) != 0 || len(s.Held(protocol).Episodes) != 0 {
				t.Fatal("removed server items still held")
			}
			next, err := s.compileIndex(ctx, *s.held.Load(), make(map[core.Protocol]*core.StepAsideTVIndex))
			if err != nil {
				t.Fatal(err)
			}
			if err := s.updateIndex(ctx, index, next); err != nil {
				t.Fatal(err)
			}
			var hidden int
			if err := s.db.QueryRow("SELECT COUNT(*) FROM media_server_hidden WHERE protocol=?", protocol).Scan(&hidden); err != nil || hidden != 0 {
				t.Fatalf("removed server items still indexed: %d (%v)", hidden, err)
			}
		})
	}
}

func TestSiloSync(t *testing.T) {
	for _, tc := range []struct {
		name, username, token, profiles, profileID string
	}{
		{"primary", "owner", "password", `{"items":[{"id":"child"},{"id":"owner","is_primary":true}]}`, "owner"},
		{"default", "", "temporary", `{"items":[{"id":"owner","is_primary":true},{"id":42,"is_default":true}]}`, "42"},
		{"first", "", "temporary", `{"items":[{"id":"first"},{"id":"second"}]}`, "first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testService(t, func(r *http.Request) (int, string) {
				if r.URL.Path == "/api/v2/auth/login" {
					if r.Header.Get("X-Silo-Device-Id") == "" {
						return 400, ""
					}
					return 200, `{"access_token":"temporary"}`
				}
				if r.Header.Get("Authorization") != "Bearer temporary" {
					return 401, ""
				}
				if strings.HasPrefix(r.URL.Path, "/api/v2/catalog") && r.Header.Get("X-Profile-Id") != tc.profileID {
					return 422, `{"detail":"The X-Profile-Id header is required."}`
				}
				switch r.URL.Path {
				case "/api/v2/profiles":
					return 200, tc.profiles
				case "/api/v2/auth/logout":
					return 204, ""
				case "/api/v2/catalog/items/series":
					return 200, `{"content_id":"series","tvdb_id":"20"}`
				case "/api/v2/catalog":
					switch r.URL.Query().Get("type") {
					case "movie":
						return 200, `{"items":[{"content_id":"movie","type":"movie","tmdb_id":10}]}`
					case "series":
						return 200, `{"items":[{"content_id":"series","type":"series","tmdb_id":null}]}`
					case "episode":
						return 200, `{"items":[{"content_id":"episode","type":"episode","series_id":"series","season_number":1,"episode_number":1}]}`
					}
				}
				return 404, ""
			})
			ctx := t.Context()
			v, err := s.Save(ctx, 0, Settings{Protocol: "silo", URL: "https://test.invalid", Username: tc.username, Token: tc.token})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.SetStepAside(ctx, v.ID, true); err != nil {
				t.Fatal(err)
			}
			if err = s.sync(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
			if held := s.Held("silo"); len(held.Movies) != 1 || len(held.Episodes) != 1 {
				t.Fatalf("unexpected held snapshot: %+v", held)
			}
		})
	}
}
