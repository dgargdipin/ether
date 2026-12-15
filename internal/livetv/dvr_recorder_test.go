package livetv

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

// growingLiveRelay is an encoder whose live playlist gains a segment on
// every poll.
type growingLiveRelay struct {
	core.HLSSession
	mu    sync.Mutex
	polls int
}

func (f *growingLiveRelay) ServePlaylist(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.polls++
	n := f.polls
	f.mu.Unlock()
	fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n")
	for i := max(0, n-4); i < n; i++ {
		fmt.Fprintf(w, "#EXTINF:1,\n%05d.ts\n", i)
	}
}
func (f *growingLiveRelay) ServeSegment(w http.ResponseWriter, r *http.Request, n int) {
	fmt.Fprintf(w, "segment-%d|", n)
}
func (f *growingLiveRelay) Close() error { return nil }

func dvrTestClock() (func() time.Time, func(context.Context, time.Duration)) {
	var elapsed atomic.Int64
	base := time.Date(2026, 11, 27, 21, 0, 0, 0, time.UTC)
	return func() time.Time { return base.Add(time.Duration(elapsed.Load())) },
		func(_ context.Context, delay time.Duration) { elapsed.Add(int64(delay)) }
}

func mockDVRFreeSpace(t *testing.T) {
	t.Helper()
	old := dvrDiskUsage
	dvrDiskUsage = func(string) (int64, int64, error) { return 1 << 40, 1 << 40, nil }
	t.Cleanup(func() { dvrDiskUsage = old })
}

// Direct recorder fixtures claim a job just as startDue does.
func claimDVRFixture(t *testing.T, r *dvrRecorder) func() {
	t.Helper()
	var err error
	r.job, _, r.end, r.lease, err = r.d.leaseJob(t.Context(), r.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := r.d.store.ReleaseClaim(t.Context(), r.lease); err != nil {
			t.Error(err)
		}
	}
}

func TestDVRRecorderWritesSessionSegments(t *testing.T) {
	mockDVRFreeSpace(t)
	nowFn, wait := dvrTestClock()
	dir := t.TempDir()
	owner := &core.User{ID: 1, IsOwner: true}
	s := testService(t, Options{
		Now:       nowFn,
		DVR:       func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
	})
	if s.recorder == nil {
		t.Fatal("dvr runtime missing")
	}
	tunes := 0
	s.recorder.tune = func(ctx context.Context, u *core.User, channel string, caps core.ClientCaps, client string) (SessionInfo, error) {
		tunes++
		if u.ID != owner.ID || caps.Product != "Ether DVR" || !strings.HasPrefix(client, "ether-dvr-") {
			t.Errorf("tune for %+v with %+v", u, caps)
		}
		ss := &session{info: SessionInfo{ID: "dvr-fixture", UserID: owner.ID, Channel: Channel{ID: channel}}, user: *owner, ready: true, ctx: t.Context()}
		dec := core.Decision{Container: "mpegts"}
		producer := s.newRelayProducer(ss, core.MediaInfo{}, core.ClientCaps{}, dec, relaySegment)
		// The relay and the scheduled programme must use the same clock.
		producer.tl.now = nowFn
		if err := producer.adopt("relay-fixture", &growingLiveRelay{}, func() {}, core.MediaInfo{}, dec, relaySegment, true); err != nil {
			t.Fatal(err)
		}
		ss.owned = s.runRelay(ss, producer)
		t.Cleanup(ss.owned.close)
		if err := s.awaitOwnedStart(ctx, ss); err != nil {
			return SessionInfo{}, err
		}
		s.mu.Lock()
		s.sessions[ss.info.ID] = ss
		s.mu.Unlock()
		return ss.info, nil
	}
	c, err := s.SaveChannel(t.Context(), Channel{Name: "News", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "http://example.invalid/live.ts"})
	if err != nil {
		t.Fatal(err)
	}
	now := nowFn()
	p := dvr.Programme{ID: "c-1", ChannelID: c.ID, Start: now.Add(-time.Second), End: now.Add(6 * time.Second), Title: "Evening News", EpisodeTitle: "Friday"}
	// Saving a channel starts the service's own recorder loop. The job is
	// marked active first so only this test's recorder runs it.
	job := dvr.Job{ID: "job-under-test", UserID: owner.ID, Programme: p}
	rec := &dvrRecorder{d: s.recorder, job: job, waitFor: wait}
	s.recorder.mu.Lock()
	s.recorder.active[job.ID] = rec
	s.recorder.mu.Unlock()
	if err := s.recorder.store.InsertJob(t.Context(), &rec.job); err != nil {
		t.Fatal(err)
	}
	job = rec.job
	defer claimDVRFixture(t, rec)()
	rec.run(t.Context())

	got, err := s.recorder.store.Job(t.Context(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != dvr.JobCompleted && got.Status != dvr.JobPartial {
		t.Fatalf("job = %+v", got)
	}
	recs, err := s.recorder.store.Recordings(t.Context(), owner.ID)
	if err != nil || len(recs) != 1 {
		t.Fatalf("recordings = %+v, %v", recs, err)
	}
	r := recs[0]
	if !dvrInside(dir, r.Path) || filepath.Ext(r.Path) != ".ts" || !strings.Contains(r.Path, filepath.Join("TV", "Evening News")) {
		t.Fatalf("path = %s", r.Path)
	}
	data, err := os.ReadFile(r.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "segment-") || int64(len(data)) != r.SizeBytes {
		t.Fatalf("file %q, size %d", data, r.SizeBytes)
	}
	// Each session segment is written once.
	seen := map[string]bool{}
	for _, part := range strings.Split(strings.TrimSuffix(string(data), "|"), "|") {
		if seen[part] {
			t.Fatalf("segment written twice: %s in %q", part, data)
		}
		seen[part] = true
	}
	if _, err := os.Stat(r.Path + dvrPartialSuffix); !os.IsNotExist(err) {
		t.Fatalf("partial left behind: %v", err)
	}
	if tunes != 1 {
		t.Fatalf("tuned %d times", tunes)
	}
}

func TestDVRShutdownKeepsRecording(t *testing.T) {
	nowFn, _ := dvrTestClock()
	dir := t.TempDir()
	owner := &core.User{ID: 1, IsOwner: true}
	s := testService(t, Options{
		Now:       nowFn,
		DVR:       func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
	})
	old := dvrDiskUsage
	dvrDiskUsage = func(string) (int64, int64, error) { return 1 << 40, 1 << 40, nil }
	defer func() { dvrDiskUsage = old }()

	ctx := t.Context()
	now := nowFn()
	job, err := s.recorder.store.ScheduleOnce(ctx, owner.ID, dvr.Programme{
		ID: "shutdown", ChannelID: "c", Start: now, End: now.Add(2 * time.Minute), Title: "News",
	}, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &dvrRecorder{d: s.recorder, job: job}
	releaseFixture := claimDVRFixture(t, fixture)
	rec, f, err := fixture.open(ctx)
	releaseFixture()
	if err != nil {
		t.Fatal(err)
	}
	const media = "before shutdown"
	_, writeErr := f.WriteString(media)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	job.Status, job.RecordingID = dvr.JobRecording, rec.ID
	if err := s.recorder.store.UpdateJob(ctx, &job); err != nil {
		t.Fatal(err)
	}

	tuning := make(chan struct{})
	release := make(chan struct{})
	s.recorder.tune = func(ctx context.Context, _ *core.User, _ string, _ core.ClientCaps, _ string) (SessionInfo, error) {
		close(tuning)
		<-release
		return SessionInfo{}, ctx.Err()
	}
	loopDone := make(chan struct{})
	s.wg.Add(1)
	go func() {
		defer close(loopDone)
		s.dvrLoop()
	}()
	<-tuning
	s.cancel()
	<-loopDone
	close(release)
	s.wg.Wait()

	got, err := s.recorder.store.Job(ctx, job.ID)
	if err != nil || got.Status != dvr.JobConflict {
		t.Fatalf("job status = %q, reason = %q, error = %v", got.Status, got.Reason, err)
	}
	data, err := os.ReadFile(rec.Path + dvrPartialSuffix)
	if err != nil || string(data) != media {
		t.Fatalf("partial = %q, error = %v", data, err)
	}
}

func TestDVRRecorderShutdownBeforeAccessDoesNotMarkRevoked(t *testing.T) {
	nowFn, wait := dvrTestClock()
	dir := t.TempDir()
	owner := &core.User{ID: 1, IsOwner: true}
	alice := &core.User{ID: 2}
	s := testService(t, Options{
		Now:       nowFn,
		DVR:       func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
		Users:     dvrTestUsers{*owner, *alice},
	})
	ctx := t.Context()
	if err := s.SavePolicy(ctx, Policy{UserID: alice.ID, Record: true}); err != nil {
		t.Fatal(err)
	}
	now := nowFn()
	job, err := s.recorder.store.ScheduleOnce(ctx, alice.ID, dvr.Programme{
		ID: "shutdown-access", ChannelID: "c", Start: now, End: now.Add(2 * time.Minute), Title: "News",
	}, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	rec := &dvrRecorder{d: s.recorder, job: job, waitFor: wait}
	defer claimDVRFixture(t, rec)()
	rec.run(canceled)

	got, err := s.recorder.store.Job(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status == dvr.JobFailed || strings.Contains(got.Reason, "no longer record") {
		t.Fatalf("shutdown ctx falsely marked viewer revoked: %+v", got)
	}
}

func TestDVRCancelBeforeOpenMarksCancelledNotFailed(t *testing.T) {
	nowFn, wait := dvrTestClock()
	dir := t.TempDir()
	owner := &core.User{ID: 1, IsOwner: true}
	s := testService(t, Options{
		Now:       nowFn,
		DVR:       func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
	})
	ctx := t.Context()
	now := nowFn()
	job, err := s.recorder.store.ScheduleOnce(ctx, owner.ID, dvr.Programme{
		ID: "cancel-early", ChannelID: "c", Start: now, End: now.Add(2 * time.Minute), Title: "News",
	}, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	jobCtx, cancel := context.WithCancel(ctx)
	rec := &dvrRecorder{d: s.recorder, job: job, waitFor: wait, cancel: cancel}
	rec.requestStop()
	defer claimDVRFixture(t, rec)()
	rec.run(jobCtx)

	got, err := s.recorder.store.Job(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != dvr.JobCancelled {
		t.Fatalf("cancelled before open got status %q (reason %q), want cancelled", got.Status, got.Reason)
	}
}

func TestDVRRecorderFailsWithoutMedia(t *testing.T) {
	mockDVRFreeSpace(t)
	nowFn, wait := dvrTestClock()
	dir := t.TempDir()
	owner := &core.User{ID: 1, IsOwner: true}
	s := testService(t, Options{
		Now:       nowFn,
		DVR:       func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
	})
	s.recorder.tune = func(context.Context, *core.User, string, core.ClientCaps, string) (SessionInfo, error) {
		return SessionInfo{}, core.ErrNotAvailable
	}
	now := nowFn()
	job, err := s.recorder.store.ScheduleOnce(t.Context(), owner.ID, dvr.Programme{ID: "x", ChannelID: "c", Start: now, End: now.Add(1500 * time.Millisecond), Title: "Nothing"}, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	rec := &dvrRecorder{d: s.recorder, job: job, waitFor: wait}
	defer claimDVRFixture(t, rec)()
	rec.run(t.Context())
	got, _ := s.recorder.store.Job(t.Context(), job.ID)
	if got.Status != dvr.JobFailed || got.Reason != "could not tune the channel" {
		t.Fatalf("job = %+v", got)
	}
	if recs, _ := s.recorder.store.Recordings(t.Context(), 0); len(recs) != 0 {
		t.Fatalf("empty recording kept: %+v", recs)
	}
}

func TestParseDVRPlaylist(t *testing.T) {
	media := parseDVRPlaylist("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"/livetv/sessions/a/0/resource/init%2Emp4?g=1\"\n#EXTINF:5.5,\n/livetv/sessions/a/0/relay/7.ts?grant=x\n#EXTINF:6,\nrelay/8.ts\n")
	if media.target != 6*time.Second || len(media.segments) != 2 || media.segments[0].init != "init.mp4" || media.segments[1].init != "init.mp4" || media.segments[0].n != 7 || media.segments[0].duration != 5500*time.Millisecond || media.segments[1].n != 8 {
		t.Fatalf("media = %+v", media)
	}
	master := parseDVRPlaylist("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/livetv/sessions/a/0/resource/video.m3u8?g=1\n#EXT-X-STREAM-INF:BANDWIDTH=2\n/livetv/sessions/a/0/resource/other.m3u8\n")
	if master.variant != "video.m3u8" || len(master.segments) != 0 {
		t.Fatalf("master = %+v", master)
	}
}

func TestDVRNames(t *testing.T) {
	at := time.Date(2026, 11, 27, 21, 0, 0, 0, time.Local)
	ep := dvrRelPath(dvr.Programme{Title: "Who/What?", EpisodeTitle: "Pilot: Part 1", Season: 1, Episode: 2, Start: at})
	if want := filepath.Join("TV", "Who What", "Season 01", "Who What - S01E02 - Pilot Part 1 (2026-11-27 2100).ts"); ep != want {
		t.Fatalf("episode = %q want %q", ep, want)
	}
	daily := dvrRelPath(dvr.Programme{Title: "News", Start: at})
	if want := filepath.Join("TV", "News", "News - 2026-11-27 2100.ts"); daily != want {
		t.Fatalf("daily = %q", daily)
	}
	movie := dvrRelPath(dvr.Programme{Title: "Film", MediaType: "movie", ReleasedMS: time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), Start: at})
	if want := filepath.Join("Movies", "Film (1999)", "Film (1999).ts"); movie != want {
		t.Fatalf("movie = %q", movie)
	}
	if got := dvrSafeName(" .. ", "x"); got != "x" {
		t.Fatalf("empty name = %q", got)
	}
	dir := t.TempDir()
	if !dvrInside(dir, filepath.Join(dir, "TV", "a.ts")) || dvrInside(dir, filepath.Join(dir, "..", "a.ts")) || dvrInside(dir, dir) {
		t.Fatal("dvrInside")
	}
}

func TestDVRPreflightEvictsForDefaultDiskFloor(t *testing.T) {
	nowFn, _ := dvrTestClock()
	dir := t.TempDir()
	s := testService(t, Options{Now: nowFn, DVR: func() DVRSettings { return DVRSettings{Dir: dir} }})
	_, paths := dvrRetentionFixture(t, s, dir, dvr.Keep{Mode: dvr.KeepUntilSpace}, 1)
	old := dvrDiskUsage
	dvrDiskUsage = func(string) (int64, int64, error) {
		free := dvrDiskFloor + dvrBytesPerSecond - 1
		if !dvrExists(paths[0]) {
			free++
		}
		return 1 << 40, free, nil
	}
	defer func() { dvrDiskUsage = old }()

	now := nowFn()
	job := dvr.Job{ID: "next", Programme: dvr.Programme{Start: now, End: now.Add(time.Second)}}
	if reason := s.recorder.preflight(t.Context(), job); reason != "" {
		t.Fatalf("preflight refused the recording: %s", reason)
	}
	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Fatalf("evictable recording still present: %v", err)
	}
	totals, err := s.recorder.store.Totals(t.Context(), 0)
	if err != nil || totals.Count != 0 {
		t.Fatalf("recording totals after eviction = %+v, error = %v", totals, err)
	}
}

func TestDVRCleanStorageEvictsOldestForSpace(t *testing.T) {
	dir := t.TempDir()
	owner := &core.User{ID: 1, IsOwner: true}
	s := testService(t, Options{
		DVR:       func() DVRSettings { return DVRSettings{Dir: dir, MaxBytes: 25} },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
	})
	free := int64(1 << 40)
	old := dvrDiskUsage
	dvrDiskUsage = func(string) (int64, int64, error) { return free, free, nil }
	t.Cleanup(func() { dvrDiskUsage = old })
	var paths []string
	for i, age := range []time.Duration{3 * time.Hour, 2 * time.Hour, time.Hour} {
		path := filepath.Join(dir, "TV", "Show", fmt.Sprintf("e%d.ts", i))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, 10), 0o644); err != nil {
			t.Fatal(err)
		}
		rec := dvr.Recording{UserID: 1, JobID: "j", MatchKey: path, Path: path, Status: dvr.JobCompleted, SizeBytes: 10, Created: time.Now().Add(-age)}
		if err := s.recorder.store.SaveRecording(t.Context(), &rec); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	outside := dvr.Recording{UserID: 1, JobID: "j", MatchKey: "x", Path: "/etc/hostname", Status: dvr.JobCompleted, SizeBytes: 10, Created: time.Now().Add(-10 * time.Hour)}
	if err := s.recorder.store.SaveRecording(t.Context(), &outside); err != nil {
		t.Fatal(err)
	}
	sp, err := s.recorder.cleanStorage(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	// 40 bytes stored against a 25 byte cap: the oldest file inside the
	// folder goes first, then the next; the file outside is never touched.
	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Fatalf("oldest kept: %v", err)
	}
	if _, err := os.Stat(paths[1]); !os.IsNotExist(err) {
		t.Fatalf("second oldest kept: %v", err)
	}
	if _, err := os.Stat(paths[2]); err != nil {
		t.Fatalf("newest deleted: %v", err)
	}
	if sp.Used != 20 {
		t.Fatalf("space = %+v", sp)
	}
	recs, _ := s.recorder.store.Recordings(t.Context(), 0)
	if len(recs) != 2 {
		t.Fatalf("recordings left = %+v", recs)
	}
	// The disk is nearly full: a job does not start.
	free = dvrDiskFloor / 2
	if reason := s.recorder.preflight(t.Context(), dvr.Job{Programme: dvr.Programme{Start: time.Now(), End: time.Now().Add(time.Minute)}}); reason == "" {
		t.Fatal("job allowed on a full disk")
	}
}

// Two jobs for the same programme (two channels airing it) start at once:
// each opens its own file, never the other's partial.
func TestDVRRecorderOpenConcurrentSameProgramme(t *testing.T) {
	dir := t.TempDir()
	s := testService(t, Options{DVR: func() DVRSettings { return DVRSettings{Dir: dir} }})
	at := time.Date(2026, 11, 27, 21, 0, 0, 0, time.UTC)
	p := dvr.Programme{ChannelID: "c", Title: "Show", Season: 1, Episode: 2, Start: at, End: at.Add(time.Hour)}
	const n = 4
	var wg sync.WaitGroup
	recs := make([]dvr.Recording, n)
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := &dvrRecorder{d: s.recorder, job: dvr.Job{ID: fmt.Sprintf("job-%d", i), UserID: 1, Programme: p}}
			<-start
			if err := s.recorder.store.InsertJob(t.Context(), &r.job); err != nil {
				errs[i] = err
				return
			}
			defer claimDVRFixture(t, r)()
			rec, f, err := r.open(t.Context())
			recs[i], errs[i] = rec, err
			if err == nil {
				f.Close()
			}
		}(i)
	}
	close(start)
	wg.Wait()
	seen := map[string]bool{}
	for i, rec := range recs {
		if errs[i] != nil {
			t.Fatalf("open %d: %v", i, errs[i])
		}
		if seen[rec.Path] {
			t.Fatalf("two jobs share %s", rec.Path)
		}
		seen[rec.Path] = true
	}
}

// After a restart the job reopens its own partial file and appends to it;
// it does not reserve a new name or start the file again.
func TestDVRRecorderOpenResumesAfterRestart(t *testing.T) {
	dir := t.TempDir()
	s := testService(t, Options{DVR: func() DVRSettings { return DVRSettings{Dir: dir} }})
	at := time.Date(2026, 11, 27, 21, 0, 0, 0, time.UTC)
	job := dvr.Job{ID: "job-restart", UserID: 1, Programme: dvr.Programme{ChannelID: "c", Title: "Show", Season: 1, Episode: 3, Start: at, End: at.Add(time.Hour)}}
	if err := s.recorder.store.InsertJob(t.Context(), &job); err != nil {
		t.Fatal(err)
	}
	first := &dvrRecorder{d: s.recorder, job: job}
	releaseFirst := claimDVRFixture(t, first)
	rec, f, err := first.open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("before-restart|"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	// A new attempt resumes the file reserved by the previous attempt.
	releaseFirst()
	again := &dvrRecorder{d: s.recorder, job: job}
	defer claimDVRFixture(t, again)()
	resumed, f, err := again.open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if resumed.ID != rec.ID || resumed.Path != rec.Path || resumed.SizeBytes != int64(len("before-restart|")) {
		t.Fatalf("resumed %+v, want %+v with its bytes", resumed, rec)
	}
	if _, err := f.WriteString("after|"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	data, err := os.ReadFile(rec.Path + dvrPartialSuffix)
	if err != nil || string(data) != "before-restart|after|" {
		t.Fatalf("partial = %q, %v", data, err)
	}
	matches, _ := filepath.Glob(filepath.Join(filepath.Dir(rec.Path), "*"+dvrPartialSuffix))
	if len(matches) != 1 {
		t.Fatalf("partials = %v", matches)
	}
}

// A rule that keeps the latest episode expires the older ones; protected
// and in-progress recordings are never removed, whatever the rule says.
func TestDVRLatestRuleRetention(t *testing.T) {
	dir := t.TempDir()
	s := testService(t, Options{DVR: func() DVRSettings { return DVRSettings{Dir: dir} }})
	free := int64(1 << 40)
	old := dvrDiskUsage
	dvrDiskUsage = func(string) (int64, int64, error) { return free, free, nil }
	t.Cleanup(func() { dvrDiskUsage = old })
	rule := dvr.Rule{UserID: 1, Title: "Show", SlotMinute: -1, Enabled: true, Keep: dvr.Keep{Mode: dvr.KeepLatest, N: 1}}
	if err := s.recorder.store.SaveRule(t.Context(), &rule); err != nil {
		t.Fatal(err)
	}
	type row struct {
		name    string
		age     time.Duration
		status  dvr.JobStatus
		protect bool
	}
	rows := []row{
		{"oldest", 4 * time.Hour, dvr.JobCompleted, false},
		{"protected", 3 * time.Hour, dvr.JobCompleted, true},
		{"older", 2 * time.Hour, dvr.JobCompleted, false},
		{"latest", time.Hour, dvr.JobCompleted, false},
		{"recording", 0, dvr.JobRecording, false},
	}
	paths := map[string]string{}
	for _, r := range rows {
		path := filepath.Join(dir, "TV", "Show", r.name+".ts")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		rec := dvr.Recording{UserID: 1, JobID: r.name, RuleID: rule.ID, MatchKey: r.name, Path: path, Status: r.status, Protect: r.protect, SizeBytes: 1, Created: time.Now().Add(-r.age)}
		if err := s.recorder.store.SaveRecording(t.Context(), &rec); err != nil {
			t.Fatal(err)
		}
		paths[r.name] = path
	}
	if err := s.recorder.applyRuleRetention(t.Context(), rule); err != nil {
		t.Fatal(err)
	}
	for name, gone := range map[string]bool{"oldest": true, "older": true, "protected": false, "latest": false, "recording": false} {
		_, err := os.Stat(paths[name])
		if gone != os.IsNotExist(err) {
			t.Fatalf("%s: gone=%v, stat %v", name, gone, err)
		}
	}
	totals, err := s.recorder.store.Totals(t.Context(), 0)
	if err != nil || totals.Count != 3 {
		t.Fatalf("totals = %+v, %v", totals, err)
	}
}

// dvrRetentionFixture saves one rule with n recordings, an hour apart and the
// newest first, and returns their paths in that order.
func dvrRetentionFixture(t *testing.T, s *Service, dir string, keep dvr.Keep, n int) (dvr.Rule, []string) {
	t.Helper()
	rule := dvr.Rule{UserID: 1, Title: "Show " + string(keep.Mode), SlotMinute: -1, Enabled: true, Keep: keep}
	if err := s.recorder.store.SaveRule(t.Context(), &rule); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for i := range n {
		name := fmt.Sprintf("%s-%d", keep.Mode, i)
		path := filepath.Join(dir, "TV", string(keep.Mode), name+".ts")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		rec := dvr.Recording{UserID: 1, JobID: name, RuleID: rule.ID, MatchKey: name, Path: path, Status: dvr.JobCompleted, SizeBytes: 1, Created: s.o.Now().Add(-time.Duration(i+1) * 72 * time.Hour)}
		if err := s.recorder.store.SaveRecording(t.Context(), &rec); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	return rule, paths
}

func dvrExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// The periodic pass reads only rules whose keep policy depends on time.
// "Keep the latest N" waits for a new recording or a rule change, which
// then apply to that rule alone.
func TestDVRSweepStorageIsPerRule(t *testing.T) {
	dir := t.TempDir()
	s := testService(t, Options{DVR: func() DVRSettings { return DVRSettings{Dir: dir} }})
	free := int64(1 << 40)
	old := dvrDiskUsage
	dvrDiskUsage = func(string) (int64, int64, error) { return free, free, nil }
	t.Cleanup(func() { dvrDiskUsage = old })

	_, days := dvrRetentionFixture(t, s, dir, dvr.Keep{Mode: dvr.KeepDays, N: 5}, 3)
	latest, newest := dvrRetentionFixture(t, s, dir, dvr.Keep{Mode: dvr.KeepLatest, N: 1}, 3)
	_, all := dvrRetentionFixture(t, s, dir, dvr.Keep{Mode: dvr.KeepAll}, 2)

	if err := s.recorder.sweepStorage(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Recordings are 3, 6 and 9 days old: a 5-day rule keeps only the first.
	if !dvrExists(days[0]) || dvrExists(days[1]) || dvrExists(days[2]) {
		t.Fatalf("day rule after sweep: %v %v %v", dvrExists(days[0]), dvrExists(days[1]), dvrExists(days[2]))
	}
	for _, p := range append(append([]string{}, newest...), all...) {
		if !dvrExists(p) {
			t.Fatalf("sweep touched a count or keep-all rule: %s", p)
		}
	}

	if err := s.recorder.applyRuleRetention(t.Context(), latest); err != nil {
		t.Fatal(err)
	}
	if !dvrExists(newest[0]) || dvrExists(newest[1]) || dvrExists(newest[2]) {
		t.Fatalf("keep-latest rule: %v %v %v", dvrExists(newest[0]), dvrExists(newest[1]), dvrExists(newest[2]))
	}
	for _, p := range all {
		if !dvrExists(p) {
			t.Fatalf("one rule's retention removed another rule's recording: %s", p)
		}
	}
}

func TestDVRRuleRecordingsReadsOneRule(t *testing.T) {
	dir := t.TempDir()
	s := testService(t, Options{DVR: func() DVRSettings { return DVRSettings{Dir: dir} }})
	a, _ := dvrRetentionFixture(t, s, dir, dvr.Keep{Mode: dvr.KeepAll}, 2)
	dvrRetentionFixture(t, s, dir, dvr.Keep{Mode: dvr.KeepDays, N: 1}, 3)
	recs, err := s.recorder.store.RuleRecordings(t.Context(), a.ID)
	if err != nil || len(recs) != 2 || !recs[0].Created.After(recs[1].Created) {
		t.Fatalf("rule recordings = %d, %v", len(recs), err)
	}
	for _, r := range recs {
		if r.RuleID != a.ID {
			t.Fatalf("another rule's recording: %+v", r)
		}
	}
	if none, err := s.recorder.store.RuleRecordings(t.Context(), ""); err != nil || len(none) != 0 {
		t.Fatalf("one-offs listed for an empty rule id: %d %v", len(none), err)
	}
}
