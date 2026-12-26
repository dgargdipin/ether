package debrid

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

// TestKeepAddMatchesBase compares a Keep add on this code with a Keep add
// on the code before the receipt, over scripted provider conversations. At
// every request the provider receives and after each add returns, it
// records:
//   - the request: method, path, query, its form or body (an uploaded file
//     by the hash of its bytes), credentials removed;
//   - every row of debrid_answers and debrid_torrents;
//   - every answer the account remembers in memory and every known
//     availability in memory, field by field, read without touching the
//     cache's recency;
//   - the removals so far;
//   - after each add, the class of the error it returned.
//
// The file chooser for an episode has one intended difference: where
// Keep's chooser refuses a file the old chooser would take, the add must
// end as the old code ends when its own chooser refuses (the recorded
// conversation shows the old code a file its chooser refuses).
// Current cleanup rules also change the two provider traces described in
// parityCleanupTrace. All other steps still compare with the recorded base.
//
// The expected traces, testdata/keep_parity.golden.json, were recorded by
// this file, copied onto a clean checkout of commit
// 250973d209f6fac503f24431abd872e81303cce7 (the commit before the receipt
// change), with:
//
//	go test ./internal/debrid -run '^TestKeepAddMatchesBase$' -keep-parity-record
//
// On that commit AcquireForKeep returned the payload; the add here
// discards what it returns besides the error, and the file holds its own
// helpers. The rows marked refused also need parityRefuse and
// keepAuthorized, which this file does not define: here they are the add's
// Authorize saying no (and the check that it ran once and its refusal
// came back) and the allowing callbacks (keep_boundary_test.go); on that
// commit recording adds a second test file with
//
//	var parityRefuse = func(s *Service, _ *KeepAdd) func(error) error {
//		s.keepBeforeSend = func() { s.keepAdds.set(false, keepClass(s.active()[0].config().Kind)) }
//		return func(error) error { return nil }
//	}
//
//	func keepAuthorized(req KeepAdd) KeepAdd { return req }
//
// which switches the account's Keep class off at the add's last check (the
// refusal that commit had there) and adds no callbacks.
var keepParityRecord = flag.Bool("keep-parity-record", false, "record testdata/keep_parity.golden.json from this code (run on the base commit only)")

const parityGolden = "testdata/keep_parity.golden.json"

// parityRow is one scripted provider conversation: the item's state at
// each read of it, for a download-allowed or a cached-only add. The add is
// repeated (on a clock moved past every answer's expiry) until each state
// has been served.
type parityRow struct {
	kind     string
	download bool
	episode  bool
	// files are the videos the item holds; filesBefore, when set, are the
	// files the old code's conversation uses instead (the chooser
	// exception).
	files, filesBefore []string
	states             []string
	listed             bool   // the account's listing already holds the item
	private            bool   // the release is marked private
	upload             bool   // the release's source is a torrent file
	special            string // "regone": Real-Debrid item found listed, gone at its selection, re-added; "recreated": the item the add created, gone at its selection (no add again in the same add)
	refused            bool   // the add request is refused at its last check (parityRefuse)
	budget             bool   // the add runs on an approving background budget (a download-allowed add is then cached-only)
	remove             bool   // removal of uncached adds is switched on
}

func (r parityRow) name() string {
	mode := "cached-only"
	if r.download {
		mode = "download"
	}
	if r.budget {
		mode += "+budget"
	}
	if r.remove {
		mode += "+remove"
	}
	what := "film"
	switch {
	case r.special != "":
		what = r.special
	case r.filesBefore != nil:
		what = "chooser"
	case len(r.files) > 1:
		what = "pack"
	case r.episode:
		what = "episode"
	}
	if r.listed {
		what += "+listed"
	}
	if r.private {
		what += "+private"
	}
	if r.upload {
		what += "+upload"
	}
	if r.refused {
		what += "+refused"
	}
	return fmt.Sprintf("%s/%s/%s/%s", r.kind, mode, what, strings.Join(r.states, ">"))
}

// parityRows are every state each adapter reads, alone (Real-Debrid's
// waiting_files_selection only inside transitions), and selected
// transitions from one to another, each for a download-allowed and a
// cached-only add; per adapter and mode a numbered episode, the chooser
// exception and a private release; an item already listed (not on TorBox,
// which adds without reading its listing); a torrent-file upload on
// Real-Debrid and TorBox; on Real-Debrid a pack selection and an item gone
// at its selection and added again. Every row also runs on an approving
// background budget, with removal of uncached adds switched on, and with
// both.
func parityRows() []parityRow {
	scripts := map[string][][]string{
		"realdebrid": {{"magnet_conversion"}, {"waiting_files_selection", "downloaded"}, {"waiting_files_selection", "downloading"},
			{"queued"}, {"downloading"}, {"downloaded"}, {"compressing"}, {"uploading"}, {"magnet_error"}, {"error"}, {"virus"}, {"dead"},
			{"magnet_conversion", "downloaded"}, {"downloading", "downloaded"}, {"downloading", "dead"}, {"waiting_files_selection", "dead"}},
		"alldebrid": {{"0"}, {"1"}, {"2"}, {"3"}, {"4"}, {"5"}, {"6"}, {"7"}, {"8"}, {"9"}, {"10"}, {"11"}, {"15"},
			{"1", "4"}, {"1", "11"}, {"4", "1"}},
		// state:present:finished
		"torbox": {{"downloading:0:0"}, {"downloading:1:0"}, {"downloading:0:1"}, {"cached:1:1"}, {"completed:1:1"}, {"uploading:0:1"},
			{"stalled (no seeds):0:0"}, {"paused:0:0"}, {"metaDL:0:0"}, {"error:0:0"}, {"failed:0:0"}, {"cached:0:0"},
			{"downloading:1:0", "cached:1:1"}, {"downloading:1:0", "downloading:0:0"}, {"error:0:0", "cached:1:1"}, {"cached:1:1", "downloading:0:0"},
			{"queued"}},
		"offcloud": {{"created"}, {"queued"}, {"downloading"}, {"downloaded"}, {"error"}, {"failed"}, {"canceled"}, {"stalled"},
			{"downloading", "downloaded"}, {"stalled", "downloaded"}, {"downloading", "error"}},
	}
	film := []string{"Film.mkv"}
	// A private release is added only where the provider holds it cached:
	// Real-Debrid and AllDebrid read no item for it here.
	privateStates := map[string][]string{"torbox": {"cached:1:1"}, "offcloud": {"downloaded"}}
	var rows []parityRow
	for _, kind := range []string{"realdebrid", "alldebrid", "torbox", "offcloud"} {
		ready := map[string]string{"realdebrid": "downloaded", "alldebrid": "4", "torbox": "cached:1:1", "offcloud": "downloaded"}[kind]
		states := []string{ready}
		if kind == "realdebrid" {
			states = []string{"waiting_files_selection", ready}
		}
		for _, download := range []bool{true, false} {
			for _, script := range scripts[kind] {
				rows = append(rows, parityRow{kind: kind, download: download, files: film, states: script})
			}
			rows = append(rows,
				parityRow{kind: kind, download: download, episode: true, files: []string{"Show.S01E02.mkv"}, states: states},
				// Keep's chooser refuses an unnumbered file the old one takes;
				// the old code is shown its own chooser refusing.
				parityRow{kind: kind, download: download, episode: true, files: []string{"Show.Special.Feature.mkv"}, filesBefore: []string{"Show.S01E05.mkv"}, states: states},
				parityRow{kind: kind, download: download, files: film, states: privateStates[kind], private: true})
			// The add request refused at its last check: here by the add's
			// Authorize, on the base by Keep switched off at that check.
			rows = append(rows, parityRow{kind: kind, download: download, files: film, states: []string{ready}, refused: true})
			if kind != "torbox" { // TorBox adds without reading its listing first
				rows = append(rows, parityRow{kind: kind, download: download, files: film, states: []string{ready}, listed: true})
			}
			// Real-Debrid and TorBox upload the torrent file; Offcloud sends
			// the magnet whatever the source, and the fixture serves no
			// AllDebrid upload.
			if kind == "realdebrid" || kind == "torbox" {
				rows = append(rows, parityRow{kind: kind, download: download, files: film, states: []string{ready}, upload: true})
			}
			if kind == "realdebrid" {
				rows = append(rows,
					parityRow{kind: kind, download: download, episode: true, files: []string{"Show.S01E01.mkv", "Show.S01E02.mkv", "Show.S01E03.mkv", "Show.S01E02.nfo"}, states: states},
					parityRow{kind: kind, download: download, files: film, states: []string{"waiting_files_selection", "downloading"}, special: "regone"},
					parityRow{kind: kind, download: download, files: film, states: []string{"waiting_files_selection", "downloading"}, special: "recreated"})
			}
		}
	}
	base := slices.Clone(rows)
	for _, v := range [][2]bool{{true, false}, {false, true}, {true, true}} {
		for _, r := range base {
			r.budget, r.remove = v[0], v[1]
			rows = append(rows, r)
		}
	}
	return rows
}

// parityStep is the state of both answer stores when a request arrives at
// the provider, or after an add returned ("add returned", with the class
// of its error).
type parityStep struct {
	Request  string `json:"request"`
	Err      string `json:"err,omitempty"`
	Answers  string `json:"answers"`
	Torrents string `json:"torrents"`
	Learned  string `json:"learned"`
	Known    string `json:"known"`
	Removes  int32  `json:"removes"`
}

type parityTrace struct {
	Steps []parityStep `json:"steps"`
}

var parityStart = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

const (
	// parityAdds caps the adds one conversation may take.
	parityAdds = 4
	// parityGap moves the clock between adds past every answer's expiry.
	parityGap = 7 * time.Hour
)

// paritySince names t as the time from the start of the conversation.
func paritySince(t time.Time) string {
	if t.IsZero() {
		return "zero"
	}
	return t.Sub(parityStart).String()
}

// parityErrClass names the sentinels err wraps, and a pending item's id.
func parityErrClass(err error) string {
	if err == nil {
		return "nil"
	}
	var out []string
	for _, c := range []struct {
		name string
		err  error
	}{
		{"not-cached", core.ErrNotCached}, {"wrong-content", core.ErrWrongContent}, {"release-rejected", core.ErrReleaseRejected},
		{"budget", core.ErrBudgetExhausted}, {"not-available", core.ErrNotAvailable}, {"download-limit", core.ErrDownloadLimit},
		{"source-unavailable", core.ErrSourceUnavailable}, {"waiting-for-slot", core.ErrWaitingForSlot},
		{"pending", ErrPending}, {"gone", ErrGone}, {"blocked", ErrBlocked}, {"blocked-hash", ErrBlockedHash}, {"too-large", ErrTooLarge},
		{"transport", ErrTransport}, {"rate-limited", ErrRateLimited}, {"transient", ErrTransient}, {"auth", ErrAuth},
		{"add-refused", ErrAddRefused}, {"keep-off", ErrKeepAddsOff}, {"canceled", context.Canceled}, {"deadline", context.DeadlineExceeded},
	} {
		if errors.Is(err, c.err) {
			out = append(out, c.name)
		}
	}
	if id := pendingTorrent(err); id != "" {
		out = append(out, "item="+id)
	}
	if q, ok := pendingQueue(err); ok {
		out = append(out, "queue="+q.queuedID)
	}
	if len(out) == 0 {
		return "other"
	}
	return strings.Join(out, ",")
}

// parityCredential reports a request field that carries a credential.
func parityCredential(k string) bool {
	switch strings.ToLower(k) {
	case "apikey", "agent", "key", "token", "auth_token", "api_key":
		return true
	}
	return false
}

// parityRequest names a request without its credentials: method, path,
// query, and its form or body (a file part by the hash of its bytes). The
// body is left for the server to read.
func parityRequest(r *http.Request) string {
	q := r.URL.Query()
	for k := range q {
		if parityCredential(k) {
			q.Del(k)
		}
	}
	line := r.Method + " " + r.URL.Path + "?" + q.Encode()
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	if len(body) == 0 {
		return line
	}
	mt, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case mt == "application/x-www-form-urlencoded":
		form, _ := url.ParseQuery(string(body))
		for k := range form {
			if parityCredential(k) {
				form.Del(k)
			}
		}
		return line + " form " + form.Encode()
	case strings.HasPrefix(mt, "multipart/"):
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		var parts []string
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			v, _ := io.ReadAll(p)
			switch {
			case parityCredential(p.FormName()):
			case p.FileName() != "":
				parts = append(parts, fmt.Sprintf("%s=file:%x", p.FormName(), sha256.Sum256(v)))
			default:
				parts = append(parts, p.FormName()+"="+string(v))
			}
		}
		sort.Strings(parts)
		return line + " multipart " + strings.Join(parts, "&")
	}
	return line + fmt.Sprintf(" body:%x", sha256.Sum256(body))
}

// runParity runs row's conversation through keepAdd (the add as the code
// under test makes it) and records the trace. before selects the old
// code's conversation (the chooser exception's files).
func runParity(t *testing.T, row parityRow, before bool, keepAdd func(context.Context, *Service, string, KeepAdd) error) parityTrace {
	t.Helper()
	old := keepClaimWait
	keepClaimWait = time.Hour
	t.Cleanup(func() { keepClaimWait = old })
	state := "cleanup" // cached-only: uncached trials are removed
	if row.download {
		state = "ready"
	}
	f := newLifecycle(t, row.kind, state)
	f.clock = &testClock{t: parityStart}
	f.cached.Store(true)
	f.listed.Store(row.listed)
	files := row.files
	if before && row.filesBefore != nil {
		files = row.filesBefore
	}
	db := store.OpenTest(t)
	var s *Service
	var mu sync.Mutex
	var trace parityTrace
	var addReturned chan struct{}
	reads, selected := 0, false
	item, listedOnce := "77", false
	normalize := func(v string) string {
		for _, names := range [][]string{row.files, row.filesBefore} {
			for i, name := range names {
				v = strings.ReplaceAll(v, name, fmt.Sprintf("FILE%d", i))
			}
		}
		return v
	}
	snapshot := func(req, errClass string) parityStep {
		st := parityStep{Request: normalize(req), Err: errClass, Removes: f.removes.Load()}
		if s == nil {
			return st
		}
		st.Answers = normalize(parityTable(t, db, "debrid_answers"))
		st.Torrents = normalize(parityTable(t, db, "debrid_torrents"))
		e := s.active()[0]
		var learned []string
		e.api.mu.Lock()
		if e.api.learned != nil {
			for k, a := range e.api.learned.All() {
				learned = append(learned, fmt.Sprintf("%s|%s=verdict:%s id:%s files:%v expires:%s retry:%d fill:%s",
					k.hash, k.file, a.verdict, a.torrentID, a.files, paritySince(a.expires), a.retryAfter, a.fileFill))
			}
		}
		e.api.mu.Unlock()
		sort.Strings(learned)
		st.Learned = normalize(strings.Join(learned, ";"))
		s.knownMu.Lock()
		var known []string
		for k, v := range s.known {
			known = append(known, fmt.Sprintf("%s=cached:%t refused:%t uncertain:%t hint:%t until:%s observed:%s",
				k, v.cached, v.refused, v.checkUncertain, v.hint, paritySince(v.until), paritySince(v.observed)))
		}
		s.knownMu.Unlock()
		sort.Strings(known)
		st.Known = normalize(strings.Join(known, ";"))
		return st
	}
	next := func() string {
		if len(row.states) == 0 {
			t.Fatalf("an item read in a conversation that scripts none: %d", reads)
		}
		st := row.states[min(reads, len(row.states)-1)]
		reads++
		return st
	}
	rdFilesJSON := func() string {
		var out []string
		for i, name := range files {
			sel := 0
			if selected {
				sel = 1
			}
			out = append(out, fmt.Sprintf(`{"id":%d,"path":"/%s","bytes":%d,"selected":%d}`, i+1, name, 2000000000-i, sel))
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		trace.Steps = append(trace.Steps, snapshot(parityRequest(r), ""))
		q := r.URL.Query()
		switch {
		case row.special == "regone" && r.URL.Path == "/torrents" && r.Method == http.MethodGet:
			// The item is listed once, then gone from the listing.
			if !listedOnce {
				listedOnce = true
				fmt.Fprintf(w, `[{"id":"77","hash":"%s","status":"waiting_files_selection"}]`, f.cur())
			} else {
				fmt.Fprint(w, "[]")
			}
		case row.special != "" && r.URL.Path == "/torrents/selectFiles/77":
			http.NotFound(w, r)
			item = "78"
		case row.special != "" && r.URL.Path == "/torrents/addMagnet":
			f.adds.Add(1)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"id":"%s"}`, item)
		case r.URL.Path == "/torrents/info/"+item:
			st := next()
			links := "[]"
			if st == "downloaded" {
				var l []string
				for i := range files {
					l = append(l, fmt.Sprintf(`"https://rd.example/f%d"`, i))
				}
				links = "[" + strings.Join(l, ",") + "]"
				selected = true
			}
			fmt.Fprintf(w, `{"id":"%s","hash":"%s","status":"%s","files":%s,"links":%s}`, item, f.cur(), st, rdFilesJSON(), links)
		case strings.HasPrefix(r.URL.Path, "/torrents/selectFiles/"):
			selected = true
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/v4.1/magnet/status" && q.Get("id") == "77":
			fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":77,"hash":"%s","statusCode":%s}]}}`, f.cur(), next())
		case r.URL.Path == "/v4/magnet/files":
			fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":"77","files":[{"n":"%s","s":2000000000,"l":"https://alldebrid.com/f/film"}]}]}}`, files[0])
		case r.URL.Path == "/torrents/createtorrent" && row.states[0] == "queued":
			// TorBox answers with a queue entry instead of an item.
			next()
			f.adds.Add(1)
			tbOK(w, fmt.Sprintf(`{"queued_id":555,"hash":"%s","current_active_downloads":3}`, f.cur()))
		case r.URL.Path == "/queued/getqueued" && row.states[0] == "queued":
			tbOK(w, fmt.Sprintf(`[{"id":555,"hash":"%s","name":"Film","type":"torrent"}]`, f.cur()))
		case r.URL.Path == "/torrents/mylist" && q.Get("id") == "77":
			parts := strings.Split(next(), ":")
			tbOK(w, fmt.Sprintf(`{"id":77,"hash":"%s","created_at":"%s","download_state":"%s","download_present":%t,"download_finished":%t,"files":[{"id":1,"name":"%s","size":2000000000}]}`,
				f.cur(), parityStart.Format(time.RFC3339), parts[0], parts[1] == "1", parts[2] == "1", files[0]))
		case r.URL.Path == "/cloud/status":
			fmt.Fprintf(w, `{"status":"%s"}`, next())
		case r.URL.Path == "/cloud/explore/77":
			fmt.Fprintf(w, `[{"id":"1","path":"%s","size":2000000000,"url":"https://cdn.example/film"}]`, files[0])
		default:
			return false
		}
		return true
	})
	s = parityService(t, f, db, row.remove)
	keepAll(s)
	if !before && row.kind == "alldebrid" && !row.download {
		// Observe the deferred status read and delete after the add has
		// finished updating its caches, so their snapshots are reproducible.
		setBeforeWrite(s.claims, func(ctx context.Context) bool {
			if ctx.Value(claimOpKindKey{}) == "removing" {
				mu.Lock()
				done := addReturned
				mu.Unlock()
				<-done
			}
			return true
		})
	}
	rel := keepFilm()
	if row.episode {
		rel = keepEpisode()
	}
	rel.Private = row.private
	if row.upload {
		data := []byte("d4:infod4:name4:Filmee")
		meta, err := newznab.ParseTorrent(data)
		if err != nil {
			t.Fatal(err)
		}
		f.hash.Store(meta.InfoHash)
		rel.InfoHash = meta.InfoHash
		rel.SetTorrentSource(bareMagnet(meta.InfoHash), data)
	}
	for add := 0; ; add++ {
		req := KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: row.download}
		var refusal func(error) error
		if row.refused {
			refusal = parityRefuse(s, &req)
		}
		ctx := t.Context()
		if row.budget {
			// A background add answers from lists read recently: Real-Debrid
			// refuses without one, and TorBox reads one beside the add, in an
			// order that varies from run to run. A foreground lookup reads the
			// account's list first, so every run sees the same requests. This
			// only orders the test's reads; the add path is unchanged.
			_, _ = s.active()[0].p.Find(ctx, rel.InfoHash)
			ctx = core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
		}
		mu.Lock()
		readsBefore := reads
		addReturned = make(chan struct{})
		mu.Unlock()
		err := keepAdd(ctx, s, s.active()[0].config().ID, req)
		close(addReturned)
		if refusal != nil {
			if rerr := refusal(err); rerr != nil {
				t.Error(rerr)
			}
		}
		flushClaims(t, s.claims)
		if row.remove || row.kind == "alldebrid" && !row.download {
			// A removal decided once the add's claim is known runs off the
			// add: it is over before the state is read.
			s.cleanups.Wait()
			flushClaims(t, s.claims)
		}
		mu.Lock()
		trace.Steps = append(trace.Steps, snapshot("add returned", parityErrClass(err)))
		// A background add may stop before the item is read at all (a
		// refusal or a wait): the conversation ends there.
		done := reads >= len(row.states) || parityDeviations[row.name()] != "" || row.refused || row.budget && reads == readsBefore
		mu.Unlock()
		if done {
			break
		}
		if add+1 == parityAdds {
			t.Fatalf("%d of %d scripted states served after %d adds", reads, len(row.states), parityAdds)
		}
		f.clock.add(parityGap)
	}
	s.Close()
	// The mock server may still be finishing a request after the service closes.
	mu.Lock()
	defer mu.Unlock()
	return parityTrace{Steps: slices.Clone(trace.Steps)}
}

// parityService is the fixture's service with polls enough for an answer
// to change between them.
func parityService(t *testing.T, f *lifecycleAccount, db *sql.DB, remove bool) *Service {
	opts := fastOpts(f.url)
	opts.Now = f.clock.now
	cfg := config.Debrid{RemoveUncached: remove || f.state.Load() == "cleanup",
		Providers: []config.DebridProvider{{ID: "account", Kind: f.kind, Enabled: true, APIKey: testKey}}}
	s := NewService(cfg, Options{DB: db, UncachedTTL: time.Second, Now: f.clock.now, ProviderOptions: opts,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), InstallID: claimTestInstall})
	t.Cleanup(s.Close)
	return s
}

// parityTable is every row of table, in a stable order.
func parityTable(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	rows, err := db.Query(`SELECT * FROM ` + table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for i, v := range vals {
			if bs, ok := v.([]byte); ok {
				v = string(bs)
			}
			fmt.Fprintf(&b, "%s=%v,", cols[i], v)
		}
		out = append(out, b.String())
	}
	slices.Sort(out)
	return strings.Join(out, ";")
}

func TestKeepAddMatchesBase(t *testing.T) {
	rows := parityRows()
	if *keepParityRecord {
		recordParity(t, rows)
		return
	}
	data, err := os.ReadFile(parityGolden)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]parityTrace
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(rows) {
		t.Fatalf("%d recorded traces for %d rows", len(want), len(rows))
	}
	for _, row := range rows {
		t.Run(row.name(), func(t *testing.T) {
			w, ok := want[row.name()]
			if !ok {
				t.Fatal("no recorded trace")
			}
			w = parityCleanupTrace(t, row, w, want)
			got := runParity(t, row, false, parityKeepAdd)
			if refused := parityDeviations[row.name()]; refused != "" {
				checkDeviation(t, got, w, refused)
				return
			}
			for i := range max(len(got.Steps), len(w.Steps)) {
				var g, e parityStep
				if i < len(got.Steps) {
					g = got.Steps[i]
				}
				if i < len(w.Steps) {
					e = w.Steps[i]
				}
				if row.refused && g.Request == "add returned" {
					// The refusal's own error differs by design: the base's
					// was Keep switched off; here it is the add's denial
					// (checked by parityRefuse). Everything else is compared.
					if e.Err != "not-available,keep-off" {
						t.Fatalf("the base's refusal: %q", e.Err)
					}
					g.Err, e.Err = "", ""
				}
				if g != e {
					t.Fatalf("step %d differs from the base:\n got  %+v\n want %+v", i, g, e)
				}
			}
		})
	}
}

// parityCleanupTrace applies the two audited cleanup changes to the old
// traces while continuing to compare every request, state snapshot and
// return. These were single-state cached-only trials in the base.
func parityCleanupTrace(t *testing.T, row parityRow, base parityTrace, goldens map[string]parityTrace) parityTrace {
	t.Helper()
	if row.download || len(row.states) != 1 || len(base.Steps) < 2 {
		return base
	}
	i := len(base.Steps) - 2
	remove, result := base.Steps[i], base.Steps[i+1]
	switch {
	case row.kind == "alldebrid" && remove.Request == "POST /v4/magnet/delete? form id=77":
		// A fresh receipt still permits the delete. It now follows an exact
		// status read and both requests see the acquisition's settled caches.
		read := result
		read.Request, read.Err, read.Removes = "GET /v4.1/magnet/status?id=77", "", 0
		remove = read
		remove.Request = "POST /v4/magnet/delete? form id=77"
		base.Steps = append(slices.Clone(base.Steps[:i]), read, remove, result)
	case row.kind == "torbox" && strings.HasPrefix(remove.Request, "POST /torrents/controltorrent?"):
		// TorBox's time-based proof no longer permits the delete. The
		// counterpart that retained this item already records its pending
		// error, caches and item ID. The prefix remains the cached-only wire.
		download := row
		download.download = true
		kept := goldens[download.name()].Steps
		if len(kept) == 0 || kept[len(kept)-1].Request != "add returned" || kept[len(kept)-1].Removes != 0 {
			t.Fatalf("no retained result for %s", download.name())
		}
		base.Steps = append(slices.Clone(base.Steps[:i]), kept[len(kept)-1])
	}
	return base
}

// parityDeviations are the conversations where a Keep add here stops at a
// request the base sent, by the one-add boundary's rules: the row's name
// and the request refused.
var parityDeviations = func() map[string]string {
	m := map[string]string{}
	for _, mode := range []string{"download", "cached-only"} {
		for _, v := range []string{"", "+budget", "+remove", "+budget+remove"} {
			// A selection on an item the add did not create (found listed).
			m["realdebrid/"+mode+v+"/regone/waiting_files_selection>downloading"] = "POST /torrents/selectFiles/77"
		}
	}
	return m
}()

// checkDeviation checks a conversation the boundary stops: the same as the
// base up to the refused request, which does not leave; the add then
// returns with nothing more sent, written or removed.
func checkDeviation(t *testing.T, got, want parityTrace, refused string) {
	t.Helper()
	k := slices.IndexFunc(want.Steps, func(st parityStep) bool { return strings.HasPrefix(st.Request, refused) })
	if k < 0 {
		t.Fatalf("the base never sent %q", refused)
	}
	if len(got.Steps) != k+1 || !slices.Equal(got.Steps[:k], want.Steps[:k]) {
		t.Fatalf("steps differ from the base before the refused request:\n got  %+v\n want %+v", got.Steps, want.Steps[:k])
	}
	end, before := got.Steps[k], want.Steps[k]
	if end.Request != "add returned" || end.Answers != before.Answers || end.Torrents != before.Torrents ||
		end.Learned != before.Learned || end.Known != before.Known || end.Removes != before.Removes {
		t.Fatalf("after the refused request:\n got  %+v\n want the state before it %+v", end, before)
	}
}

// recordParity writes the traces of rows, one per line, in name order.
func recordParity(t *testing.T, rows []parityRow) {
	out := map[string]parityTrace{}
	for _, row := range rows {
		t.Run(row.name(), func(t *testing.T) {
			out[row.name()] = runParity(t, row, true, parityKeepAdd)
		})
	}
	names := make([]string, 0, len(out))
	for k := range out {
		names = append(names, k)
	}
	sort.Strings(names)
	b := []byte("{\n")
	for i, k := range names {
		kb, _ := json.Marshal(k)
		vb, err := json.Marshal(out[k])
		if err != nil {
			t.Fatal(err)
		}
		b = append(append(append(b, kb...), ": "...), vb...)
		if i < len(names)-1 {
			b = append(b, ',')
		}
		b = append(b, '\n')
	}
	b = append(b, '}', '\n')
	if err := os.WriteFile(parityGolden, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// parityKeepAdd is a Keep add as this code makes it, its add and
// selection authorized.
func parityKeepAdd(ctx context.Context, s *Service, id string, req KeepAdd) error {
	_, err := s.AcquireForKeep(ctx, id, keepAuthorized(req))
	return err
}

// longClaimWait lets Keep's removal wait for its claim's own writes as
// long as they take, so a test does not depend on how fast they are.
const longClaimWait = time.Hour

// keepIntercept answers some requests before the lifecycle fixture does.
type keepIntercept struct {
	f *lifecycleAccount
	h func(w http.ResponseWriter, r *http.Request) bool
}

func (k keepIntercept) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if k.h(w, r) {
		return
	}
	k.f.ServeHTTP(w, r)
}

// intercept serves f's account through h first; call before f.service.
func intercept(t *testing.T, f *lifecycleAccount, h func(w http.ResponseWriter, r *http.Request) bool) {
	t.Helper()
	srv := httptest.NewServer(keepIntercept{f, h})
	t.Cleanup(srv.Close)
	f.url = srv.URL
}

func keepFilm() core.Release {
	return core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Film"}
}

func keepEpisode() core.Release {
	return core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Show.S01", Target: &core.ReleaseTarget{Season: 1, Episode: 2}}
}
