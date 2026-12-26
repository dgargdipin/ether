package perfharness

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestInfuseJellyfinVirtualFoldersReplay(t *testing.T) {
	const path = "/Library/VirtualFolders"
	owner := Viewer{ID: 1, Username: "owner", Owner: true}
	viewer := Viewer{ID: 2, Username: "viewer"}
	client := OnlySteps([]Client{infuseJellyfin()}, []string{path})
	for _, tc := range []struct {
		name   string
		phase  string
		caller Viewer
		status int
		want   int
	}{
		{"owner reads folders", "cold", owner, http.StatusOK, http.StatusOK},
		{"owner denial fails", "warm", owner, http.StatusForbidden, http.StatusOK},
		{"viewer is denied", "first", viewer, http.StatusForbidden, http.StatusForbidden},
		{"unexpected viewer access fails", "first", viewer, http.StatusOK, http.StatusForbidden},
		{"viewer authentication error fails", "first", viewer, http.StatusUnauthorized, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, token := tc.caller.Username+"-id", tc.caller.Username+"-token"
			runner := NewRunner(8096, true, []Viewer{owner, viewer})
			defer runner.Close()
			runner.http.Transport = infuseReplayTransport(func(req *http.Request) (*http.Response, error) {
				status, body := tc.status, ""
				switch req.URL.Path {
				case "/jellyfin/Users/AuthenticateByName":
					var credentials struct{ Username, Pw string }
					if req.Method != http.MethodPost || json.NewDecoder(req.Body).Decode(&credentials) != nil || credentials.Username != tc.caller.Username || credentials.Pw != Password {
						t.Fatal("sign-in did not use the replay caller's credentials")
					}
					status, body = http.StatusOK, `{"AccessToken":"`+token+`","User":{"Id":"`+id+`"}}`
				case "/jellyfin" + path:
					if req.Method != http.MethodGet || req.URL.Query().Get("userId") != id || !strings.HasSuffix(req.Header.Get("Authorization"), `, Token="`+token+`"`) {
						t.Fatal("folder request did not use the signed-in caller's ID and token")
					}
					if status == http.StatusOK {
						body = `[{"Name":"Movies","ItemId":"movies-id"}]`
					}
				default:
					t.Fatalf("unexpected request path %q", req.URL.Path)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			runner.Sequential(t.Context(), tc.phase, []Viewer{tc.caller}, client)
			results := runner.Results()
			if len(results) != 2 || results[0].Step != "AuthenticateByName" || !results[0].outcome().success() || results[1].Step != path {
				t.Fatalf("want a successful sign-in followed by one folder read, got %+v", results)
			}
			got := results[1]
			if got.Viewer != tc.caller.Username || got.Status != tc.status || got.ExpectedStatus != tc.want || got.outcome().success() != (tc.status == tc.want) {
				t.Fatalf("unexpected replay result: %+v", got)
			}
		})
	}
}

type infuseReplayTransport func(*http.Request) (*http.Response, error)

func (transport infuseReplayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}
