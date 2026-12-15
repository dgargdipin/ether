package llm

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestModelHealthAcrossClients(t *testing.T) {
	cfg := config.LLM{Enabled: true, BaseURL: "https://model.test/v1", Model: "test"}
	var tracker HealthTracker
	tracker.SetConfig(cfg)
	if got := tracker.Snapshot(); !got.Configured || got.LastSuccessAt != nil || got.ConsecutiveFailures != 0 {
		t.Fatalf("unused model health: %+v", got)
	}
	makeClient := func(status int, body string) *Client {
		return NewClient(ClientOptions{Config: cfg, Health: &tracker, HTTPClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			}),
		}})
	}
	_, _ = makeClient(401, "private provider diagnostic").Chat(t.Context(), nil, false)
	stream, err := makeClient(200, "data: {\"error\":{\"message\":\"private stream diagnostic\"}}\n\n").
		StreamTools(t.Context(), ToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for range stream {
	}
	if got := tracker.Snapshot(); got.LastSuccessAt != nil || got.ConsecutiveFailures != 2 || got.LastError != "request_failed" {
		t.Fatalf("failure health: %+v", got)
	}
	_, err = makeClient(200, `{"choices":[{"message":{"content":"ok"}}]}`).Complete(t.Context(), CompleteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := tracker.Snapshot(); got.LastSuccessAt == nil || got.ConsecutiveFailures != 0 || got.LastError != "request_failed" {
		t.Fatalf("recovered model health: %+v", got)
	}
	previous := tracker.begin(cfg)
	cfg.Model = "replacement"
	tracker.SetConfig(cfg)
	tracker.finish(previous, nil)
	if got := tracker.Snapshot(); !got.Configured || got.LastSuccessAt != nil || got.LastError != "" || got.ConsecutiveFailures != 0 {
		t.Fatalf("replacement model health: %+v", got)
	}
}
