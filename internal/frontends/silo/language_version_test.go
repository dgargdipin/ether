package silo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func siloLanguageSlot(lang string) string {
	slot := struct {
		Kind     string `json:"k"`
		Language string `json:"l,omitempty"`
	}{Kind: "language", Language: lang}
	b, _ := json.Marshal(slot)
	return frontend.VersionSelectorPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// A per-language version's detail entry reports its own language's
// track as the effective (and default) audio, ahead of the viewer's
// general preference; Auto on the same file keeps it (#1148).
func TestDetailLanguageVersionEffectiveAudio(t *testing.T) {
	v := &frontend.Viewer{ID: 1}
	partCount := 1
	media := frontend.MediaInfo{Container: "mkv", Duration: time.Minute, Streams: []frontend.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 1920, Height: 1080, Default: true},
		{Index: 1, Type: "audio", Codec: "eac3", Language: "eng", Channels: 6, Default: true},
		{Index: 2, Type: "audio", Codec: "aac", Language: "ita", Channels: 2},
	}}
	key := frontend.RatingKey(1000000000000001)
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return v, nil }}
	exp := frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
		return frontend.ItemDetail{
			Title: frontend.Title{Key: key, Type: "movie", Title: "Film", Language: "ja", Released: time.Unix(10000, 0)},
			Versions: []frontend.Version{
				{ID: core.KindAutoVersionID, Name: "Auto", Media: media, PartCount: &partCount},
				{ID: siloLanguageSlot("italian"), Name: "Italian version", Media: media, PartCount: &partCount},
			},
		}, nil
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{
		Identity: ident, Experience: exp, Sessions: frontendtest.Sessions{},
		SourceOffers: testSourceOffers{}, VersionHandles: testVersionHandles{},
		Capabilities: frontendtest.Capabilities{}, IDs: ids.Codecs{Allocator: fileIDs{}},
		PickAudio: frontend.PickAudio,
		AudioOrder: func(audio []string, server, original string, preferOriginal bool) []string {
			return []string{"en", "it"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v2/catalog/items/"+ids.RatingKeyGUID(key), nil)
	r.Header.Set("Authorization", "Bearer grant")
	r.Header.Set("X-Silo-Device-Id", "tv")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"effective_audio_track_index":1`) || !strings.Contains(body, `"effective_audio_language":"ita"`) {
		t.Fatalf("language version effective audio is not Italian: %s", body)
	}
	if !strings.Contains(body, `"effective_audio_track_index":0`) || !strings.Contains(body, `"effective_audio_language":"eng"`) {
		t.Fatalf("Auto effective audio changed: %s", body)
	}
	if !strings.Contains(body, `"default":true,"language":"ita"`) {
		t.Fatalf("Italian track is not the language version's default: %s", body)
	}
}
