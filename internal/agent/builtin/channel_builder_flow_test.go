package builtin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent"
	"github.com/braedonsaunders/ether/internal/agent/builtin"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/store"
)

type channelBuilderModel struct {
	mu       sync.Mutex
	scripts  [][]llm.Event
	requests []llm.ToolRequest
	calls    int
}

func (*channelBuilderModel) Enabled() bool                  { return true }
func (*channelBuilderModel) ProviderID() string             { return "scripted" }
func (*channelBuilderModel) ModelName() string              { return "scripted-channel-builder" }
func (*channelBuilderModel) ToolsSupported() (bool, string) { return true, "" }
func (m *channelBuilderModel) StreamTools(ctx context.Context, req llm.ToolRequest) (<-chan llm.Event, error) {
	m.mu.Lock()
	i := m.calls
	m.calls++
	m.requests = append(m.requests, req)
	m.mu.Unlock()
	if i >= len(m.scripts) {
		i = len(m.scripts) - 1
	}
	out := make(chan llm.Event, len(m.scripts[i])+1)
	go func() {
		defer close(out)
		for _, event := range m.scripts[i] {
			select {
			case out <- event:
			case <-ctx.Done():
				return
			}
		}
		out <- llm.Event{Kind: llm.EventDone}
	}()
	return out, nil
}

func channelCall(id, name, input string) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventToolCallStart, ToolCallID: id, ToolName: name},
		{Kind: llm.EventToolCallDelta, ToolCallID: id, ToolName: name, InputDelta: input},
		{Kind: llm.EventToolCall, ToolCallID: id, ToolName: name, Input: json.RawMessage(input)},
	}
}

type channelBuilderEnv struct {
	*fakeEnv
	titles    map[core.RatingKey]core.Title
	unrelated []core.Title
}

func newChannelBuilderEnv() (*channelBuilderEnv, builtin.Deps) {
	base, deps := newFakeEnv()
	titles := []core.Title{
		{Key: core.MovieKey(646), Type: core.TypeMovie, Title: "Dr. No", Year: 1962, Runtime: 110 * time.Minute},
		{Key: core.MovieKey(658), Type: core.TypeMovie, Title: "Goldfinger", Year: 1964, Runtime: 110 * time.Minute},
		{Key: core.MovieKey(36557), Type: core.TypeMovie, Title: "Casino Royale", Year: 2006, Runtime: 144 * time.Minute},
		{Key: core.MovieKey(370172), Type: core.TypeMovie, Title: "No Time to Die", Year: 2021, Runtime: 163 * time.Minute},
	}
	env := &channelBuilderEnv{fakeEnv: base, titles: map[core.RatingKey]core.Title{}, unrelated: []core.Title{
		{Key: core.MovieKey(10281), Type: core.TypeMovie, Title: "Around the World in 80 Days", Runtime: 120 * time.Minute},
		{Key: core.MovieKey(1579), Type: core.TypeMovie, Title: "Apocalypto", Runtime: 139 * time.Minute},
		{Key: core.MovieKey(1005331), Type: core.TypeMovie, Title: "Carry-On", Runtime: 119 * time.Minute},
		{Key: core.MovieKey(948549), Type: core.TypeMovie, Title: "The Crow", Runtime: 111 * time.Minute},
	}}
	for _, title := range append(titles, env.unrelated...) {
		env.titles[title.Key] = title
	}
	deps.Catalog = env
	deps.LiveTV = env
	return env, deps
}

func (e *channelBuilderEnv) Search(context.Context, string, []core.MediaType, int) ([]core.Title, error) {
	return []core.Title{e.titles[core.MovieKey(646)], e.titles[core.MovieKey(658)], e.titles[core.MovieKey(36557)], e.titles[core.MovieKey(370172)]}, nil
}

func (e *channelBuilderEnv) Get(_ context.Context, key core.RatingKey) (*core.Title, error) {
	title, ok := e.titles[key]
	if !ok {
		return nil, core.ErrNotFound
	}
	copy := title
	return &copy, nil
}

func (*channelBuilderEnv) Channel(context.Context, string) (livetv.Channel, error) {
	return livetv.Channel{}, core.ErrNotFound
}

func (*channelBuilderEnv) SaveChannel(_ context.Context, channel livetv.Channel) (livetv.Channel, error) {
	return channel, nil
}

// This is the real Live TV expansion rule in miniature: a filter is a source,
// so it replaces any explicit Items. It makes the old builder bug deterministic.
func (e *channelBuilderEnv) DraftChannel(_ context.Context, channel livetv.Channel) (livetv.Channel, error) {
	if channel.Filter != nil {
		channel.Items = nil
		for _, title := range e.unrelated {
			channel.Items = append(channel.Items, livetv.Item{Key: title.Key, Title: title.Title, DurationMS: title.Runtime.Milliseconds()})
		}
	}
	return channel, nil
}

func runChannelBuilder(t *testing.T, model *channelBuilderModel, deps builtin.Deps) ([]agent.Chunk, *agent.Store) {
	t.Helper()
	catalogue := tools.NewCatalogue()
	if err := catalogue.Register(builtin.All(deps)...); err != nil {
		t.Fatal(err)
	}
	db := store.OpenTest(t)
	agentStore := agent.NewStore(db)
	service := agent.New(agent.Options{Model: model, Catalogue: catalogue, Store: agentStore})
	draft := json.RawMessage(`{"editor":true,"channel":{"id":"","number":"101","name":"","kind":"virtual","enabled":true,"items":[]}}`)
	var chunks []agent.Chunk
	if _, _, err := service.RunTurn(t.Context(), tools.Principal{IsOwner: true, Surface: "console"}, "", "All official James Bond 007 Movies Shuffled, No Commercials, No Theme.", agent.TurnContext{Route: "/livetv/channel-builder", Draft: draft}, func(chunk agent.Chunk) error {
		chunks = append(chunks, chunk)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return chunks, agentStore
}

func TestChannelBuilderKeepsScriptedBondSelections(t *testing.T) {
	env, deps := newChannelBuilderEnv()
	items := fmt.Sprintf(`[{"key":%d,"title":"Dr. No"},{"key":%d,"title":"Goldfinger"},{"key":%d,"title":"Casino Royale"},{"key":%d,"title":"No Time to Die"}]`, core.MovieKey(646), core.MovieKey(658), core.MovieKey(36557), core.MovieKey(370172))
	details := append(channelCall("dr-no", "title_details", fmt.Sprintf(`{"titleKey":"%d"}`, core.MovieKey(646))), channelCall("goldfinger", "title_details", fmt.Sprintf(`{"titleKey":"%d"}`, core.MovieKey(658)))...)
	details = append(details, channelCall("casino-royale", "title_details", fmt.Sprintf(`{"titleKey":"%d"}`, core.MovieKey(36557)))...)
	details = append(details, channelCall("no-time-to-die", "title_details", fmt.Sprintf(`{"titleKey":"%d"}`, core.MovieKey(370172)))...)
	model := &channelBuilderModel{scripts: [][]llm.Event{
		channelCall("search", "catalog_search", `{"query":"James Bond 007","type":"movie","limit":25}`),
		details,
		channelCall("apply", "livetv_channel_apply", `{"channel":{"name":"All James Bond / 007 (Shuffled)","number":"101","kind":"virtual","enabled":true,"mode":"shuffle","items":`+items+`,"filter":{"type":"movie"}}}`),
		{{Kind: llm.EventTextDelta, Text: "I found Dr. No, Goldfinger, Casino Royale and No Time to Die and prepared the shuffled Bond channel."}},
	}}
	chunks, _ := runChannelBuilder(t, model, deps)
	var proposed *livetv.Channel
	for _, chunk := range chunks {
		if chunk["type"] != "tool-output-available" {
			continue
		}
		output, _ := chunk["output"].(map[string]any)
		if channel, ok := output["channel"].(livetv.Channel); ok {
			copy := channel
			proposed = &copy
		}
	}
	if proposed == nil {
		t.Fatalf("no channel proposal in chunks: %+v", chunks)
	}
	expanded, err := env.DraftChannel(t.Context(), *proposed)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(expanded.Items))
	for _, item := range expanded.Items {
		got = append(got, item.Title)
	}
	want := []string{"Dr. No", "Goldfinger", "Casino Royale", "No Time to Die"}
	if strings.Join(got, "|") != strings.Join(want, "|") || expanded.Filter != nil {
		t.Fatalf("programming = %v filter=%+v, want exact Bond selections (old bug produced %v)", got, expanded.Filter, []string{"Around the World in 80 Days", "Apocalypto", "Carry-On", "The Crow"})
	}
	for _, req := range model.requests {
		for _, def := range req.Tools {
			if def.Name == "livetv_channel_apply" && !strings.Contains(string(def.InputSchema), `"items"`) {
				t.Fatal("channel tool schema does not expose explicit items")
			}
		}
	}
}

func TestChannelBuilderReportsUnresolvedSelection(t *testing.T) {
	_, deps := newChannelBuilderEnv()
	model := &channelBuilderModel{scripts: [][]llm.Event{
		channelCall("apply", "livetv_channel_apply", `{"channel":{"name":"Bond","number":"101","kind":"virtual","items":[{"key":646,"title":"Dr. No"}]}}`),
		{{Kind: llm.EventTextDelta, Text: "I couldn't add Dr. No because its catalogue key no longer resolves, so I left the draft unchanged."}},
	}}
	chunks, _ := runChannelBuilder(t, model, deps)
	raw, _ := json.Marshal(chunks)
	text := string(raw)
	if !strings.Contains(text, "no longer resolves") || strings.Contains(text, `"status":"proposed"`) {
		t.Fatalf("unresolved selection was not reported without a proposal: %s", text)
	}
}
