package simkl

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

type pollTransport func(*http.Request) (*http.Response, error)

func (f pollTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAutomaticImport(t *testing.T) {
	db := store.OpenTest(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		localAt := time.Now().Add(650 * time.Millisecond)
		st := state.New(db, state.Options{Now: func() time.Time { return localAt }})
		defer func() { _ = st.Close(ctx) }()
		st.Subscribe(func(ev state.Event) {
			if err := Enqueue(ctx, db, ev); err != nil {
				t.Error(err)
			}
		})
		tokens := TokenStore{DB: db, Sealer: testSealer{}}
		var paths []string
		activity := localAt.Add(time.Minute).Format(time.RFC3339)
		status := http.StatusOK
		transport := pollTransport(func(r *http.Request) (*http.Response, error) {
			path := r.URL.Path
			paths = append(paths, path)
			body := ""
			code := http.StatusOK
			switch path {
			case "/sync/history":
				body = `{"not_found":{}}`
			case "/sync/activities":
				body, code = `{"all":"`+activity+`"}`, status
			case "/sync/all-items/movies":
				body = `{"movies":[{"movie":{"ids":{"tmdb":"12"}},"last_watched_at":"` + localAt.Format(time.RFC3339) + `"},{"movie":{"ids":{"tmdb":"34"}},"last_watched_at":"` + activity + `"}]}`
			case "/sync/all-items/shows":
				body = `{"shows":[]}`
			default:
				code, body = http.StatusBadRequest, `{"error":"invalid_grant"}`
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		s := Service{Auth: AuthClient{ClientID: "id", HTTP: &http.Client{Transport: transport}}, Tokens: tokens, State: st}
		poll := func() { pollImports(ctx, s, func() bool { return true }, slog.New(slog.DiscardHandler), time.Now()) }
		poll()
		if len(paths) != 0 {
			t.Fatalf("requests without a grant: %v", paths)
		}
		if err := tokens.Save(ctx, 1, Token{ClientID: "id", AccessToken: "a", RefreshToken: "r", ExpiresIn: 7 * 24 * 3600, Scope: "media:read media:write"}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := st.Scrobble(ctx, 1, core.MovieKey(12)); err != nil {
			t.Fatal(err)
		}
		if err := st.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.FlushOne(ctx, 1); err != nil {
			t.Fatal(err)
		}
		poll()
		poll()
		if want := []string{"/sync/history", "/sync/activities", "/sync/all-items/movies", "/sync/all-items/shows"}; !slices.Equal(paths, want) {
			t.Fatalf("first import and immediate repeat: %v", paths)
		}
		history, err := st.History(ctx, 1, time.Time{}, 10)
		if err != nil || len(history) != 2 {
			t.Fatalf("history (one local watch and one remote watch): %+v, %v", history, err)
		}
		var echo, imported, queued int
		err = db.QueryRow(`SELECT (SELECT COUNT(*) FROM state_history WHERE rating_key=? AND imported=1), (SELECT COUNT(*) FROM state_history WHERE rating_key=? AND imported=1), (SELECT COUNT(*) FROM simkl_outbox)`, core.MovieKey(12), core.MovieKey(34)).Scan(&echo, &imported, &queued)
		if err != nil || echo != 0 || imported != 1 || queued != 0 {
			t.Fatalf("echo=%d imported=%d queued=%d err=%v", echo, imported, queued, err)
		}
		// A fresh service pass sees the saved cursor and skips the history GETs.
		time.Sleep(importInterval)
		paths = nil
		poll()
		if !slices.Equal(paths, []string{"/sync/activities"}) {
			t.Fatalf("unchanged activities: %v", paths)
		}
		time.Sleep(importInterval)
		status = http.StatusServiceUnavailable
		poll()
		time.Sleep(importInterval)
		poll()
		if len(paths) != 2 {
			t.Fatalf("retried during server backoff: %v", paths)
		}
		time.Sleep(importInterval)
		status = http.StatusUnauthorized
		poll()
		if len(paths) != 4 || paths[2] != "/sync/activities" || paths[3] != "/oauth2/token" {
			t.Fatalf("did not verify revoked grant: %v", paths)
		}
		time.Sleep(3 * importInterval)
		poll()
		var warning string
		if err := db.QueryRow(`SELECT last_warning FROM simkl_tokens WHERE user_id=1`).Scan(&warning); err != nil || warning != "auth_revoked" || len(paths) != 4 {
			t.Fatalf("revocation warning=%q requests=%v err=%v", warning, paths, err)
		}
	})
}
