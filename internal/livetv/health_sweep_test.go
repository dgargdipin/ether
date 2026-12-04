package livetv

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestHealthSweepKeepsUnavailableChannelVisible(t *testing.T) {
	ctx := t.Context()
	var upstreamStatus atomic.Int32
	upstreamStatus.Store(http.StatusGone)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := int(upstreamStatus.Load())
		if status != http.StatusOK {
			http.Error(w, http.StatusText(status), status)
			return
		}
		fmt.Fprint(w, "live media fixture")
	}))
	defer up.Close()
	s := testService(t, Options{Transcoder: httpSweepProber{}, HTTPClient: up.Client()})
	c := Channel{ID: "ch", Name: "Test", Number: "1", Kind: "iptv", Enabled: true, StreamSources: []StreamSource{
		{ID: "primary", URL: up.URL + "/live.ts", Enabled: true},
	}}
	if _, err := s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 123}
	for _, step := range []struct {
		status int
		health string
	}{
		{http.StatusGone, "unavailable"},
		{http.StatusGatewayTimeout, "unchecked"},
		{http.StatusNotFound, "unchecked"},
		{http.StatusOK, "available"},
	} {
		upstreamStatus.Store(int32(step.status))
		s.sweepChannels(ctx)
		cs, err := s.Frontend().AllowedChannels(ctx, viewer)
		if err != nil || len(cs) != 1 || cs[0].Health != step.health {
			t.Fatalf("HTTP %d: channels=%+v err=%v, want a visible %s channel", step.status, cs, err, step.health)
		}
		summaries, err := s.ChannelSummaries(ctx)
		if err != nil || len(summaries) != 1 || summaries[0].Health != step.health {
			t.Fatalf("HTTP %d: console lineup=%+v err=%v", step.status, summaries, err)
		}
	}
}

func TestHealthSweepSkipsUntestedBackups(t *testing.T) {
	ctx := t.Context()
	var backupRequests atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backup" {
			backupRequests.Add(1)
		}
		http.Error(w, "stream removed", http.StatusGone)
	}))
	defer up.Close()
	s := testService(t, Options{Transcoder: httpSweepProber{}, HTTPClient: up.Client()})
	if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_sources(id,data) VALUES('capped','{"id":"capped","maxConnections":1}')`); err != nil {
		t.Fatal(err)
	}
	for _, backup := range []StreamSource{
		{ID: "capped", URL: up.URL + "/backup", AuthSourceID: "capped", Enabled: true},
		{ID: "lazy", URL: "plugin://addon/channel/1", Enabled: true},
	} {
		c, err := s.SaveChannel(ctx, Channel{ID: "ch", Name: "Test", Number: "1", Kind: "iptv", Enabled: true, StreamSources: []StreamSource{backup}})
		if err != nil {
			t.Fatal(err)
		}
		if s.hasSweepableIPTV(ctx) {
			t.Fatalf("%s alone woke the sweep", backup.ID)
		}
		c.StreamSources = append([]StreamSource{{ID: "primary", URL: up.URL + "/primary", Enabled: true}}, backup)
		c, err = s.SaveChannel(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		if !s.hasSweepableIPTV(ctx) {
			t.Fatal("unlimited primary should be sweepable")
		}
		s.sweepChannels(ctx)
		if got := s.sweepState(c); got != "unchecked" {
			t.Fatalf("permanently removed primary with untested %s backup: %s", backup.ID, got)
		}
	}
	if got := backupRequests.Load(); got != 0 {
		t.Fatalf("capped backup received %d requests", got)
	}
}

type httpSweepProber struct{ core.Transcoder }

func (httpSweepProber) ProbeLive(ctx context.Context, input string) (*core.MediaInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, input, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("probe HTTP %d", res.StatusCode)
	}
	if _, err = io.CopyN(io.Discard, res.Body, 4); err != nil {
		return nil, err
	}
	return &core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}, nil
}

func TestHealthSweepDispatcharrConnectionLimit(t *testing.T) {
	ctx := core.WithLiveApp(t.Context(), "plex")
	const channels = 24
	var slot sync.Once
	var activePath string
	var refused atomic.Int32
	var checked sync.Map
	busyChecked := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Hold the provider's slot for the first channel through this sweep,
		// including the interval after the probe has collected its sample.
		slot.Do(func() { activePath = r.URL.Path })
		if r.URL.Path != activePath {
			if _, seen := checked.LoadOrStore(r.URL.Path, struct{}{}); !seen && refused.Add(1) == 3 {
				close(busyChecked)
			}
			http.Error(w, "max_streams=1: connection limit reached", http.StatusServiceUnavailable)
			return
		}
		select {
		case <-busyChecked:
			fmt.Fprint(w, strings.Repeat("live media fixture", 1024))
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	s := testService(t, Options{Transcoder: httpSweepProber{}, HTTPClient: up.Client()})
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n")
	for i := 1; i <= channels; i++ {
		fmt.Fprintf(&playlist, "#EXTINF:-1,Channel %d\n%s/%d.ts\n", i, up.URL, i)
	}
	if _, err := s.ImportSource(ctx, Source{ID: "dispatcharr", Name: "Dispatcharr", Playlist: playlist.String()}); err != nil {
		t.Fatal(err)
	}
	s.sweepChannels(ctx)
	if got := refused.Load(); got != channels-1 {
		t.Fatalf("provider refused %d probes, want %d", got, channels-1)
	}
	for _, user := range []*core.User{ownerUser(), {ID: 123, PlexID: 100123}} {
		got, err := s.Frontend().AllowedChannels(ctx, user)
		if err != nil || len(got) != channels {
			t.Errorf("owner=%v: got %d channels, want %d (err=%v)", user.IsOwner, len(got), channels, err)
		}
	}
	cs, err := s.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]int{}
	for _, c := range cs {
		states[c.Health]++
	}
	if states["available"] != 1 || states["unchecked"] != channels-1 {
		t.Fatalf("health states: %v", states)
	}
}
