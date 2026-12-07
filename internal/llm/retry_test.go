package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestCompletionRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider string
		complete bool
		status   int
		bounded  bool
		cancel   bool
		want     int
	}{
		{name: "chat", status: 503, want: 2},
		{name: "complete", complete: true, status: 503, want: 2},
		{name: "gemini", provider: "google", status: 503, want: 2},
		{name: "anthropic", provider: "anthropic", status: 503, want: 2},
		{name: "bad request", complete: true, status: 400, want: 1},
		{name: "canceled", status: 503, cancel: true, want: 1},
		{name: "guide budget", status: 503, bounded: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.bounded {
				ctx = context.WithValue(ctx, chatBudgetKey{}, 2048)
			}
			calls := 0
			cfg := config.LLM{Enabled: true, Provider: tc.provider, BaseURL: "https://test.invalid/v1", Model: "test"}
			client := NewClient(ClientOptions{Config: cfg, HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader("provider error"))}, nil
				}
				reply := `{"choices":[{"message":{"content":"ok"}}]}`
				if tc.provider == "anthropic" {
					reply = `{"content":[{"type":"text","text":"ok"}]}`
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply))}, nil
			})}})
			client.retryDelay = func(int) time.Duration {
				if tc.cancel {
					cancel()
				}
				return 0
			}
			chat := func() (string, error) { return client.Chat(ctx, nil, false) }
			if tc.complete {
				chat = func() (string, error) { return client.Complete(ctx, CompleteOptions{}) }
			}
			reply, err := chat()
			if calls != tc.want || (tc.want == 2 && (reply != "ok" || err != nil)) || (tc.want == 1 && err == nil) {
				t.Fatalf("calls=%d, reply=%q, err=%v", calls, reply, err)
			}
			if tc.cancel && !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation, got %v", err)
			}
		})
	}
}

func TestRecommendationAskCapsAndTruncatedReply(t *testing.T) {
	prompts := make(chan string, 4)
	client := NewClient(ClientOptions{
		Config: config.LLM{Enabled: true, BaseURL: "https://test.invalid/v1", Model: "test"},
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var request chatRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				return nil, err
			}
			if len(request.Messages) != 0 {
				prompts <- request.Messages[1].Content
			}
			reply, err := json.Marshal(map[string]any{"choices": []any{map[string]any{
				"finish_reason": "length",
				"message":       map[string]string{"content": `{"rows":[{"title":"Sci-fi","titles":[{"title":"Arrival"},`},
			}}})
			if err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(reply)))}, nil
		})},
	})
	content, err := client.chat(t.Context(), nil, true)
	if !errors.Is(err, errTruncated) || len(ParseRows(content)) != 1 {
		t.Fatalf("expected a repairable truncated reply, got %q, %v", content, err)
	}
	cat := fakeCatalog{byTitle: map[string][]core.Title{
		"arrival": {{Key: core.MovieKey(9), Type: core.TypeMovie, Title: "Arrival"}},
	}}
	svc := New(ServiceOptions{Client: client, Catalog: cat})
	hubs, err := svc.ThemedRowsSync(t.Context(), &core.User{ID: 1}, nil, 30)
	if err != nil || len(hubs) != 1 || !strings.Contains(<-prompts, "14 titles") {
		t.Fatalf("themed rows = %v, err = %v", hubs, err)
	}
	seed := &core.Title{Key: core.MovieKey(1), Title: "Starlight"}
	titles, err := svc.MoreLikeThis(t.Context(), seed, 1000)
	if err != nil || len(titles) != 1 || !strings.Contains(<-prompts, "Suggest 25 movies") {
		t.Fatalf("related titles = %v, err = %v", titles, err)
	}
	if _, err := svc.MoreLikeThis(t.Context(), seed, 25); err != nil || len(prompts) != 0 {
		t.Fatalf("capped related limits should share the same cache entry: %v", err)
	}
}
