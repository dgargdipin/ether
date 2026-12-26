package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type startedPlay struct {
	c        mountedClient
	play     string
	text     string // the wanted subtitle's URL, "" when not listed
	selected bool
}

func startPlay(c mountedClient, item core.RatingKey, language string) startedPlay {
	c.t.Helper()
	p := startedPlay{c: c}
	body := c.call(http.MethodPost, "/Items/"+ids.RatingKeyGUID(item)+"/PlaybackInfo", `{"IsPlayback":true}`)
	var doc struct {
		PlaySessionId string
		MediaSources  []struct {
			DefaultSubtitleStreamIndex *int
			MediaStreams               []struct {
				Index                       int
				Type, Language, DeliveryUrl string
			}
		}
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil || len(doc.MediaSources) == 0 {
		c.t.Fatalf("PlaybackInfo: %v %s", err, body)
	}
	src := doc.MediaSources[0]
	p.play = doc.PlaySessionId
	for _, st := range src.MediaStreams {
		if st.Type == "Subtitle" && strings.HasPrefix(st.Language, language) {
			p.text = st.DeliveryUrl
			p.selected = src.DefaultSubtitleStreamIndex != nil && *src.DefaultSubtitleStreamIndex == st.Index
		}
	}
	return p
}

func (p startedPlay) wantText(cue string) {
	p.c.t.Helper()
	if p.text == "" || !p.selected {
		p.c.t.Fatalf("subtitle not listed and selected: %+v", p)
	}
	if text := p.c.call(http.MethodGet, p.text, ""); !strings.Contains(text, cue) {
		p.c.t.Fatalf("subtitle text: %q", text)
	}
}

// A search that outlasts the play answer still saves its subtitle, so a later
// play has it after a restart and without the provider.
func TestSubtitleFoundAfterPlayAnswerIsSaved(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			answered := make(chan struct{})
			answer := sync.OnceFunc(func() { close(answered) })
			defer answer()
			automaticSubtitleBrokerFlow(t, protocol, automaticSubtitleFixture{onSearch: func() { <-answered }, mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, stopProvider func() (int32, int32)) {
				c := newMountedClient(ctx, t, a, viewer, protocol, "Test Player")
				first := startPlay(c, item, "nl")
				if first.text != "" {
					t.Fatal("listed before the provider answered")
				}
				access := frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: protocol}
				report := func(state string) {
					t.Helper()
					if err := a.frontends.broker.Report(ctx, access, first.play, frontend.Timeline{State: state, Position: time.Second, Duration: time.Minute}); err != nil {
						t.Fatal(err)
					}
				}
				report("playing")
				answer()
				for !a.subtitles.HasTitleSelections(item) && ctx.Err() == nil {
					time.Sleep(50 * time.Millisecond)
					report("playing")
				}
				report("stopped")
				searches, downloads := stopProvider()
				startPlay(c, item, "nl").wantText("Automatische ondertiteling")
				if s, d := stopProvider(); s != searches || d != downloads || d != 1 {
					t.Fatalf("searches %d to %d, downloads %d to %d", searches, s, downloads, d)
				}
			}})
		})
	}
}
