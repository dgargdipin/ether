package plex

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func TestPlexPickerDisambiguatesBareMKVVersions(t *testing.T) {
	for _, client := range []struct {
		product, platform string
		slots             bool
	}{
		{"Plex Web", "", false},
		{"Plezy", "macOS", true},
	} {
		t.Run(client.product, func(t *testing.T) {
			f, _ := newVariantPlaybackFixture(t)
			auto := mkVariant("auto", "MKV", "", true, 2160, "hevc", "ac3", true, 8000)
			web := mkVariant("web", "MKV", "", false, 2160, "hevc", "ac3", true, 8000)
			web.Release.Name = "Fight.Club.1999.2160p.DV.WEB-DL[private.example].mkv"
			web.Release.Info.Languages = []string{"en"}
			web.Release.Size = 5 << 30
			disc := mkVariant("disc", "", "", false, 2160, "hevc", "ac3", false, 8000)
			disc.Release.Name = "Fight.Club.1999.2160p.HDR10.BluRay.mkv"
			disc.Release.Info.Group = "LocalHomeCopy"
			disc.Release.Info.Languages = []string{"fr"}
			disc.Release.Size = 12 << 30
			named := mkVariant("named", "Custom copy", "", false, 720, "h264", "aac", false, 2000)
			plan := map[core.RatingKey][]core.ReleaseVariant{fightClub.Key: {auto, web, disc, named}}
			if client.slots {
				f.srv.setVariants(&listSlotVariants{byKey: plan})
			} else {
				f.resolver.byKey = plan
			}

			path := "/library/metadata/" + fightClub.Key.String()
			headers := []string{"X-Plex-Product", client.product, "X-Plex-Platform", client.platform}
			type row struct {
				ID           int64  `xml:"id,attr" json:"id"`
				Title        string `xml:"title,attr" json:"title"`
				DisplayTitle string `xml:"displayTitle,attr" json:"displayTitle"`
				Part         []struct {
					ID  int64  `xml:"id,attr" json:"id"`
					Key string `xml:"key,attr" json:"key"`
				} `xml:"Part" json:"Part"`
			}
			xmlRec := f.get(t, path, headers...)
			var xmlBody struct {
				Media []row `xml:"Video>Media"`
			}
			if err := xml.Unmarshal(xmlRec.Body.Bytes(), &xmlBody); err != nil || xmlRec.Code != http.StatusOK {
				t.Fatalf("XML version menu = %d, %v, %s", xmlRec.Code, err, xmlRec.Body)
			}
			jsonRec := f.get(t, path, append(headers, "Accept", "application/json")...)
			var jsonBody struct {
				MediaContainer struct {
					Metadata []struct{ Media []row }
				}
			}
			if err := json.Unmarshal(jsonRec.Body.Bytes(), &jsonBody); err != nil || jsonRec.Code != http.StatusOK || len(jsonBody.MediaContainer.Metadata) != 1 {
				t.Fatalf("JSON version menu = %d, %v, %s", jsonRec.Code, err, jsonRec.Body)
			}
			want := []string{
				"MKV",
				"MKV · WEB-DL · Dolby Vision · English · 5.0 GB",
				"MKV · Blu-ray · HDR10 · French · 12.0 GB",
				"Custom copy",
			}
			jsonRows := jsonBody.MediaContainer.Metadata[0].Media
			if len(xmlBody.Media) != len(want) || len(jsonRows) != len(want) {
				t.Fatalf("expected %d versions, got XML %d and JSON %d", len(want), len(xmlBody.Media), len(jsonRows))
			}
			for i, label := range want {
				x, j := xmlBody.Media[i], jsonRows[i]
				if x.Title != label || j.Title != label || x.DisplayTitle != j.DisplayTitle || (i == 1 || i == 2) && x.DisplayTitle != label {
					t.Errorf("version %d got XML %q/%q and JSON %q/%q, want %q", i, x.Title, x.DisplayTitle, j.Title, j.DisplayTitle, label)
				}
				if x.ID == 0 || x.ID != j.ID || len(x.Part) != 1 || len(j.Part) != 1 || x.Part[0] != j.Part[0] || x.Part[0].ID != x.ID || x.Part[0].Key == "" {
					t.Errorf("version %d lost its Media or Part identity: XML %+v JSON %+v", i, x, j)
				}
			}
		})
	}
}

func TestPlexPickerReservesExistingLabelsAndPreservesBrowseRows(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	auto := mkVariant("auto", "Auto", "", true, 1080, "h264", "aac", false, 8000)
	first := mkVariant("first", "MKV", "", false, 1080, "h264", "aac", false, 8000)
	first.Release.Name = "Fight.Club.1999.1080p.WEB-DL[private.example].mkv"
	second := mkVariant("second", "MKV", "", false, 1080, "h264", "aac", false, 8000)
	second.Release.Name = "Fight.Club.1999.1080p.WEB-DL[local.filename].mkv"
	named := mkVariant("named", "MKV · Version 2", "", false, 1080, "h264", "aac", false, 8000)
	f.srv.setVariants(&listSlotVariants{byKey: map[core.RatingKey][]core.ReleaseVariant{
		fightClub.Key: {auto, first, second, named},
	}})
	headers := []string{"X-Plex-Product", "Plezy", "X-Plex-Platform", "macOS", "Accept", "application/json"}
	type identity struct{ media, part float64 }
	var detailIDs []identity
	for _, tc := range []struct {
		path   string
		detail bool
		want   []string
	}{
		{"/library/metadata/" + fightClub.Key.String(), true, []string{"Auto", "MKV", "MKV · Version 3", "MKV · Version 2"}},
		{"/library/sections/1/all", false, []string{"Auto", "MKV", "MKV · Version 2", "MKV · Version 2 · Version 2"}},
		{"/hubs/sections/1", false, []string{"Auto", "MKV", "MKV · Version 2", "MKV · Version 2 · Version 2"}},
	} {
		rec := f.get(t, tc.path, headers...)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", tc.path, rec.Code, rec.Body)
		}
		item := decodeSectionItemsRaw(t, rec.Body.Bytes())[fightClub.Key.String()]
		rows, _ := item["Media"].([]any)
		if len(rows) != len(tc.want) {
			t.Fatalf("%s returned %d versions, want %d", tc.path, len(rows), len(tc.want))
		}
		for i, label := range tc.want {
			m := rows[i].(map[string]any)
			title, _ := m["title"].(string)
			display, _ := m["displayTitle"].(string)
			if title != label || !tc.detail && display != "" ||
				strings.Contains(title+display, "private.example") || strings.Contains(title+display, "local.filename") {
				t.Errorf("%s Media[%d] title/displayTitle = %q/%q, want title %q", tc.path, i, title, display, label)
			}
			p := m["Part"].([]any)[0].(map[string]any)
			id := identity{m["id"].(float64), p["id"].(float64)}
			if tc.detail {
				detailIDs = append(detailIDs, id)
			} else if id != detailIDs[i] {
				t.Errorf("%s Media[%d] ID changed from %+v to %+v", tc.path, i, detailIDs[i], id)
			}
		}
	}
}

func TestBareMKVVersionLabelsUseOnlyDistinguishingFacts(t *testing.T) {
	version := core.ReleaseVariant{
		Release: core.Release{ID: "release", Info: core.ReleaseInfo{Source: core.SourceWEBDL, Languages: []string{"en"}}, Size: 5 << 30},
		Info:    core.MediaInfo{Container: "mkv", Estimated: true},
	}
	for _, tc := range []struct {
		name       string
		otherTitle string
		audio      [2]string
		want       [2]string
	}{
		{name: "one bare label", otherTitle: "Custom", want: [2]string{"MKV", "Custom"}},
		{name: "audio differs", otherTitle: "MKV", audio: [2]string{"aac", "eac3"}, want: [2]string{"MKV · AAC", "MKV · DD+"}},
		{name: "same facts", otherTitle: "MKV", want: [2]string{"MKV", "MKV · Version 2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			media := []model.Media{
				{Container: "mkv", Extra: []model.Attr{model.A("title", "MKV")}},
				{Container: "mkv", Extra: []model.Attr{model.A("title", tc.otherTitle)}},
			}
			var rows []bareMKVVersion
			for i := range media {
				v := version
				v.Release.Info.AudioCodec = tc.audio[i]
				if isBareMKVVersion(&media[i], v) {
					rows = append(rows, bareMKVVersion{i, v})
				}
			}
			distinguishBareMKVVersions(media, rows)
			for i, want := range tc.want {
				if got := media[i].Extra[0].Value; got != want {
					t.Errorf("Media[%d] title = %q, want %q", i, got, want)
				}
			}
		})
	}
}

func TestBareMKVVersionRequiresAChoice(t *testing.T) {
	m := &model.Media{Container: "mkv"}
	known := core.ReleaseVariant{Release: core.Release{ID: "release"}, Info: core.MediaInfo{Container: "mkv"}}
	if !isBareMKVVersion(m, known) {
		t.Fatal("an unnamed MKV choice did not qualify")
	}
	assumed, auto, placeholder := known, known, known
	assumed.Info.Container = ""
	auto.Auto = true
	placeholder.Release.ID = core.MoreVersionsSelector
	for _, v := range []core.ReleaseVariant{assumed, auto, placeholder} {
		if isBareMKVVersion(m, v) {
			t.Errorf("eligible without evidence of an actual MKV choice: %+v", v)
		}
	}
}
