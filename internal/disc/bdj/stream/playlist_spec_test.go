package stream

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLiveHLSPlaylistMeetsHoldBackMinimums guards the LL-HLS server-control
// values Apple players enforce: HOLD-BACK >= 3 x TARGETDURATION and
// PART-HOLD-BACK >= 3 x PART-TARGET, with every part within PART-TARGET.
func TestLiveHLSPlaylistMeetsHoldBackMinimums(t *testing.T) {
	buf := newLiveHLSBuffer(500*time.Millisecond, 2, 4)
	defer buf.Close()
	srv := httptest.NewServer(buf)
	defer srv.Close()

	buf.SetInit([]byte("ftyp-init-1"))
	now := time.Now()
	for i := 0; i < 6; i++ {
		buf.PublishFragment([]byte("part"), 500*time.Millisecond, now.Add(time.Duration(i)*500*time.Millisecond))
	}
	resp, err := http.Get(srv.URL + "/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	playlist := string(body)

	num := func(re string) float64 {
		t.Helper()
		m := regexp.MustCompile(re).FindStringSubmatch(playlist)
		if m == nil {
			t.Fatalf("playlist lacks %s:\n%s", re, playlist)
		}
		v, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	target := num(`#EXT-X-TARGETDURATION:(\d+)`)
	holdBack := num(`HOLD-BACK=([0-9.]+)\n`)
	partTarget := num(`PART-TARGET=([0-9.]+)`)
	partHoldBack := num(`PART-HOLD-BACK=([0-9.]+)`)
	if holdBack < 3*target {
		t.Fatalf("HOLD-BACK %.3f < 3 x TARGETDURATION %.0f", holdBack, target)
	}
	if partHoldBack < 3*partTarget-0.0005 {
		t.Fatalf("PART-HOLD-BACK %.3f < 3 x PART-TARGET %.3f", partHoldBack, partTarget)
	}
	for _, m := range regexp.MustCompile(`#EXT-X-PART:DURATION=([0-9.]+)`).FindAllStringSubmatch(playlist, -1) {
		d, _ := strconv.ParseFloat(m[1], 64)
		if d > partTarget+0.0005 {
			t.Fatalf("part duration %.3f exceeds PART-TARGET %.3f", d, partTarget)
		}
	}
	for _, tag := range []string{"#EXT-X-INDEPENDENT-SEGMENTS", "CAN-BLOCK-RELOAD=YES", "#EXT-X-MAP:URI="} {
		if !regexp.MustCompile(regexp.QuoteMeta(tag)).MatchString(playlist) {
			t.Fatalf("playlist lacks %s:\n%s", tag, playlist)
		}
	}
}

type playlistSegmentState struct {
	discontinuity bool
	number        uint64
}

type parsedLivePlaylist struct {
	mediaSequence uint64
	segments      map[uint64]playlistSegmentState
}

func parseLivePlaylist(t *testing.T, playlist string) parsedLivePlaylist {
	t.Helper()
	parseUintTag := func(name string) uint64 {
		t.Helper()
		m := regexp.MustCompile(`(?m)^#` + regexp.QuoteMeta(name) + `:(\d+)$`).FindStringSubmatch(playlist)
		if m == nil {
			t.Fatalf("playlist lacks %s:\n%s", name, playlist)
		}
		v, err := strconv.ParseUint(m[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	parseFloat := func(re string) float64 {
		t.Helper()
		m := regexp.MustCompile(re).FindStringSubmatch(playlist)
		if m == nil {
			t.Fatalf("playlist lacks %s:\n%s", re, playlist)
		}
		v, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	target := float64(parseUintTag("EXT-X-TARGETDURATION"))
	holdBack := parseFloat(`(?:^|,)HOLD-BACK=([0-9.]+)`)
	partTarget := parseFloat(`(?m)^#EXT-X-PART-INF:PART-TARGET=([0-9.]+)$`)
	partHoldBack := parseFloat(`PART-HOLD-BACK=([0-9.]+)`)
	if holdBack < 3*target {
		t.Fatalf("HOLD-BACK %.3f < 3 x TARGETDURATION %.3f", holdBack, target)
	}
	if partHoldBack < 3*partTarget-0.0005 {
		t.Fatalf("PART-HOLD-BACK %.3f < 3 x PART-TARGET %.3f", partHoldBack, partTarget)
	}
	for _, m := range regexp.MustCompile(`(?m)^#EXT-X-PART:DURATION=([0-9.]+)`).FindAllStringSubmatch(playlist, -1) {
		d, _ := strconv.ParseFloat(m[1], 64)
		if d > partTarget+0.0005 {
			t.Fatalf("part duration %.3f exceeds PART-TARGET %.3f", d, partTarget)
		}
	}

	result := parsedLivePlaylist{
		mediaSequence: parseUintTag("EXT-X-MEDIA-SEQUENCE"),
		segments:      make(map[uint64]playlistSegmentState),
	}
	discontinuityNumber := parseUintTag("EXT-X-DISCONTINUITY-SEQUENCE")
	nextDiscontinuity := false
	for _, line := range strings.Split(playlist, "\n") {
		if line == "#EXT-X-DISCONTINUITY" {
			nextDiscontinuity = true
			continue
		}
		if !strings.HasPrefix(line, "seg-") || !strings.HasSuffix(line, ".m4s") {
			continue
		}
		msn, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(line, "seg-"), ".m4s"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if nextDiscontinuity {
			discontinuityNumber++
		}
		result.segments[msn] = playlistSegmentState{
			discontinuity: nextDiscontinuity,
			number:        discontinuityNumber,
		}
		nextDiscontinuity = false
	}
	return result
}

func TestLiveHLSColdAttachAndDiscontinuityConsistency(t *testing.T) {
	buf := newLiveHLSBuffer(500*time.Millisecond, 2, 4)
	defer buf.Close()
	srv := httptest.NewServer(buf)
	defer srv.Close()

	type playlistResponse struct {
		status int
		body   string
		err    error
	}
	getAsync := func(path string) <-chan playlistResponse {
		ch := make(chan playlistResponse, 1)
		go func() {
			resp, err := http.Get(srv.URL + path)
			if err != nil {
				ch <- playlistResponse{err: err}
				return
			}
			defer resp.Body.Close()
			body, readErr := io.ReadAll(resp.Body)
			ch <- playlistResponse{status: resp.StatusCode, body: string(body), err: readErr}
		}()
		return ch
	}
	waitResponse := func(ch <-chan playlistResponse) playlistResponse {
		t.Helper()
		select {
		case got := <-ch:
			if got.err != nil {
				t.Fatal(got.err)
			}
			if got.status != http.StatusOK {
				t.Fatalf("playlist status = %d, body %q", got.status, got.body)
			}
			return got
		case <-time.After(2 * time.Second):
			t.Fatal("playlist request timed out")
			return playlistResponse{}
		}
	}
	assertBlocked := func(ch <-chan playlistResponse) {
		t.Helper()
		select {
		case got := <-ch:
			t.Fatalf("cold playlist returned before three complete target durations: %+v", got)
		case <-time.After(30 * time.Millisecond):
		}
	}

	cold := getAsync("/index.m3u8")
	assertBlocked(cold)
	buf.SetInit([]byte("init-1"))
	now := time.Now()
	for segment := 1; segment <= 2; segment++ {
		for part := 0; part < 2; part++ {
			buf.PublishFragment([]byte(fmt.Sprintf("%d-%d", segment, part)), 500*time.Millisecond, now)
		}
	}
	assertBlocked(cold)
	for part := 0; part < 2; part++ {
		buf.PublishFragment([]byte(fmt.Sprintf("3-%d", part)), 500*time.Millisecond, now)
	}

	first := waitResponse(cold)
	parsed := parseLivePlaylist(t, first.body)
	if len(parsed.segments) < initialSegmentCount {
		t.Fatalf("cold playlist has %d complete segments, want at least %d:\n%s", len(parsed.segments), initialSegmentCount, first.body)
	}
	if parsed.segments[1].discontinuity {
		t.Fatalf("stream-start SetInit marked segment 1 discontinuous:\n%s", first.body)
	}

	seen := make(map[uint64]playlistSegmentState)
	lastMediaSequence := uint64(0)
	checkReload := func(body string) {
		t.Helper()
		got := parseLivePlaylist(t, body)
		if got.mediaSequence < lastMediaSequence {
			t.Fatalf("MEDIA-SEQUENCE regressed from %d to %d", lastMediaSequence, got.mediaSequence)
		}
		lastMediaSequence = got.mediaSequence
		for msn, state := range got.segments {
			if previous, ok := seen[msn]; ok && previous != state {
				t.Fatalf("MSN %d discontinuity changed across reloads: got %+v, previously %+v\n%s", msn, state, previous, body)
			}
			seen[msn] = state
		}
	}
	checkReload(first.body)

	blocking := getAsync("/index.m3u8?_HLS_msn=4&_HLS_part=0")
	assertBlocked(blocking)
	buf.PublishFragment([]byte("4-0"), 500*time.Millisecond, now)
	checkReload(waitResponse(blocking).body)
	buf.PublishFragment([]byte("4-1"), 500*time.Millisecond, now)
	checkReload(waitResponse(getAsync("/index.m3u8")).body)

	buf.SetInit([]byte("init-2"))
	for segment := 5; segment <= 9; segment++ {
		for part := 0; part < 2; part++ {
			buf.PublishFragment([]byte(fmt.Sprintf("%d-%d", segment, part)), 500*time.Millisecond, now)
			checkReload(waitResponse(getAsync("/index.m3u8")).body)
		}
	}
	if state, ok := seen[5]; !ok || !state.discontinuity {
		t.Fatalf("init change did not permanently mark MSN 5 discontinuous: %+v", state)
	}
}
