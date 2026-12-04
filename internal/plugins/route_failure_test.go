package plugins

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestCallRecordsFrontendRedirectAndNotModified(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	plugin := env.installHello(t, "1.0.0")
	const adapterPath = "/ether/v1/frontend/romm/api/roms/123/content/game.gba"
	const ticket = "/ether/v1/kind-media/ticket"

	for _, tc := range []struct {
		name, path, location string
		status               int
		wantFailure          string
	}{
		{"download redirect", adapterPath, ticket, http.StatusFound, ""},
		{"not modified", adapterPath, "", http.StatusNotModified, ""},
		{"missing location", adapterPath, "", http.StatusFound, "rejected"},
		{"off-origin redirect", adapterPath, "//other.example/game.gba", http.StatusFound, "rejected"},
		{"credential in location", adapterPath, ticket + "?token=secret", http.StatusFound, "rejected"},
		{"unsupported redirect", adapterPath, ticket, http.StatusMultipleChoices, "rejected"},
		{"adapter error", adapterPath, "", http.StatusNotFound, "not_found"},
		{"kind route redirect", "/ether/v1/kinds/rom/browse", ticket, http.StatusFound, "rejected"},
		{"kind route not modified", "/ether/v1/kinds/rom/browse", "", http.StatusNotModified, "rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env.fake.routes[tc.path] = func(Request) (Response, error) {
				return Response{Status: tc.status, Headers: map[string]string{"location": tc.location}, Body: json.RawMessage(`""`)}, nil
			}
			resp, err := env.m.Call(ctx, plugin.ID, Request{Method: http.MethodGet, Path: tc.path})
			if err != nil {
				t.Fatal(err)
			}
			env.m.flushAdapterCalls(ctx)
			calls, err := env.m.store.calls(ctx, plugin.ID, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) != 1 || calls[0].Route != tc.path || calls[0].Status != tc.status || resp.Status != tc.status {
				t.Fatalf("response status = %d, latest call = %+v", resp.Status, calls)
			}
			for source, failure := range map[string]*RouteFailure{"response": resp.Failure, "stored call": calls[0].Failure} {
				if tc.wantFailure == "" {
					if failure != nil {
						t.Errorf("%s failure = %+v, want nil", source, failure)
					}
				} else if failure == nil || failure.Code != tc.wantFailure {
					t.Errorf("%s failure = %+v, want %s", source, failure, tc.wantFailure)
				}
			}
		})
	}
}

func TestFrontendRedirectLocationRejectsConflictingHeaders(t *testing.T) {
	resp := Response{
		Status: http.StatusFound,
		Headers: map[string]string{
			"Location": "/ether/v1/kind-media/ticket",
			"location": "/other",
		},
	}
	if location := FrontendRedirectLocation(resp); location != "" {
		t.Fatalf("ambiguous redirect location = %q, want empty", location)
	}
}
