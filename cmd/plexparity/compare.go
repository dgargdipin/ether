package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	protocol "github.com/braedonsaunders/ether/internal/conform/plex"
	"github.com/braedonsaunders/ether/internal/core"
)

type capture struct {
	viewer, client, path string
	json                 bool
	response             protocol.Response
}
type transcript struct {
	ids      map[string]string
	captures []capture
}

// captureCorpus retains literal response bytes. There are no normalizations.
// lenientCaptureKey marks a capture of an older baseline in a cross-version
// audit (ETHER_PARITY_LENIENT_BASELINE=1): a fixture assertion that encodes
// today's behaviour is reported as drift instead of aborting, and the
// response itself still reaches the comparison.
type lenientCaptureKey struct{}

func fixtureDrift(ctx context.Context, err error) error {
	if lenient, _ := ctx.Value(lenientCaptureKey{}).(bool); lenient {
		fmt.Fprintf(os.Stderr, "BASELINE_DRIFT %v\n", err)
		return nil
	}
	return err
}

func captureCorpus(ctx context.Context, base string) (transcript, error) {
	return captureCorpusMode(ctx, base, false)
}

func captureCorpusMode(ctx context.Context, base string, subtitleMode bool) (transcript, error) {
	// Thirty seconds was enough for the 60-movie fixture. The ranker fixture
	// probes every title first, and main then took longer than that to write
	// headers for a friend metadata read. This budget is the harness client
	// only; the servers' own deadlines are unchanged.
	client := &http.Client{Timeout: 2 * time.Minute}
	ids := protocol.Discover(ctx, client, base, "parity-owner", "web", nil)
	if len(ids.Warnings) > 0 {
		return transcript{}, fmt.Errorf("discovery incomplete: %s", strings.Join(ids.Warnings, "; "))
	}
	for _, key := range []string{"section", "movieSection", "showSection", "movieKey", "showKey", "seasonKey", "episodeKey", "collectionKey", "playlistKey"} {
		if ids.Values[key] == "" {
			return transcript{}, fmt.Errorf("discovery missing required %s", key)
		}
	}
	profiles := protocol.Clients()
	web := profiles["web"]
	for _, p := range []struct{ name, product, platform, device string }{{"androidtv", "Plex for Android", "Android", "Android TV"}, {"desktop", "Plex for Windows", "Windows", "Windows"}} {
		h := web.Headers.Clone()
		h.Set("X-Plex-Product", p.product)
		h.Set("X-Plex-Platform", p.platform)
		h.Set("X-Plex-Device", p.device)
		profiles[p.name] = protocol.Client{Name: p.product, Headers: h}
	}
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	result := transcript{ids: ids.Values}
	if os.Getenv("ETHER_PARITY_INFUSE_ONLY") == "1" {
		captures, err := infuseDirectResume(ctx, client, base, profiles["appletv"].Headers, ids.Values)
		if err != nil {
			return result, err
		}
		result.captures = append(result.captures, captures...)
		return result, nil
	}
	if os.Getenv("ETHER_PARITY_EXPIRY_ONLY") == "1" {
		captures, err := expiryCapture(ctx, client, base, profiles["web"].Headers, ids.Values)
		if err != nil {
			return result, err
		}
		result.captures = append(result.captures, captures...)
		return result, nil
	}
	if os.Getenv("ETHER_PARITY_IPTV_ONLY") == "1" {
		for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
			for _, name := range names {
				captures, err := iptvCapture(ctx, client, base, viewer, name, profiles[name].Headers)
				if err != nil {
					return result, fmt.Errorf("%s %s IPTV: %w", viewer, name, err)
				}
				result.captures = append(result.captures, captures...)
			}
		}
		return result, nil
	}
	if subtitleMode || os.Getenv("ETHER_PARITY_SUBTITLES_ONLY") == "1" {
		for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
			for _, name := range names {
				captures, err := subtitleCapture(ctx, client, base, viewer, name, ids.Values["movieKey"], profiles[name].Headers)
				if err != nil {
					return result, fmt.Errorf("%s %s subtitles: %w", viewer, name, err)
				}
				result.captures = append(result.captures, captures...)
			}
		}
		return result, nil
	}
	if os.Getenv("ETHER_PARITY_TRICKPLAY_ONLY") == "1" {
		for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
			for _, name := range names {
				captures, err := trickplayCapture(ctx, client, base, viewer, name, ids.Values["movieKey"], profiles[name].Headers)
				if err != nil {
					return result, fmt.Errorf("%s %s trickplay: %w", viewer, name, err)
				}
				result.captures = append(result.captures, captures...)
			}
		}
		return result, nil
	}
	if os.Getenv("ETHER_PARITY_DOWNLOADS_ONLY") == "1" {
		for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
			for _, name := range names {
				captures, err := downloadCapture(ctx, client, base, viewer, name, ids.Values["movieKey"], profiles[name].Headers)
				if err != nil {
					return result, fmt.Errorf("%s %s downloads: %w", viewer, name, err)
				}
				result.captures = append(result.captures, captures...)
			}
		}
		return result, nil
	}
	if os.Getenv("ETHER_PARITY_LIVETV_ONLY") == "1" {
		for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
			for _, name := range names {
				captures, err := liveTVCapture(ctx, client, base, viewer, name, profiles[name].Headers)
				if err != nil {
					return result, fmt.Errorf("%s %s live TV: %w", viewer, name, err)
				}
				result.captures = append(result.captures, captures...)
			}
		}
		return result, nil
	}
	if os.Getenv("ETHER_PARITY_NOTIFICATIONS_ONLY") == "1" {
		for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
			for _, name := range names {
				events, err := notificationCapture(ctx, client, base, viewer, name, ids.Values["movieKey"], profiles[name].Headers)
				if err != nil {
					return result, fmt.Errorf("%s %s notifications: %w", viewer, name, err)
				}
				result.captures = append(result.captures, events...)
			}
		}
		return result, nil
	}
	// Populate Plex's asynchronous, persistent UltraBlur cache before recording
	// responses. Otherwise scheduling alone changes which rows contain colors.
	var warmPaths []string
	for i := int64(1); i <= int64(fixtureMovieCount()); i++ {
		warmPaths = append(warmPaths, fmt.Sprintf("/library/metadata/%d", core.MovieKey(10000+i)))
	}
	for i := int64(1); i <= 20; i++ {
		warmPaths = append(warmPaths, fmt.Sprintf("/library/metadata/%d", core.ShowKey(20000+i)))
	}
	h := profiles["web"].Headers.Clone()
	h.Set("Accept", "application/json")
	h.Set("X-Plex-Client-Identifier", "parity-owner")
	for _, path := range warmPaths {
		req := protocol.Request{Method: http.MethodGet, Path: path, Headers: map[string]http.Header{"web-json": h}}
		if _, err := strictFetch(ctx, client, base, "parity-owner", req, "web", nil, true); err != nil {
			return result, fmt.Errorf("warm artwork %s: %w", path, err)
		}
	}
	for _, path := range warmPaths {
		req := protocol.Request{Method: http.MethodGet, Path: path, Headers: map[string]http.Header{"web-json": h}}
		deadline := time.Now().Add(30 * time.Second)
		for {
			resp, err := strictFetch(ctx, client, base, "parity-owner", req, "web", nil, true)
			if err != nil || resp.Status != http.StatusOK {
				return result, fmt.Errorf("warm artwork %s: status=%d error=%v", path, resp.Status, err)
			}
			if bytes.Contains(resp.Body, []byte(`"UltraBlurColors"`)) {
				break
			}
			if time.Now().After(deadline) {
				if e := fixtureDrift(ctx, fmt.Errorf("warm artwork %s: colors missing", path)); e != nil {
					return result, e
				}
			}
			select {
			case <-ctx.Done():
				return result, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	// Seeding's metadata reads start warm probes and only wait 100ms. Drain
	// every pending probe before the corpus reads so both servers render the
	// probed facts. This response is not part of the corpus.
	if err := settleWarmProbes(ctx, client, base, profiles["web"].Headers); err != nil {
		return result, err
	}
	viewerIDs := map[string]map[string]string{}
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		h := profiles["web"].Headers.Clone()
		h.Set("X-Plex-Client-Identifier", "parity-"+viewer)
		h.Set("Accept", "application/xml")
		q := protocol.Request{Method: http.MethodGet, Path: "/playlists", Headers: map[string]http.Header{"web": h}}
		resp, err := strictFetch(ctx, client, base, "parity-"+viewer, q, "web", nil, false)
		if err != nil || resp.Status != http.StatusOK {
			return result, fmt.Errorf("%s playlist discovery: status=%d error=%v", viewer, resp.Status, err)
		}
		var listing struct {
			Playlists []struct {
				Key string `xml:"ratingKey,attr"`
			} `xml:"Playlist"`
		}
		if err = xml.Unmarshal(resp.Body, &listing); err != nil || len(listing.Playlists) == 0 || listing.Playlists[0].Key == "" {
			return result, fmt.Errorf("%s missing playlist fixture: %v", viewer, err)
		}
		vars := map[string]string{}
		for k, v := range ids.Values {
			vars[k] = v
		}
		vars["playlistKey"] = listing.Playlists[0].Key
		viewerIDs[viewer] = vars
	}
	// Probe every playable fixture title before the read pass. Both servers
	// then render those facts, and a later warm-up finds the entry already
	// recorded. These responses are not part of the corpus.
	if err := probeFixtureMedia(ctx, client, base, profiles["web"].Headers); err != nil {
		return result, err
	}
	// The synchronous probe publishes facts before it returns. Drain anything
	// still in flight so the first corpus read does not wait on that work.
	if err := settleWarmProbes(ctx, client, base, profiles["web"].Headers); err != nil {
		return result, err
	}
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			for _, jsonMode := range []bool{false, true} {
				for _, probe := range protocol.Corpus() {
					probe.Path = strings.ReplaceAll(probe.Path, "query=burbs", "query=fixture")
					h := profiles[name].Headers.Clone()
					h.Set("X-Plex-Client-Identifier", "parity-"+viewer)
					if jsonMode {
						h.Set("Accept", "application/json")
					} else {
						h.Set("Accept", "application/xml")
					}
					probe.Headers = map[string]http.Header{name: h, name + "-json": h}
					response, err := strictFetch(ctx, client, base, "parity-"+viewer, probe, name, viewerIDs[viewer], jsonMode)
					if err != nil {
						return result, fmt.Errorf("%s %s: %w", viewer, probe.Path, err)
					}
					if len(response.Body) >= 16<<20 {
						if e := fixtureDrift(ctx, fmt.Errorf("response at corpus size limit: %s %s", viewer, probe.Path)); e != nil {
							return result, e
						}
					}
					result.captures = append(result.captures, capture{viewer, name, probe.Path, jsonMode, response})
				}
			}
		}
	}
	// Detail reads inside the corpus start more probes. Drain them before the
	// next browse read.
	if err := settleWarmProbes(ctx, client, base, profiles["web"].Headers); err != nil {
		return result, err
	}
	// Cover further browse routes after the original probes, preserving their
	// recorded order. Missing owner data is an invalid fixture.
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			for _, jsonMode := range []bool{false, true} {
				for _, path := range browsingPaths() {
					h := profiles[name].Headers.Clone()
					h.Set("X-Plex-Client-Identifier", "parity-"+viewer)
					if jsonMode {
						h.Set("Accept", "application/json")
					} else {
						h.Set("Accept", "application/xml")
					}
					probe := protocol.Request{Method: http.MethodGet, Path: path, Headers: map[string]http.Header{name: h, name + "-json": h}}
					resp, err := strictFetch(ctx, client, base, "parity-"+viewer, probe, name, viewerIDs[viewer], jsonMode)
					if err != nil {
						return result, fmt.Errorf("browse %s %s: %w", viewer, path, err)
					}
					if viewer == "owner" && strings.HasPrefix(path, "/tv.plex.providers.epg.xmltv:1/grid?") && !bytes.Contains(resp.Body, []byte("Fixture Movie")) {
						if err := fixtureDrift(ctx, fmt.Errorf("live TV grid missing fixture programs: %s", resp.Body)); err != nil {
							return result, err
						}
					}
					if strings.HasPrefix(path, "/hubs/items") && (resp.Status != http.StatusOK || !bytes.Contains(resp.Body, []byte("Fixture Movie 020"))) {
						if err := fixtureDrift(ctx, fmt.Errorf("%s %s missing continue shelf: status=%d body=%s", viewer, path, resp.Status, resp.Body)); err != nil {
							return result, err
						}
					}
					if viewer == "owner" && ((browsingRefusal(path) && resp.Status != http.StatusBadRequest) || (!browsingRefusal(path) && (resp.Status < 200 || resp.Status >= 300))) {
						if err := fixtureDrift(ctx, fmt.Errorf("browse fixture %s returned %d", path, resp.Status)); err != nil {
							return result, err
						}
					}
					if len(resp.Body) >= 16<<20 {
						if e := fixtureDrift(ctx, fmt.Errorf("response at corpus size limit: %s %s", viewer, path)); e != nil {
							return result, e
						}
					}
					result.captures = append(result.captures, capture{viewer, name, path, jsonMode, resp})
				}
			}
		}
	}
	if os.Getenv("ETHER_PARITY_ATTRIBUTION") != "1" {
		for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
			for _, name := range names {
				for _, path := range imagePaths() {
					h := profiles[name].Headers.Clone()
					h.Set("X-Plex-Client-Identifier", "parity-"+viewer)
					req := protocol.Request{Method: http.MethodGet, Path: path, Headers: map[string]http.Header{name: h}}
					resp, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, viewerIDs[viewer], false)
					if err != nil {
						return result, fmt.Errorf("image %s %s: %w", viewer, path, err)
					}
					if viewer == "owner" && (resp.Status != http.StatusOK || len(resp.Body) == 0 || !strings.HasPrefix(resp.Headers.Get("Content-Type"), "image/")) {
						if e := fixtureDrift(ctx, fmt.Errorf("image fixture %s failed: status=%d content-type=%s bytes=%d", path, resp.Status, resp.Headers.Get("Content-Type"), len(resp.Body))); e != nil {
							return result, e
						}
					}
					result.captures = append(result.captures, capture{viewer, name, "image:" + path, false, resp})
				}
			}
		}
	}
	if os.Getenv("ETHER_PARITY_ATTRIBUTION") != "1" {
		// UltraBlur is produced asynchronously. Poll until real colors exist, then
		// retain the complete metadata response for every viewer and client.
		for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
			for _, name := range names {
				for _, key := range []string{"movieKey", "showKey"} {
					if (viewer == "teen" || viewer == "child") && key == "showKey" {
						continue
					} // teen lacks the TV section; child cannot view this show
					h := profiles[name].Headers.Clone()
					h.Set("X-Plex-Client-Identifier", "parity-"+viewer)
					h.Set("Accept", "application/json")
					path := "/library/metadata/{{" + key + "}}"
					req := protocol.Request{Method: http.MethodGet, Path: path, Headers: map[string]http.Header{name + "-json": h}}
					deadline := time.Now().Add(15 * time.Second)
					for {
						resp, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, viewerIDs[viewer], true)
						if err != nil {
							return result, err
						}
						if resp.Status != http.StatusOK {
							if err := fixtureDrift(ctx, fmt.Errorf("ultrablur %s %s returned %d", viewer, key, resp.Status)); err != nil {
								return result, err
							}
						}
						if bytes.Contains(resp.Body, []byte(`"UltraBlurColors"`)) {
							result.captures = append(result.captures, capture{viewer, name, "ultrablur:" + path, true, resp})
							break
						}
						if time.Now().After(deadline) {
							if e := fixtureDrift(ctx, fmt.Errorf("ultrablur colors missing for %s %s", viewer, key)); e != nil {
								return result, e
							}
						}
						select {
						case <-ctx.Done():
							return result, ctx.Err()
						case <-time.After(100 * time.Millisecond):
						}
					}
				}
			}
		}
	}
	// Mutations are replayed only after the read-only probes, keeping the
	// initial response signatures independent of mutation ordering.
	// Ether deliberately has no bundled resources; this registered wildcard
	// route always returns 404, so assert that contract rather than a fixture ID.
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			h := profiles[name].Headers.Clone()
			h.Set("X-Plex-Client-Identifier", "parity-"+viewer)
			request := protocol.Request{Method: http.MethodGet, Path: "/:/resources/fixture", Headers: map[string]http.Header{name: h}}
			response, err := strictFetch(ctx, client, base, "parity-"+viewer, request, name, nil, false)
			if err != nil || response.Status != http.StatusNotFound {
				return result, fmt.Errorf("resource route: status=%d error=%v", response.Status, err)
			}
			result.captures = append(result.captures, capture{viewer, name, request.Path, false, response})
		}
	}
	ownerHeaders := profiles["web"].Headers.Clone()
	ownerHeaders.Set("Accept", "application/xml")
	ownerHeaders.Set("X-Plex-Client-Identifier", "parity-owner")
	gridReq := protocol.Request{Method: http.MethodGet, Path: "/tv.plex.providers.epg.xmltv:1/grid?beginsAt=1792324800&endsAt=1792328400", Headers: map[string]http.Header{"web": ownerHeaders}}
	grid, err := strictFetch(ctx, client, base, "parity-owner", gridReq, "web", nil, false)
	var guide struct {
		Videos []struct {
			Key string `xml:"ratingKey,attr"`
		} `xml:"Video"`
	}
	if err != nil || grid.Status != http.StatusOK || xml.Unmarshal(grid.Body, &guide) != nil || len(guide.Videos) == 0 || guide.Videos[0].Key == "" {
		if e := fixtureDrift(ctx, fmt.Errorf("live programme discovery: status=%d error=%v body=%s", grid.Status, err, grid.Body)); e != nil {
			return result, e
		}
	}
	result.ids["programmeKey"] = guide.Videos[0].Key
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			h := profiles[name].Headers.Clone()
			h.Set("X-Plex-Client-Identifier", "parity-"+viewer)
			h.Set("Accept", "application/xml")
			req := protocol.Request{Method: http.MethodGet, Path: "/tv.plex.providers.epg.xmltv:1/metadata/" + url.PathEscape(guide.Videos[0].Key), Headers: map[string]http.Header{name: h}}
			response, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, nil, false)
			if err != nil || (viewer == "owner" && response.Status != http.StatusOK) {
				return result, fmt.Errorf("%s %s live programme: status=%d error=%v", viewer, name, response.Status, err)
			}
			result.captures = append(result.captures, capture{viewer, name, "livetv:programme", false, response})
		}
	}
	sequence := []string{
		"/:/timeline?ratingKey={{movieKey}}&key=%2Flibrary%2Fmetadata%2F{{movieKey}}&state=playing&time=1200000&duration=5400000",
		"/hubs/continueWatching", "/library/onDeck", "/hubs",
		"/:/timeline?ratingKey={{movieKey}}&key=%2Flibrary%2Fmetadata%2F{{movieKey}}&state=paused&time=1250000&duration=5400000",
		"/hubs/continueWatching", "/library/onDeck", "/hubs",
		"/:/scrobble?identifier=com.plexapp.plugins.library&key={{episodeKey}}",
		"/library/onDeck", "/hubs",
		"/:/timeline?ratingKey={{movieKey}}&key=%2Flibrary%2Fmetadata%2F{{movieKey}}&state=stopped&time=1300000&duration=5400000",
		"/hubs/continueWatching", "/library/onDeck", "/hubs",
		"/:/progress?key={{movieKey}}&state=paused&time=900000",
		"/hubs/continueWatching",
		"/:/rate?key={{movieKey}}&rating=8", "/library/metadata/{{movieKey}}",
		"/:/unscrobble?key={{movieKey}}", "/library/onDeck",
		"/actions/removeFromContinueWatching?key={{movieKey}}", "/hubs/continueWatching", "/hubs",
	}
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			for _, path := range sequence {
				if viewer == "teen" || viewer == "child" {
					path = strings.ReplaceAll(path, "{{episodeKey}}", "{{movieKey}}")
				}
				h := profiles[name].Headers.Clone()
				h.Set("X-Plex-Client-Identifier", "parity-"+viewer)
				h.Set("Accept", "application/json")
				probe := protocol.Request{Method: http.MethodGet, Path: path, Headers: map[string]http.Header{name: h, name + "-json": h}}
				response, err := strictFetch(ctx, client, base, "parity-"+viewer, probe, name, viewerIDs[viewer], true)
				if err != nil {
					return result, fmt.Errorf("mutation %s %s: %w", viewer, path, err)
				}
				if response.Status < 200 || response.Status >= 300 {
					if err := fixtureDrift(ctx, fmt.Errorf("mutation %s %s returned %d", viewer, path, response.Status)); err != nil {
						return result, err
					}
				}
				if len(response.Body) >= 16<<20 {
					if e := fixtureDrift(ctx, fmt.Errorf("response at corpus size limit: %s %s", viewer, path)); e != nil {
						return result, e
					}
				}
				result.captures = append(result.captures, capture{viewer, name, "sequence:" + path, true, response})
				if corpusMutation(path) {
					if err := settleWarmProbes(ctx, client, base, h); err != nil {
						return result, err
					}
				}
			}
		}
	}
	// Create queues through Plex and use the returned ID; a fabricated queue
	// identifier would only exercise the not-found handler.
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			h := profiles[name].Headers.Clone()
			h.Set("X-Plex-Client-Identifier", "parity-"+viewer)
			h.Set("Accept", "application/xml")
			path := "/playQueues?type=video&uri=" + url.QueryEscape("/library/metadata/") + "{{movieKey}}"
			req := protocol.Request{Method: http.MethodPost, Path: path, Headers: map[string]http.Header{name: h}}
			created, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, viewerIDs[viewer], false)
			var queue struct {
				ID string `xml:"playQueueID,attr"`
			}
			if err != nil || created.Status != http.StatusOK || xml.Unmarshal(created.Body, &queue) != nil || queue.ID == "" {
				if e := fixtureDrift(ctx, fmt.Errorf("%s %s play queue fixture missing: status=%d error=%v body=%s", viewer, name, created.Status, err, created.Body)); e != nil {
					return result, e
				}
			}
			result.captures = append(result.captures, capture{viewer, name, "queue:create", false, created})
			if err := settleWarmProbes(ctx, client, base, h); err != nil {
				return result, err
			}
			for _, jsonMode := range []bool{false, true} {
				if jsonMode {
					h.Set("Accept", "application/json")
				} else {
					h.Set("Accept", "application/xml")
				}
				req.Method, req.Path, req.Headers = http.MethodGet, "/playQueues/"+queue.ID, map[string]http.Header{name: h, name + "-json": h}
				response, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, nil, jsonMode)
				if err != nil || response.Status != http.StatusOK {
					return result, fmt.Errorf("%s %s play queue read: status=%d error=%v", viewer, name, response.Status, err)
				}
				result.captures = append(result.captures, capture{viewer, name, "queue:read", jsonMode, response})
			}
		}
	}
	// Each start uses its own client/session and is explicitly stopped before
	// the next mode. Successful HLS manifests are required, not error pages.
	if os.Getenv("ETHER_PARITY_ATTRIBUTION") != "1" {
		h := profiles["web"].Headers.Clone()
		h.Set("X-Plex-Client-Identifier", "parity-owner-debrid")
		h.Set("X-Plex-Session-Identifier", "parity-owner-debrid")
		h.Set("Accept", "application/xml")
		key := fmt.Sprint(core.MovieKey(10002))
		meta := protocol.Request{Method: http.MethodGet, Path: "/library/metadata/" + key, Headers: map[string]http.Header{"web": h}}
		response, err := strictFetch(ctx, client, base, "parity-owner", meta, "web", nil, false)
		if err != nil || response.Status != http.StatusOK || !bytes.Contains(response.Body, []byte("Fixture Movie 002")) {
			return result, fmt.Errorf("debrid fixture metadata missing: status=%d error=%v", response.Status, err)
		}
		path := "/video/:/transcode/universal/decision?path=%2Flibrary%2Fmetadata%2F" + key + "&hasMDE=1&protocol=hls&session=parity-owner-debrid&directPlay=1&directStream=1"
		request := protocol.Request{Method: http.MethodGet, Path: path, Headers: map[string]http.Header{"web": h}}
		response, err = strictFetch(ctx, client, base, "parity-owner", request, "web", nil, false)
		if err != nil || response.Status != http.StatusOK || requireDecision(response.Body, "direct") != nil {
			if e := fixtureDrift(ctx, fmt.Errorf("debrid HTTP direct play decision failed: status=%d error=%v body=%s", response.Status, err, response.Body)); e != nil {
				return result, e
			}
		}
		result.captures = append(result.captures, capture{"owner", "web", "playback:debrid-http:" + path, false, response})
		h.Set("Range", "bytes=0-4095")
		request.Path = fmt.Sprintf("/library/parts/%s/%d/file.mp4", key, fixtureNow.Unix())
		response, err = strictFetch(ctx, client, base, "parity-owner", request, "web", nil, false)
		if err != nil || response.Status != http.StatusPartialContent || len(response.Body) == 0 {
			return result, fmt.Errorf("debrid HTTP direct start failed: status=%d error=%v", response.Status, err)
		}
		result.captures = append(result.captures, capture{"owner", "web", "playback:debrid-http:bytes", false, response})
		h.Del("Range")
		request.Path = "/video/:/transcode/universal/stop?session=parity-owner-debrid"
		response, err = strictFetch(ctx, client, base, "parity-owner", request, "web", nil, false)
		if err != nil || response.Status != http.StatusOK {
			return result, fmt.Errorf("debrid HTTP stop failed: status=%d error=%v", response.Status, err)
		}
		result.captures = append(result.captures, capture{"owner", "web", "playback:debrid-http:stop", false, response})
	}
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			id := "parity-" + viewer + "-" + name
			h := profiles[name].Headers.Clone()
			h.Set("X-Plex-Client-Identifier", id)
			h.Set("X-Plex-Session-Identifier", id)
			h.Set("Accept", "application/xml")
			directSession := id + "-direct"
			directDecisionPath := "/video/:/transcode/universal/decision?path=%2Flibrary%2Fmetadata%2F{{movieKey}}&protocol=http&session=" + directSession + "&directPlay=1&directStream=1"
			directDecisionReq := protocol.Request{Method: http.MethodGet, Path: directDecisionPath, Headers: map[string]http.Header{name: h}}
			directDecision, err := strictFetch(ctx, client, base, "parity-"+viewer, directDecisionReq, name, viewerIDs[viewer], false)
			if err != nil || directDecision.Status != http.StatusOK {
				return result, fmt.Errorf("%s %s direct decision status %d: %v", viewer, name, directDecision.Status, err)
			}
			if err = requireDecision(directDecision.Body, "direct"); err != nil {
				return result, fmt.Errorf("%s %s: %w: %s", viewer, name, err, directDecision.Body)
			}
			result.captures = append(result.captures, capture{viewer, name, "playback:" + directDecisionPath, false, directDecision})
			h.Set("Range", "bytes=0-4095")
			directPath := fmt.Sprintf("/library/parts/{{movieKey}}/%d/file.mp4", fixtureNow.Unix())
			directReq := protocol.Request{Method: http.MethodGet, Path: directPath, Headers: map[string]http.Header{name: h}}
			direct, err := strictFetch(ctx, client, base, "parity-"+viewer, directReq, name, viewerIDs[viewer], false)
			if err != nil || direct.Status != http.StatusPartialContent || len(direct.Body) != 4096 {
				return result, fmt.Errorf("%s %s direct playback failed: status=%d bytes=%d error=%v", viewer, name, direct.Status, len(direct.Body), err)
			}
			result.captures = append(result.captures, capture{viewer, name, "playback:" + directPath, false, direct})
			directReq.Path = "/library/parts/{{movieKey}}/file.mp4"
			shortPart, err := strictFetch(ctx, client, base, "parity-"+viewer, directReq, name, viewerIDs[viewer], false)
			if err != nil || shortPart.Status != http.StatusPartialContent || len(shortPart.Body) != 4096 {
				return result, fmt.Errorf("%s %s short direct part failed: status=%d bytes=%d error=%v", viewer, name, shortPart.Status, len(shortPart.Body), err)
			}
			result.captures = append(result.captures, capture{viewer, name, "playback:short-part", false, shortPart})
			h.Del("Range")
			directStopPath := "/video/:/transcode/universal/stop?session=" + directSession
			directReq.Path = directStopPath
			stopped, err := strictFetch(ctx, client, base, "parity-"+viewer, directReq, name, viewerIDs[viewer], false)
			if err != nil || stopped.Status != http.StatusOK {
				return result, fmt.Errorf("%s %s direct stop: status=%d error=%v", viewer, name, stopped.Status, err)
			}
			result.captures = append(result.captures, capture{viewer, name, "playback:" + directStopPath, false, stopped})
			for _, mode := range []struct{ name, query string }{{"remux", "directPlay=0&directStream=1"}, {"transcode", "directPlay=0&directStream=0"}} {
				session := id + "-" + mode.name
				h.Set("X-Plex-Session-Identifier", session)
				decisionPath := "/video/:/transcode/universal/decision?path=%2Flibrary%2Fmetadata%2F{{movieKey}}&protocol=hls&session=" + session + "&" + mode.query
				h.Set("Accept", "application/xml")
				decisionReq := protocol.Request{Method: http.MethodGet, Path: decisionPath, Headers: map[string]http.Header{name: h}}
				decision, err := strictFetch(ctx, client, base, "parity-"+viewer, decisionReq, name, viewerIDs[viewer], false)
				if err != nil || decision.Status != http.StatusOK {
					return result, fmt.Errorf("%s %s %s decision status %d: %v", viewer, name, mode.name, decision.Status, err)
				}
				if err = requireDecision(decision.Body, mode.name); err != nil {
					return result, fmt.Errorf("%s %s: %w: %s", viewer, name, err, decision.Body)
				}
				result.captures = append(result.captures, capture{viewer, name, "playback:" + decisionPath, false, decision})
				path := "/video/:/transcode/universal/start.m3u8?path=%2Flibrary%2Fmetadata%2F{{movieKey}}&protocol=hls&session=" + session + "&" + mode.query
				h.Set("Accept", "application/vnd.apple.mpegurl")
				req := protocol.Request{Method: http.MethodGet, Path: path, Headers: map[string]http.Header{name: h}}
				response, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, viewerIDs[viewer], false)
				if err != nil || response.Status != http.StatusOK || !bytes.HasPrefix(response.Body, []byte("#EXTM3U")) {
					if e := fixtureDrift(ctx, fmt.Errorf("%s %s %s start failed: status=%d error=%v body=%q", viewer, name, mode.name, response.Status, err, response.Body)); e != nil {
						return result, e
					}
				}
				result.captures = append(result.captures, capture{viewer, name, "playback:" + path, false, response})
				// Follow the server-generated stream grant; never invent an ID.
				var uri string
				for _, line := range strings.Split(string(response.Body), "\n") {
					if line != "" && !strings.HasPrefix(line, "#") {
						uri = line
						break
					}
				}
				if uri == "" {
					if e := fixtureDrift(ctx, fmt.Errorf("%s %s missing HLS media URI", viewer, name)); e != nil {
						return result, e
					}
				}
				playlistPath := "/video/:/transcode/universal/" + uri
				req.Path = playlistPath
				playlist, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, viewerIDs[viewer], false)
				if err != nil || playlist.Status != http.StatusOK || !bytes.HasPrefix(playlist.Body, []byte("#EXTM3U")) {
					return result, fmt.Errorf("%s %s media playlist failed: %d %v", viewer, name, playlist.Status, err)
				}
				result.captures = append(result.captures, capture{viewer, name, "playback:media-playlist:" + mode.name, false, playlist})
				segmentURI := ""
				for _, line := range strings.Split(string(playlist.Body), "\n") {
					if line != "" && !strings.HasPrefix(line, "#") {
						segmentURI = line
						break
					}
				}
				if segmentURI == "" {
					if e := fixtureDrift(ctx, fmt.Errorf("%s %s %s playlist has no segment", viewer, name, mode.name)); e != nil {
						return result, e
					}
				}
				playlistURL, err := url.Parse(playlistPath)
				if err != nil {
					return result, err
				}
				segmentURL, err := url.Parse(segmentURI)
				if err != nil {
					return result, err
				}
				resolved := playlistURL.ResolveReference(segmentURL)
				if resolved.IsAbs() || resolved.Host != "" {
					if e := fixtureDrift(ctx, fmt.Errorf("external HLS segment URL %q", segmentURI)); e != nil {
						return result, e
					}
				}
				req.Path = resolved.String()
				segment, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, viewerIDs[viewer], false)
				if err != nil || segment.Status != http.StatusOK || len(segment.Body) == 0 {
					return result, fmt.Errorf("%s %s %s segment failed: status=%d bytes=%d error=%v", viewer, name, mode.name, segment.Status, len(segment.Body), err)
				}
				result.captures = append(result.captures, capture{viewer, name, "playback:segment:" + mode.name, false, segment})
				seek, gonePath, err := seekAndReconnect(ctx, client, base, viewer, name, mode.name, path, playlistPath, h, viewerIDs[viewer])
				if err != nil {
					return result, err
				}
				result.captures = append(result.captures, seek...)
				ping := "/video/:/transcode/universal/ping?session=" + session
				req.Path = ping
				response, err = strictFetch(ctx, client, base, "parity-"+viewer, req, name, viewerIDs[viewer], false)
				if err != nil || response.Status != http.StatusOK {
					return result, fmt.Errorf("%s %s %s ping failed: status=%d error=%v", viewer, name, mode.name, response.Status, err)
				}
				result.captures = append(result.captures, capture{viewer, name, "playback:" + ping, false, response})
				lifecycle, err := timelineLifecycle(ctx, client, base, viewer, name, "hls-"+mode.name, session, gonePath, h, viewerIDs[viewer])
				if err != nil {
					return result, err
				}
				result.captures = append(result.captures, lifecycle...)
				stop := "/video/:/transcode/universal/stop?session=" + session
				req.Path = stop
				response, err = strictFetch(ctx, client, base, "parity-"+viewer, req, name, viewerIDs[viewer], false)
				if err != nil || response.Status != http.StatusOK {
					return result, fmt.Errorf("%s %s %s stop failed: status=%d error=%v", viewer, name, mode.name, response.Status, err)
				}
				result.captures = append(result.captures, capture{viewer, name, "playback:" + stop, false, response})
			}
			dashSession := id + "-dash"
			h.Set("X-Plex-Session-Identifier", dashSession)
			dashDecisionPath := "/video/:/transcode/universal/decision?path=%2Flibrary%2Fmetadata%2F{{movieKey}}&protocol=dash&session=" + dashSession + "&directPlay=0&directStream=1"
			h.Set("Accept", "application/xml")
			dashDecisionReq := protocol.Request{Method: http.MethodGet, Path: dashDecisionPath, Headers: map[string]http.Header{name: h}}
			dashDecision, err := strictFetch(ctx, client, base, "parity-"+viewer, dashDecisionReq, name, viewerIDs[viewer], false)
			if err != nil || dashDecision.Status != http.StatusOK || requireDecision(dashDecision.Body, "remux") != nil {
				if e := fixtureDrift(ctx, fmt.Errorf("%s %s DASH decision: status=%d error=%v body=%s", viewer, name, dashDecision.Status, err, dashDecision.Body)); e != nil {
					return result, e
				}
			}
			result.captures = append(result.captures, capture{viewer, name, "playback:dash:decision", false, dashDecision})
			dashPath := "/video/:/transcode/universal/start.mpd?path=%2Flibrary%2Fmetadata%2F{{movieKey}}&protocol=dash&session=" + dashSession + "&directPlay=0&directStream=1"
			h.Set("Accept", "application/dash+xml")
			dashReq := protocol.Request{Method: http.MethodGet, Path: dashPath, Headers: map[string]http.Header{name: h}}
			mpd, err := strictFetch(ctx, client, base, "parity-"+viewer, dashReq, name, viewerIDs[viewer], false)
			if err != nil || mpd.Status != http.StatusOK || !bytes.Contains(mpd.Body, []byte("<MPD")) {
				if e := fixtureDrift(ctx, fmt.Errorf("%s %s DASH start: status=%d error=%v body=%s", viewer, name, mpd.Status, err, mpd.Body)); e != nil {
					return result, e
				}
			}
			result.captures = append(result.captures, capture{viewer, name, "playback:dash:manifest", false, mpd})
			for _, part := range []string{"header", "0.m4s"} {
				dashReq.Path = "/video/:/transcode/universal/session/" + dashSession + "/0/" + part
				response, err := strictFetch(ctx, client, base, "parity-"+viewer, dashReq, name, viewerIDs[viewer], false)
				if err != nil || response.Status != http.StatusOK || len(response.Body) == 0 {
					return result, fmt.Errorf("%s %s DASH %s: status=%d error=%v", viewer, name, part, response.Status, err)
				}
				result.captures = append(result.captures, capture{viewer, name, "playback:dash:" + part, false, response})
			}
			dashReq.Path = "/video/:/transcode/universal/ping?session=" + dashSession
			pinged, err := strictFetch(ctx, client, base, "parity-"+viewer, dashReq, name, viewerIDs[viewer], false)
			if err != nil || pinged.Status != http.StatusOK {
				return result, fmt.Errorf("%s %s DASH ping: status=%d error=%v", viewer, name, pinged.Status, err)
			}
			result.captures = append(result.captures, capture{viewer, name, "playback:dash:ping", false, pinged})
			lifecycle, err := timelineLifecycle(ctx, client, base, viewer, name, "dash", dashSession, "/video/:/transcode/universal/session/"+dashSession+"/0/0.m4s", h, viewerIDs[viewer])
			if err != nil {
				return result, err
			}
			result.captures = append(result.captures, lifecycle...)
			dashReq.Path = "/video/:/transcode/universal/stop?session=" + dashSession
			stopped, err = strictFetch(ctx, client, base, "parity-"+viewer, dashReq, name, viewerIDs[viewer], false)
			if err != nil || stopped.Status != http.StatusOK {
				return result, fmt.Errorf("%s %s DASH stop: status=%d error=%v", viewer, name, stopped.Status, err)
			}
			result.captures = append(result.captures, capture{viewer, name, "playback:dash:stop", false, stopped})
		}
	}
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			tracks, err := trackIdentity(ctx, client, base, viewer, name, profiles[name].Headers)
			if err != nil {
				return result, err
			}
			result.captures = append(result.captures, tracks...)
		}
	}
	// Termination requires an actual tracked playback, not a made-up session.
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			for i, endpoint := range []string{"/status/sessions/terminate", "/status/sessions/terminate/player"} {
				id := fmt.Sprintf("parity-%s-%s-terminate-%d", viewer, name, i)
				h := profiles[name].Headers.Clone()
				h.Set("X-Plex-Client-Identifier", "parity-"+viewer+"-"+name)
				h.Set("X-Plex-Session-Identifier", id)
				h.Set("Accept", "application/json")
				req := protocol.Request{Method: http.MethodGet, Path: "/:/timeline?ratingKey={{movieKey}}&state=playing&time=1000&duration=5400000", Headers: map[string]http.Header{name + "-json": h}}
				started, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, viewerIDs[viewer], true)
				if err != nil || started.Status != http.StatusOK {
					return result, fmt.Errorf("%s %s terminate setup: status=%d error=%v", viewer, name, started.Status, err)
				}
				result.captures = append(result.captures, capture{viewer, name, "termination:timeline-start", true, started})
				req.Path = endpoint + "?sessionId=" + url.QueryEscape(id)
				response, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, nil, true)
				want := http.StatusForbidden
				if viewer == "owner" {
					want = http.StatusOK
				}
				if err != nil || response.Status != want {
					return result, fmt.Errorf("%s %s %s: status=%d want=%d error=%v", viewer, name, endpoint, response.Status, want, err)
				}
				result.captures = append(result.captures, capture{viewer, name, "termination:" + endpoint, true, response})
				req.Path = "/:/timeline?ratingKey={{movieKey}}&state=stopped&time=1000&duration=5400000"
				stopped, err := strictFetch(ctx, client, base, "parity-"+viewer, req, name, viewerIDs[viewer], true)
				if err != nil || stopped.Status != http.StatusOK {
					return result, fmt.Errorf("%s %s termination stop: status=%d error=%v", viewer, name, stopped.Status, err)
				}
				result.captures = append(result.captures, capture{viewer, name, "termination:timeline-stop", true, stopped})
			}
		}
	}
	isolated, err := collidingClientSessions(ctx, client, base, profiles["web"].Headers, viewerIDs)
	if err != nil {
		return result, err
	}
	result.captures = append(result.captures, isolated...)
	infuse, err := infuseDirectResume(ctx, client, base, profiles["appletv"].Headers, viewerIDs["owner"])
	if err != nil {
		return result, err
	}
	result.captures = append(result.captures, infuse...)
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			events, err := notificationCapture(ctx, client, base, viewer, name, viewerIDs[viewer]["movieKey"], profiles[name].Headers)
			if err != nil {
				return result, fmt.Errorf("%s %s notifications: %w", viewer, name, err)
			}
			result.captures = append(result.captures, events...)
		}
	}
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			captures, err := liveTVCapture(ctx, client, base, viewer, name, profiles[name].Headers)
			if err != nil {
				return result, fmt.Errorf("%s %s live TV: %w", viewer, name, err)
			}
			result.captures = append(result.captures, captures...)
		}
	}
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			captures, err := downloadCapture(ctx, client, base, viewer, name, ids.Values["movieKey"], profiles[name].Headers)
			if err != nil {
				return result, fmt.Errorf("%s %s downloads: %w", viewer, name, err)
			}
			result.captures = append(result.captures, captures...)
		}
	}
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			captures, err := trickplayCapture(ctx, client, base, viewer, name, ids.Values["movieKey"], profiles[name].Headers)
			if err != nil {
				return result, fmt.Errorf("%s %s trickplay: %w", viewer, name, err)
			}
			result.captures = append(result.captures, captures...)
		}
	}
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		for _, name := range names {
			captures, err := iptvCapture(ctx, client, base, viewer, name, profiles[name].Headers)
			if err != nil {
				return result, fmt.Errorf("%s %s IPTV: %w", viewer, name, err)
			}
			result.captures = append(result.captures, captures...)
		}
	}
	return result, nil
}
func diffTranscripts(a, b transcript, out io.Writer) (int, error) {
	if !reflect.DeepEqual(a.ids, b.ids) {
		return 0, fmt.Errorf("fixture discovery differs: baseline %v candidate %v", a.ids, b.ids)
	}
	if len(a.captures) != len(b.captures) {
		return 0, fmt.Errorf("capture counts differ: %d and %d", len(a.captures), len(b.captures))
	}
	n := 0
	for i, x := range a.captures {
		y := b.captures[i]
		if x.viewer != y.viewer || x.client != y.client || x.path != y.path || x.json != y.json {
			return n, fmt.Errorf("corpus order mismatch at %d", i)
		}
		if x.response.Status != y.response.Status || !bytes.Equal(normalizeCaptureBody(x), normalizeCaptureBody(y)) || !reflect.DeepEqual(normalizeCaptureHeaders(x), normalizeCaptureHeaders(y)) {
			noise, err := baselineNondeterministic(x, y)
			if err != nil {
				return n, err
			}
			// Counterfactual evidence must not rely on the known-noise list.
			if os.Getenv("ETHER_PARITY_POLICY_COUNTERFACTUAL") == "1" {
				noise = false
			}
			label := "REGRESSION"
			if noise {
				label = "BASELINE-NONDETERMINISTIC (also on main)"
			} else {
				n++
			}
			fmt.Fprintf(out, "%s ", label)
			fmt.Fprintf(out, "viewer=%s client=%s json=%t route=%s\nbaseline status=%d headers=%v body=%q\ncandidate status=%d headers=%v body=%q\n", x.viewer, x.client, x.json, x.path, x.response.Status, normalizeCaptureHeaders(x), x.response.Body, y.response.Status, normalizeCaptureHeaders(y), y.response.Body)
		}
	}
	return n, nil
}
func compareCorpus(ctx context.Context, baseline, candidate string, out io.Writer) (int, error) {
	a, err := captureCorpus(ctx, baseline)
	if err != nil {
		return 0, fmt.Errorf("baseline: %w", err)
	}
	b, err := captureCorpus(ctx, candidate)
	if err != nil {
		return 0, fmt.Errorf("candidate: %w", err)
	}
	return diffTranscripts(a, b, out)
}

// corpusMutation reports a corpus step that changes playback or library state.
// The following read waits until warm probes that step started have settled.
func corpusMutation(path string) bool {
	return strings.HasPrefix(path, "/:/") || strings.HasPrefix(path, "/actions/")
}

// settleWarmProbes waits until every pending warm probe on this server has
// finished or failed. The response is not captured.
func fixtureProbeKeys() []string {
	keys := make([]string, 0, fixtureMovieCount()+80)
	for i := int64(1); i <= int64(fixtureMovieCount()); i++ {
		keys = append(keys, strconv.FormatInt(int64(core.MovieKey(10000+i)), 10))
	}
	for i := int64(1); i <= 20; i++ {
		show := 20000 + i
		for ep := 1; ep <= 4; ep++ {
			keys = append(keys, strconv.FormatInt(int64(core.EpisodeKey(show, 1, ep)), 10))
		}
	}
	return keys
}

// probeFixtureMedia synchronously probes every movie and episode for each
// viewer. One request per viewer carries the whole key list.
func probeFixtureMedia(ctx context.Context, client *http.Client, base string, headers http.Header) error {
	slow := *client
	slow.Timeout = 15 * time.Minute
	q := url.Values{}
	for _, key := range fixtureProbeKeys() {
		q.Add("ratingKey", key)
	}
	path := "/parity/warm-probe?" + q.Encode()
	for _, viewer := range []string{"owner", "adult", "teen", "child", "friend"} {
		h := headers.Clone()
		h.Set("X-Plex-Client-Identifier", "parity-"+viewer)
		h.Set("Accept", "application/xml")
		req := protocol.Request{Method: http.MethodGet, Path: path, Headers: map[string]http.Header{"web": h}}
		resp, err := strictFetch(ctx, &slow, base, "parity-"+viewer, req, "web", nil, false)
		if err != nil || resp.Status != http.StatusNoContent {
			return fmt.Errorf("%s fixture probe: status=%d error=%v body=%s", viewer, resp.Status, err, resp.Body)
		}
	}
	return nil
}

func settleWarmProbes(ctx context.Context, client *http.Client, base string, headers http.Header) error {
	h := headers.Clone()
	if h.Get("X-Plex-Client-Identifier") == "" {
		h.Set("X-Plex-Client-Identifier", "parity-owner")
	}
	h.Set("Accept", "application/xml")
	req := protocol.Request{Method: http.MethodGet, Path: "/parity/warm-settled", Headers: map[string]http.Header{"web": h}}
	token := "parity-owner"
	if id := h.Get("X-Plex-Client-Identifier"); strings.HasPrefix(id, "parity-") {
		token = id
	}
	resp, err := strictFetch(ctx, client, base, token, req, "web", nil, false)
	if err != nil || resp.Status != http.StatusNoContent {
		return fmt.Errorf("warm settle: status=%d error=%v", resp.Status, err)
	}
	return nil
}
