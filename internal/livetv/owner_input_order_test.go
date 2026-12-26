package livetv

import (
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Once the owner has put a channel's inputs in order, playback follows it. Only
// an input that is failing now steps back, and it returns to its place.
func TestPlaybackFollowsTheOwnersInputOrder(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC).UnixNano())
	later := func(d time.Duration) { now.Add(int64(d)) }
	ctx := t.Context()
	s := testService(t, Options{Now: func() time.Time { return time.Unix(0, now.Load()) }})
	playlist := func(hd string) Source {
		return Source{ID: "src", Name: "Provider", Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"news.us\" tvg-chno=\"5\",News\n" + hd + "\n"}
	}
	if _, err := s.ImportSource(ctx, playlist("https://a.invalid/hd.ts")); err != nil {
		t.Fatal(err)
	}
	all, err := s.Channels(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("%d channels, %v", len(all), err)
	}
	c := all[0]
	hd := c.StreamSources[0]
	fhd := StreamSource{ID: "fhd", Name: "FHD", URL: "https://b.invalid/fhd.ts", Enabled: true}
	sd := StreamSource{ID: "sd", Name: "SD", URL: "https://b.invalid/sd.ts", Enabled: true}
	order := func(want ...string) {
		t.Helper()
		c, err := s.Channel(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, src := range s.orderedSourceCandidates(c) {
			got = append(got, src.URL)
		}
		if !slices.Equal(got, want) {
			t.Errorf("playback order %v, want %v", got, want)
		}
	}
	s.recordSourceHealth(c.ID, hd, nil, true) // the HD input has played

	c.StreamSources = []StreamSource{fhd, hd, sd}
	for i := range c.StreamSources {
		c.StreamSources[i].Priority = i
	}
	if c, err = s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	order(fhd.URL, hd.URL, sd.URL)
	later(time.Minute)
	s.recordSourceHealth(c.ID, sd, nil, true) // played last
	order(fhd.URL, hd.URL, sd.URL)

	s.recordSourceHealth(c.ID, fhd, errors.New("refused"), false)
	order(hd.URL, sd.URL, fhd.URL)
	later(time.Minute) // its pause is over, but nothing says that it works
	order(hd.URL, sd.URL, fhd.URL)
	s.recordSourceHealth(c.ID, fhd, nil, false)
	order(fhd.URL, hd.URL, sd.URL)

	// Inputs of a provider with a stream limit are not checked in the background.
	// A failure long ago must not keep one back for good.
	s.recordSourceHealth(c.ID, fhd, errors.New("refused"), false)
	later(20 * time.Minute)
	order(fhd.URL, hd.URL, sd.URL)

	for _, url := range []string{hd.URL, "https://a.invalid/hd-new.ts"} {
		if _, err := s.ImportSource(ctx, playlist(url)); err != nil {
			t.Fatal(err)
		}
		order(fhd.URL, url, sd.URL)
	}
}

// The rules of "Merge matching feeds" sort a channel's inputs until the owner
// drags them. From then on they stay, and new feeds go to the end.
func TestDraggedMergedInputsStay(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	load := func(feeds ...string) {
		t.Helper()
		playlist := "#EXTM3U\n"
		for _, feed := range feeds {
			playlist += "#EXTINF:-1 tvg-id=\"" + feed + "\",ESPN " + feed + "\nhttps://b.invalid/" + feed + ".ts\n"
		}
		if _, err := s.ImportSource(ctx, Source{ID: "b", Name: "B", Playlist: playlist}); err != nil {
			t.Fatal(err)
		}
	}
	load("HD", "SD", "plain")
	c, err := s.SaveChannel(ctx, Channel{Name: "Sports", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "https://a.invalid/own.ts",
		InputMerge: &ChannelInputMerge{Match: "all", Rules: []OwnerGroupRule{{Field: "name", Op: "matches", Value: "^ESPN"}}}})
	if err != nil {
		t.Fatal(err)
	}
	order := func(when string, want ...string) {
		t.Helper()
		if c, err = s.Channel(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
		var stored, played []string
		for _, src := range c.StreamSources {
			stored = append(stored, strings.TrimSuffix(src.URL[len("https://b.invalid/"):], ".ts"))
		}
		for _, src := range s.orderedSourceCandidates(c) {
			played = append(played, strings.TrimSuffix(src.URL[len("https://b.invalid/"):], ".ts"))
		}
		if !slices.Equal(stored, want) || !slices.Equal(played, want) {
			t.Errorf("%s: list %v, played %v, want %v", when, stored, played, want)
		}
	}
	save := func() {
		t.Helper()
		for i := range c.StreamSources {
			c.StreamSources[i].Priority = i
		}
		if c, err = s.SaveChannel(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	drag := func() {
		c.OwnerInputOrder = nil
		for _, src := range c.StreamSources {
			c.OwnerInputOrder = append(c.OwnerInputOrder, src.ID)
		}
	}
	named := func(name string) *StreamSource {
		return &c.StreamSources[slices.IndexFunc(c.StreamSources, func(src StreamSource) bool { return strings.Contains(src.URL, name) })]
	}
	order("by the rules", "HD", "plain", "SD", "own")

	// Ether has seen that the feed without a tag is 1080p. Its name says nothing.
	plain := *named("plain")
	s.noteSourceHeight(c.ID, plain, 1080)
	s.noteSourceHeight(c.ID, plain, 480) // a phone's variant
	named("SD").Name = "Backup"
	c.OwnerStreamSources = true // what the console sends for a new name
	save()
	order("measured, one renamed", "plain", "HD", "SD", "own")

	c.StreamSources = []StreamSource{*named("SD"), *named("HD"), *named("own"), *named("plain")}
	drag()
	save()
	order("dragged", "SD", "HD", "own", "plain")
	c.OwnerInputOrder = nil // another app that does not know the mark
	save()
	order("saved again", "SD", "HD", "own", "plain")
	load("4K", "HD", "SD", "plain")
	order("a new feed", "SD", "HD", "own", "plain", "4K")
	load("4K", "SD", "plain")
	order("a feed gone", "SD", "own", "plain", "4K")
	c.StreamSources = []StreamSource{*named("SD"), *named("4K"), *named("own"), *named("plain")}
	drag()
	save()
	order("dragged meanwhile", "SD", "4K", "own", "plain")
	load("4K", "HD", "SD", "plain")
	order("the feed is back", "SD", "HD", "4K", "own", "plain")
	load("SD")
	load("4K", "HD", "SD", "plain")
	order("all but one gone and back", "SD", "HD", "4K", "own", "plain")

	rules := c.InputMerge
	c.InputMerge = nil
	save()
	c.InputMerge = rules
	save()
	if order("rules set anew", "4K", "plain", "HD", "SD", "own"); len(c.OwnerInputOrder) > 0 {
		t.Error("the mark outlived the rules")
	}
}
