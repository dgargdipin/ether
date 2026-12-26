package livetv

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// stagedIndex publishes exactly what a test tells it to, one run at a time.
type stagedIndex struct {
	fakeBroadcastIndex
	name     string
	segments []transcode.Segment
	formats  map[uint64]transcode.GenerationFormat
	retained int
	ended    bool
}

var stagedGeneration uint64

// run starts a new encoder run at seq and at, and publishes n 2-second segments.
func (i *stagedIndex) run(tag any, seq int64, at time.Time, n, height int) uint64 {
	stagedGeneration++
	id := stagedGeneration
	if i.formats == nil {
		i.formats = map[uint64]transcode.GenerationFormat{}
	}
	i.formats[id] = transcode.GenerationFormat{Codecs: "avc1.640028,mp4a.40.2", Width: height * 16 / 9, Height: height, Bandwidth: height * 5000, Start: at}
	i.publish(tag, id, seq, at, n)
	return id
}
func (i *stagedIndex) publish(tag any, id uint64, seq int64, at time.Time, n int) {
	for k := range n {
		i.segments = append(i.segments, transcode.Segment{Generation: id, Seq: seq + int64(k), Start: at.Add(time.Duration(k) * 2 * time.Second), Duration: 2 * time.Second, PolicyTags: []any{tag}})
	}
}
func (i *stagedIndex) Latest() (transcode.Segment, bool) {
	if len(i.segments) == 0 {
		return transcode.Segment{}, false
	}
	return i.segments[len(i.segments)-1], true
}
func (i *stagedIndex) Window(from, until time.Time) []transcode.Segment {
	var out []transcode.Segment
	for _, s := range i.segments {
		if s.Start.Before(until) && s.Start.Add(s.Duration).After(from) {
			out = append(out, s)
		}
	}
	return out
}
func (i *stagedIndex) Since(seq int64, n int) []transcode.Segment {
	var out []transcode.Segment
	for _, s := range i.segments {
		if s.Seq > seq && len(out) < n {
			out = append(out, s)
		}
	}
	return out
}
func (i *stagedIndex) serve(w http.ResponseWriter, kind string, seq int64) {
	fmt.Fprintf(w, "%s %s %d", i.name, kind, seq)
}
func (i *stagedIndex) ServeTS(w http.ResponseWriter, _ *http.Request, seq int64) {
	i.serve(w, "ts", seq)
}
func (i *stagedIndex) ServeFMP4(w http.ResponseWriter, _ *http.Request, seq int64) {
	i.serve(w, "m4s", seq)
}
func (i *stagedIndex) Generation(id uint64) (transcode.GenerationFormat, bool) {
	f, ok := i.formats[id]
	return f, ok
}
func (i *stagedIndex) ServeGenerationInit(w http.ResponseWriter, _ *http.Request, id uint64) {
	fmt.Fprintf(w, "%s init %d", i.name, i.formats[id].Height)
}
func (i *stagedIndex) GenerationTracks(id uint64) ([]transcode.DASHTrack, error) {
	f := i.formats[id]
	return []transcode.DASHTrack{{ID: 1, Kind: "video", Codec: "avc1.640028", Width: f.Width, Height: f.Height, Bandwidth: f.Bandwidth}}, nil
}
func (i *stagedIndex) ServeGenerationTrackInit(w http.ResponseWriter, r *http.Request, id uint64, _ int) {
	i.ServeGenerationInit(w, r, id)
}
func (i *stagedIndex) DASHTracks() ([]transcode.DASHTrack, error) { return nil, nil }
func (i *stagedIndex) ServeDASHTrack(w http.ResponseWriter, _ *http.Request, _ int, seq int64, _ bool) {
	i.serve(w, "m4s", seq)
}
func (i *stagedIndex) Retain() (func(), bool) {
	i.retained++
	return func() { i.retained-- }, true
}
func (i *stagedIndex) Live() bool { return !i.ended }

type stagedChannel struct {
	s   *Service
	b   *broadcast
	tag *broadcastPolicyTag
	c   Channel
	now time.Time
}

func newStagedChannel(t *testing.T, transcoder ...core.Transcoder) *stagedChannel {
	now := time.Unix(50_000, 0).UTC()
	options := Options{Now: func() time.Time { return now }}
	if len(transcoder) > 0 {
		options.Transcoder = transcoder[0]
	}
	s := testService(t, options)
	c, err := s.SaveChannel(t.Context(), testChannel())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.allChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	return &stagedChannel{s: s, c: c, now: now, tag: s.programmePolicy(t.Context(), Programme{Item: c.Items[0]}),
		b: &broadcast{ctx: ctx, cancel: cancel, segment: 2 * time.Second, renditions: map[string]*broadcastRendition{}}}
}
func (h *stagedChannel) rendition(id string, height int, index transcode.SegmentIndex) *broadcastRendition {
	done := make(chan struct{})
	close(done)
	r := &broadcastRendition{id: id, height: height, encoder: &costEncoder{index: index}, originDone: done, cancel: func() {}}
	h.b.renditions[id] = r
	return r
}
func (h *stagedChannel) viewer(id string, r *broadcastRendition, caps core.ClientCaps) *session {
	r.viewers++
	h.b.viewers++
	return &session{ctx: context.Background(), user: core.User{ID: 1, IsOwner: true}, ready: true, caps: caps, streamGrant: "grant-" + id,
		info: SessionInfo{ID: id, UserID: 1, Channel: h.c}, broadcast: &broadcastLease{broadcast: h.b, rendition: r.id, attached: r, height: r.height}}
}
func get(serve func(http.ResponseWriter, *http.Request)) (int, string) {
	w := httptest.NewRecorder()
	serve(w, httptest.NewRequest(http.MethodGet, "/livetv/sessions/x/0/index.m3u8", nil))
	return w.Code, w.Body.String()
}

var fmp4Caps = core.ClientCaps{HLSContainers: []string{"fmp4"}}

// Losing a rendition moves its viewer to another at that one's next segment.
// Everything already listed keeps its own init and bytes, although both
// encoders use the same segment numbers.
func TestBroadcastViewerMovesBetweenRenditions(t *testing.T) {
	h := newStagedChannel(t)
	large, small := &stagedIndex{name: "large"}, &stagedIndex{name: "small"}
	large.run(h.tag, 0, h.now, 3, 1080)
	small.run(h.tag, 0, h.now, 3, 720)
	r := h.rendition("large", 1080, large)
	h.rendition("small", 720, small)
	ss := h.viewer("x", r, fmp4Caps)
	other := h.viewer("y", h.b.renditions["small"], fmp4Caps)
	playlist := func() string {
		t.Helper()
		code, body := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastPlaylist(w, r, ss) })
		if code != http.StatusOK {
			t.Fatalf("playlist: %d %s", code, body)
		}
		return body
	}
	before := playlist()
	if strings.Contains(before, "DISCONTINUITY") || strings.Count(before, "#EXT-X-MAP") != 1 || !strings.Contains(before, "resource/init.mp4") {
		t.Fatalf("an unmoved viewer's playlist changed:\n%s", before)
	}

	h.b.dropRendition("large", r)
	large.ended = true
	if body := playlist(); strings.Contains(body, "DISCONTINUITY") || strings.Count(body, "#EXTINF") != 3 {
		t.Fatalf("the viewer moved before the new rendition had media:\n%s", body)
	}
	small.publish(h.tag, small.segments[0].Generation, 3, h.now.Add(6*time.Second), 1)
	body := playlist()
	want := []string{"init.mp4", "relay/1.m4s", "relay/2.m4s", "#EXT-X-DISCONTINUITY\n", "init-2.mp4", "relay/3.m4s"}
	at := 0
	for _, part := range want {
		n := strings.Index(body[at:], part)
		if n < 0 {
			t.Fatalf("missing %q in order:\n%s", part, body)
		}
		at += n
	}
	for number, media := range map[int64]string{2: "large m4s 2", 3: "small m4s 3"} {
		if code, got := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, ss, number) }); code != 200 || got != media {
			t.Fatalf("segment %d: %d %q, want %q", number, code, got, media)
		}
	}
	for name, media := range map[string]string{"init.mp4": "large init 1080", "init-2.mp4": "small init 720"} {
		if _, got := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastInit(w, r, ss, name) }); got != media {
			t.Fatalf("%s: %q, want %q", name, got, media)
		}
	}

	// Another viewer's numbers never reach the first viewer's old media.
	get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastPlaylist(w, r, other) })
	if _, got := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, other, 2) }); got != "small m4s 2" {
		t.Fatalf("another session reached %q", got)
	}
	if code, _ := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastInit(w, r, other, "init-2.mp4") }); code == http.StatusOK {
		t.Fatal("another session was given an init section from outside its own timeline")
	}

	// Old media is released once it has left the window, and its number is gone.
	small.publish(h.tag, small.segments[0].Generation, 4, h.now.Add(8*time.Second), 60)
	body = playlist()
	if !strings.Contains(body, "#EXT-X-DISCONTINUITY-SEQUENCE:1\n") || strings.Contains(body, "#EXT-X-DISCONTINUITY\n") || large.retained != 0 {
		t.Fatalf("retained=%d after the old run left the window:\n%s", large.retained, body)
	}
	if code, _ := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, ss, 2) }); code != http.StatusNotFound {
		t.Fatalf("expired segment: %d", code)
	}
	ss.delivery.close()
	other.delivery.close()
	if small.retained != 0 {
		t.Fatalf("closed sessions still retain %d runs", small.retained)
	}
	if code, _ := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, ss, 10) }); code == http.StatusOK {
		t.Fatal("a closed session was served media")
	}
}

// Media from an ended run passes the viewer's present policy on every request.
func TestBroadcastRetainedMediaFollowsCurrentPolicy(t *testing.T) {
	h := newStagedChannel(t)
	old, next := &stagedIndex{name: "old"}, &stagedIndex{name: "next"}
	blocked := *h.tag
	blocked.title = &core.Title{ContentRating: "R"}
	blocked.programme.Item.Key = 77
	blocked.catalog = true
	old.run(&blocked, 0, h.now, 3, 1080)
	r := h.rendition("main", 1080, old)
	ss := h.viewer("x", r, fmp4Caps)
	get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastPlaylist(w, r, ss) })
	if code, _ := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, ss, 1) }); code != http.StatusOK {
		t.Fatalf("allowed segment: %d", code)
	}
	// The same rendition ID returns with a new encoder that reuses its numbers.
	old.ended = true
	h.b.dropRendition("main", r)
	next.run(h.tag, 0, h.now.Add(6*time.Second), 2, 1080)
	ss.broadcast.attached = h.rendition("main", 1080, next)
	get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastPlaylist(w, r, ss) })
	if _, got := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, ss, 1) }); got != "old m4s 1" {
		t.Fatalf("segment 1 now belongs to %q", got)
	}
	if _, got := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, ss, 3) }); got != "next m4s 0" {
		t.Fatalf("segment 3 belongs to %q", got)
	}
	ss.mu.Lock()
	ss.broadcastPolicy.decisions[&blocked] = false
	ss.mu.Unlock()
	if code, body := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, ss, 1) }); code == http.StatusOK {
		t.Fatalf("withdrawn media was served: %q", body)
	}
	code, body := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastPlaylist(w, r, ss) })
	if code != http.StatusOK || strings.Contains(body, "relay/2.m4s") || !strings.Contains(body, "relay/3.m4s") {
		t.Fatalf("a withdrawn past programme took the allowed one with it: %d\n%s", code, body)
	}
}

// An encoder replaced in place becomes a second DASH Period on the same session
// clock, whatever its own media clock starts at.
func TestBroadcastReplacedEncoderStartsADASHPeriod(t *testing.T) {
	h := newStagedChannel(t)
	index := &stagedIndex{name: "main"}
	index.run(h.tag, 0, h.now, 3, 1080)
	ss := h.viewer("x", h.rendition("main", 1080, index), core.ClientCaps{})
	type mpd struct {
		Start   string `xml:"availabilityStartTime,attr"`
		Periods []struct {
			Start string `xml:"start,attr"`
			Set   struct {
				Rep struct {
					Height   int `xml:"height,attr"`
					Template struct {
						Offset int64  `xml:"presentationTimeOffset,attr"`
						First  int64  `xml:"startNumber,attr"`
						Init   string `xml:"initialization,attr"`
						Times  []struct {
							T int64 `xml:"t,attr"`
						} `xml:"SegmentTimeline>S"`
					} `xml:"SegmentTemplate"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	read := func() (out mpd) {
		t.Helper()
		w := httptest.NewRecorder()
		if err := h.s.serveBroadcastDASH(w, httptest.NewRequest(http.MethodGet, "/livetv/sessions/x/dash.mpd", nil), ss); err != nil {
			t.Fatal(err)
		}
		if err := xml.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := read()
	if len(before.Periods) != 1 || before.Periods[0].Start != "PT0S" || before.Periods[0].Set.Rep.Template.Offset != 0 {
		t.Fatalf("one run: %+v", before)
	}
	id := index.run(h.tag, 3, h.now.Add(6*time.Second), 2, 720)
	f := index.formats[id]
	f.MediaStart = 250 * time.Millisecond
	index.formats[id] = f
	after := read()
	if len(after.Periods) != 2 || after.Start != before.Start {
		t.Fatalf("two runs: %+v", after)
	}
	p := after.Periods[1]
	tmpl := p.Set.Rep.Template
	if p.Start != "PT6.000000000S" || p.Set.Rep.Height != 720 || tmpl.First != 3 || tmpl.Offset != 250e6 || tmpl.Times[0].T != 250e6 || tmpl.Times[1].T != 2250e6 || !strings.Contains(tmpl.Init, "run=2") {
		t.Fatalf("second period: %+v", p)
	}
	w := httptest.NewRecorder()
	h.s.serveBroadcastDASHPart(w, httptest.NewRequest(http.MethodGet, "/header?run=2", nil), ss, 0, 0, true)
	if w.Body.String() != "main init 720" {
		t.Fatalf("second init: %q", w.Body.String())
	}
	if code, got := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastDASHPart(w, r, ss, 0, 0, true) }); code != 200 || got != "main init 1080" {
		t.Fatalf("first init: %d %q", code, got)
	}
}

// A rewind window spans encoder runs, but never grows past what the channel
// offers, in the list or by asking for an old address.
func TestBroadcastRewindIsOneMovingWindow(t *testing.T) {
	h := newStagedChannel(t)
	h.b.dvr, h.b.dvrLiveWindow = time.Hour, 30*time.Second
	old, next := &stagedIndex{name: "old"}, &stagedIndex{name: "next"}
	old.run(h.tag, 0, h.now, 1800, 1080) // exactly one hour
	r := h.rendition("old", 1080, old)
	ss := h.viewer("x", r, fmp4Caps)
	count := func() int {
		_, body := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastPlaylist(w, r, ss) })
		return strings.Count(body, "#EXTINF")
	}
	if n := count(); n != 1800 {
		t.Fatalf("one hour lists %d segments", n)
	}
	old.ended = true
	h.b.dropRendition("old", r)
	id := next.run(h.tag, 0, h.now.Add(time.Hour), 300, 720) // ten minutes
	h.rendition("next", 720, next)
	if n := count(); n != 1800 {
		t.Fatalf("a 60 minute rewind lists %d minutes", n*2/60)
	}
	at := func(number int64) int {
		code, _ := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, ss, number) })
		return code
	}
	// Segment 299 ended as the window opened; 30 s of fetch grace covers 285.
	if at(299) != http.StatusOK || at(286) != http.StatusOK || at(284) != http.StatusNotFound || at(0) != http.StatusNotFound {
		t.Fatalf("old addresses: 299=%d 286=%d 284=%d 0=%d", at(299), at(286), at(284), at(0))
	}
	// Media requests alone move the window on.
	next.publish(h.tag, id, 300, h.now.Add(70*time.Minute), 300)
	if at(1800+599) != http.StatusOK || at(299) != http.StatusNotFound {
		t.Fatal("the window only moved with the playlist")
	}
}

// A channel restarted on an earlier clock continues after what the viewer has.
func TestBroadcastRestartBehindNeverGoesBack(t *testing.T) {
	h := newStagedChannel(t)
	old, next := &stagedIndex{name: "old"}, &stagedIndex{name: "next"}
	old.run(h.tag, 0, h.now, 3, 1080)
	r := h.rendition("main", 1080, old)
	ss := h.viewer("x", r, fmp4Caps)
	edge := func() (first, last float64) {
		t.Helper()
		w, err := h.s.LiveWindow(t.Context(), "x")
		if err != nil {
			t.Fatal(err)
		}
		return w.Anchor.WindowStartSeconds, w.LiveEdgeSeconds
	}
	h.s.mu.Lock()
	h.s.sessions["x"] = ss
	h.s.mu.Unlock()
	defer func() { h.s.mu.Lock(); delete(h.s.sessions, "x"); h.s.mu.Unlock() }()
	_, before := edge()
	old.ended = true
	h.b.dropRendition("main", r)
	id := next.run(h.tag, 0, h.now.Add(-12*time.Second), 3, 720) // T-12 to T-6
	ss.broadcast.attached = h.rendition("main", 720, next)
	_, body := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastPlaylist(w, r, ss) })
	var last time.Time
	for line := range strings.Lines(body) {
		if at, ok := strings.CutPrefix(strings.TrimSpace(line), "#EXT-X-PROGRAM-DATE-TIME:"); ok {
			now, err := time.Parse(time.RFC3339Nano, at)
			if err != nil || !now.After(last) {
				t.Fatalf("time went back to %s:\n%s", at, body)
			}
			last = now
		}
	}
	first, after := edge()
	if after != before+2 || first < 0 {
		t.Fatalf("live edge %v after %v, window start %v", after, before, first)
	}
	next.publish(h.tag, id, 3, h.now.Add(-6*time.Second), 1)
	w := httptest.NewRecorder()
	if err := h.s.serveBroadcastDASH(w, httptest.NewRequest(http.MethodGet, "/x.mpd", nil), ss); err != nil {
		t.Fatal(err)
	}
	// The new run was joined at its own 4 s, which plays at the viewer's 6 s.
	for _, want := range []string{`start="PT6.000000000S"`, `presentationTimeOffset="4000000000"`, `<S t="4000000000" d="2000000000"/><S t="6000000000" d="2000000000"/>`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("missing %s:\n%s", want, w.Body.String())
		}
	}
}

// An explicit rewind reaches as far as the output keeps. Everything it lists
// can be fetched, the oldest stays fetchable while a player still may want it,
// and policy applies to it like any other media.
func TestBroadcastExplicitRewindListsWhatItServes(t *testing.T) {
	h := newStagedChannel(t)
	h.b.dvr = 10 * time.Minute // kept, though the ordinary playlist is live only
	index := &stagedIndex{name: "main"}
	id := index.run(h.tag, 0, h.now, 450, 1080) // 15 minutes
	ss := h.viewer("x", h.rendition("main", 1080, index), fmp4Caps)
	fetch := func(number int) int {
		code, _ := get(func(w http.ResponseWriter, r *http.Request) { h.s.serveBroadcastFMP4(w, r, ss, int64(number)) })
		return code
	}
	list := func(offset int) (numbers []int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.s.serveBroadcastPlaylist(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/index.m3u8?offset=%d", offset), nil), ss)
		if w.Code != http.StatusOK {
			t.Fatalf("offset %d: %d", offset, w.Code)
		}
		for _, part := range strings.Split(w.Body.String(), "relay/")[1:] {
			var n int
			fmt.Sscanf(part, "%d", &n)
			numbers = append(numbers, n)
		}
		return numbers
	}
	for _, offset := range []int{0, 120, 590, 600} {
		numbers := list(offset)
		if len(numbers) == 0 && offset < 600 {
			t.Fatalf("offset %d lists nothing", offset)
		}
		for _, n := range numbers {
			if fetch(n) != http.StatusOK {
				t.Fatalf("offset %d lists segment %d, which is not served", offset, n)
			}
			if n < 150 {
				t.Fatalf("offset %d lists segment %d, older than the ten minutes kept", offset, n)
			}
		}
	}
	oldest := list(590)[0]
	index.publish(h.tag, id, 450, h.now.Add(15*time.Minute), 10)
	if fetch(oldest) != http.StatusOK {
		t.Fatal("a listed segment ended before a player could fetch it")
	}
	index.publish(h.tag, id, 460, h.now.Add(15*time.Minute+20*time.Second), 10)
	if fetch(oldest) != http.StatusNotFound {
		t.Fatal("fetches alone did not move the window on")
	}
	late := list(580)[0]
	if fetch(late) != http.StatusOK {
		t.Fatal("rewound media was not served")
	}
	ss.mu.Lock()
	ss.broadcastPolicy.decisions[h.tag] = false
	ss.mu.Unlock()
	if fetch(late) == http.StatusOK {
		t.Fatal("rewound media skipped the programme's policy")
	}
}

// A direct session's feed moves its window by fetching alone.
func TestSteadyFeedFetchMovesItsWindow(t *testing.T) {
	h := newStagedChannel(t)
	index := &stagedIndex{name: "main"}
	id := index.run(h.tag, 0, h.now, 10, 1080)
	ss := h.viewer("x", h.rendition("main", 1080, index), core.ClientCaps{})
	feed := &steadyFeed{s: h.s, ss: ss, lease: ss.broadcast}
	if _, err := feed.Playlist(t.Context()); err != nil {
		t.Fatal(err)
	}
	if body, err := feed.Segment(t.Context(), 9); err != nil || string(body) != "main ts 9" {
		t.Fatalf("listed segment: %q %v", body, err)
	}
	index.publish(h.tag, id, 10, h.now.Add(20*time.Second), 60)
	if _, err := feed.Segment(t.Context(), 9); err == nil {
		t.Fatal("a feed that stopped reading playlists kept old media")
	}
	if _, err := feed.Segment(t.Context(), 69); err != nil {
		t.Fatal(err)
	}
}

func TestDeliveryInitNumber(t *testing.T) {
	for name, want := range map[string]int{"init.mp4": 1, "init-2.mp4": 2, "resource/init-12.mp4": 12, "2.mp4": 0, "init-2": 0, "init-1.mp4": 0, "init-02.mp4": 0, "init-x.mp4": 0} {
		if n, ok := deliveryInitNumber(name); ok != (want > 0) || ok && n != want {
			t.Errorf("%s: %d, %v, want %d", name, n, ok, want)
		}
	}
}
