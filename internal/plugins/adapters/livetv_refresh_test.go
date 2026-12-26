package adapters_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// #1748: a plugin that owns its channels' streams[] keeps them in step on
// every refresh, and the owner's own changes survive.
func TestLiveTVPluginRefreshFollowsStreamsAndKeepsOwnerState(t *testing.T) {
	h := newLiveTVTestHarness(t)
	ctx := context.Background()
	rec := installLiveTVPlugin(t, h.mgr)
	kindID := extend.PluginID(rec.ID, "channels")

	url := func(name string) string { return "https://stream.example/" + name + ".m3u8" }
	var mu sync.Mutex
	lineup := map[string][]string{}
	setLineup := func(news, bad []string) {
		mu.Lock()
		defer mu.Unlock()
		lineup["news"], lineup["bad"] = news, bad
	}
	h.rt.routes["/ether/channels.json"] = func(plugins.Request) (plugins.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		type stream struct {
			URL string `json:"url"`
		}
		type channel struct {
			ID         string   `json:"id"`
			Name       string   `json:"name"`
			Number     int      `json:"number"`
			Streams    []stream `json:"streams"`
			Programmes []any    `json:"programmes"`
		}
		var out struct {
			Channels []channel `json:"channels"`
		}
		for i, id := range []string{"news", "bad"} {
			c := channel{ID: id, Name: map[string]string{"news": "News", "bad": "Bad"}[id], Number: i + 1}
			for _, u := range lineup[id] {
				c.Streams = append(c.Streams, stream{URL: u})
			}
			out.Channels = append(out.Channels, c)
		}
		b, _ := json.Marshal(out)
		return plugins.Response{Status: 200, Body: b}, nil
	}
	h.rt.routes["/ether/guide/"] = func(plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: 200, Body: json.RawMessage(`{"programmes":[]}`)}, nil
	}

	var src livetv.Source
	refresh := func() livetv.Source {
		t.Helper()
		var err error
		if src.ID == "" {
			src, err = h.tv.ImportSource(ctx, livetv.Source{Name: "FAST", PlaylistURL: kindID})
		} else {
			src, err = h.tv.RefreshSource(ctx, src.ID)
		}
		if err != nil {
			t.Fatalf("refresh: %v", err)
		}
		return src
	}
	channel := func(name string) livetv.Channel {
		t.Helper()
		cs, err := h.tv.Channels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cs {
			if c.Name == name {
				full, err := h.tv.Channel(ctx, c.ID)
				if err != nil {
					t.Fatal(err)
				}
				return full
			}
		}
		t.Fatalf("no channel %q", name)
		return livetv.Channel{}
	}
	inputs := func(c livetv.Channel) []string {
		var out []string
		for _, in := range c.StreamSources {
			s := in.URL
			if !in.Enabled {
				s += " (off)"
			}
			out = append(out, s)
		}
		return out
	}
	expect := func(step string, c livetv.Channel, want ...string) {
		t.Helper()
		if got := inputs(c); !slices.Equal(got, want) {
			t.Fatalf("%s: inputs %q, want %q", step, got, want)
		}
	}
	save := func(c livetv.Channel) {
		t.Helper()
		for i := range c.StreamSources {
			c.StreamSources[i].Priority = i
		}
		if _, err := h.tv.SaveChannel(ctx, c); err != nil {
			t.Fatalf("save: %v", err)
		}
	}

	setLineup([]string{url("a"), url("b")}, []string{url("x")})
	refresh()
	expect("first import", channel("News"), url("a"), url("b"))

	// The reporter's case: the backup moves to slot 0.
	setLineup([]string{url("b"), url("a")}, []string{url("x")})
	if got := refresh(); got.LastError != "" || got.KeptChannelCount != 0 {
		t.Fatalf("slot-0 swap: %+v", got)
	}
	expect("slot-0 swap", channel("News"), url("b"), url("a"))

	// The owner switches a off and adds their own input.
	news := channel("News")
	news.StreamSources[1].Enabled = false
	news.StreamSources = append(news.StreamSources, livetv.StreamSource{ID: "owner1", Name: "My backup", URL: url("m"), Enabled: true})
	save(news)

	// b is dropped, c is new and the plugin now lists the owner's address.
	setLineup([]string{url("a"), url("c"), url("m")}, []string{url("x")})
	refresh()
	news = channel("News")
	expect("add, remove, duplicate", news, url("a")+" (off)", url("c"), url("m"))
	if m := news.StreamSources[2]; m.ID != "owner1" || m.Name != "My backup" {
		t.Fatalf("owner's input replaced: %+v", m)
	}

	// The owner removes c; it stays removed while d is added.
	news.StreamSources = slices.Delete(news.StreamSources, 1, 2)
	save(news)
	setLineup([]string{url("a"), url("c"), url("d")}, []string{url("x")})
	refresh()
	news = channel("News")
	expect("owner removal", news, url("a")+" (off)", url("d"), url("m"))

	// The owner's order stays.
	news.StreamSources[0], news.StreamSources[1] = news.StreamSources[1], news.StreamSources[0]
	save(news)
	refresh()
	expect("owner order", channel("News"), url("d"), url("a")+" (off)", url("m"))

	// One channel that can't take its new streams keeps its earlier ones and
	// doesn't hold back the rest.
	var many []string
	for i := range livetv.MaxChannelInputs + 1 {
		many = append(many, url(fmt.Sprintf("x%d", i)))
	}
	setLineup([]string{url("e"), url("a"), url("d")}, many)
	got := refresh()
	if got.KeptChannelCount != 1 || !slices.Equal(got.KeptChannels, []string{"Bad"}) || got.LastError != "" {
		t.Fatalf("kept channels %v (%d), error %q", got.KeptChannels, got.KeptChannelCount, got.LastError)
	}
	expect("bad channel", channel("Bad"), url("x"))
	expect("rest of the source", channel("News"), url("d"), url("a")+" (off)", url("e"), url("m"))
}
