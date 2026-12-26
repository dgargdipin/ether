package arrdownload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type fakeSources struct{ pin func() }

func (fakeSources) Prepare(_ context.Context, grab Grab) (Prepared, error) {
	name := "Example.2024.1080p"
	if grab.URL == "magnet:pack" || grab.URL == "magnet:outage" {
		name = "Example.S01.1080p"
	}
	if grab.URL == "magnet:missing" || string(grab.Data) == "dead" {
		return Prepared{ID: "missing", Name: name}, errors.New("Release is unavailable")
	}
	if grab.URL == "magnet:outage" {
		return Prepared{ID: "cache123", Name: name, Release: core.Release{ID: "outage"}}, nil
	}
	return Prepared{ID: "cache123", Name: name, Release: core.Release{Protocol: grab.Protocol, Name: name}}, nil
}

func (fakeSources) Resolve(_ context.Context, _ string, grab Prepared) ([]File, error) {
	if grab.Release.ID == "outage" {
		return nil, errors.New("Provider is unavailable")
	}
	first := File{Name: grab.Name + ".mkv", Size: 10, Release: grab.Release}
	if grab.Name == "Example.S01.1080p" {
		first.Name = "Example.S01E01.1080p.mkv"
		return []File{first, {Name: "Example.S01E02.1080p.mkv", Size: 10, Release: grab.Release}}, nil
	}
	return []File{first}, nil
}

func (s fakeSources) Pin(_ context.Context, _ string, files []File) error {
	if s.pin != nil && len(files) == 2 {
		s.pin()
	}
	return nil
}

type media struct{ *strings.Reader }

func (m media) Name() string      { return "movie.mkv" }
func (m media) ReleaseID() string { return "test" }
func (m media) Close() error      { return nil }

func (fakeSources) Open(context.Context, core.Release) (core.MediaSource, error) {
	return media{strings.NewReader("stream-data")}, nil
}

func TestArrDownloadGrab(t *testing.T) {
	ctx := context.Background()
	row := config.ArrIntegration{ID: "home", Kind: "sonarr", Mode: "full",
		DownloadClient: config.ArrDownloadClient{CompletedPath: t.TempDir(), RemotePath: "/downloads"},
	}
	svc := &Service{DB: store.OpenTest(t), Lookup: func(id string) (config.ArrIntegration, bool) { return row, id == row.ID }}
	other := &Service{DB: svc.DB, Source: fakeSources{}, Lookup: svc.Lookup}
	firstPin := true
	svc.Source = fakeSources{pin: func() {
		if !firstPin {
			return
		}
		firstPin = false
		c, _ := other.Connection(ctx, row.ID)
		_, err := other.Add(ctx, c, Grab{Protocol: core.ProtocolTorrent, URL: "magnet:pack"})
		if err != nil {
			t.Errorf("second writer after commit: %v", err)
		}
	}}
	server := httptest.NewServer(Handler{Backend: svc})
	t.Cleanup(server.Close)
	row.DownloadClient.EtherURL = server.URL
	secret, err := svc.Secret(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	client.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	qb := server.URL + Prefix + row.ID + "/qb/api/v2/"
	sab := server.URL + Prefix + row.ID + "/sab/api?apikey=" + url.QueryEscape(secret)
	send := func(request *http.Request, status int) []byte {
		t.Helper()
		res, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if res.StatusCode != status || err != nil {
			t.Fatalf("%s: %d %s (%v)", request.URL.Path, res.StatusCode, data, err)
		}
		return data
	}
	req := func(method, target string, data io.Reader) *http.Request {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, method, target, data)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	formRequest := func(target string, values url.Values, status int) []byte {
		t.Helper()
		r := req(http.MethodPost, target, strings.NewReader(values.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return send(r, status)
	}
	uploadRequest := func(target, field, name, content string) []byte {
		t.Helper()
		var buf bytes.Buffer
		mp := multipart.NewWriter(&buf)
		w, err := mp.CreateFormFile(field, name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
		if err = mp.Close(); err != nil {
			t.Fatal(err)
		}
		r := req(http.MethodPost, target, &buf)
		r.Header.Set("Content-Type", mp.FormDataContentType())
		return send(r, http.StatusOK)
	}
	send(req(http.MethodGet, qb+"app/webapiVersion", nil), http.StatusForbidden)
	formRequest(qb+"auth/login", url.Values{"username": {"ether"}, "password": {secret}}, http.StatusOK)
	formRequest(qb+"torrents/add", url.Values{"urls": {"magnet:pack"}, "category": {"ether"}}, http.StatusOK)
	info := send(req(http.MethodGet, qb+"torrents/info?category=ether", nil), http.StatusOK)
	if !strings.Contains(string(info), `"content_path":"/downloads/home/cache123/Example.S01.1080p"`) || !strings.Contains(string(info), `"state":"pausedUP"`) {
		t.Fatal(string(info))
	}
	folder := filepath.Join(row.DownloadClient.CompletedPath, row.ID, "cache123", "Example.S01.1080p")
	if list, err := os.ReadDir(folder); err != nil || len(list) != 2 {
		t.Fatalf("pack files: %v, %v", list, err)
	}
	file := filepath.Join(folder, "Example.S01E02.1080p.mkv.strm")
	link, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse(strings.TrimSpace(string(link)))
	if err != nil {
		t.Fatal(err)
	}
	exact, err := svc.ResolveSTRM(ctx, row.ID, uri)
	if err != nil || exact.Name != "Example.S01.1080p" {
		t.Fatalf("internal STRM: %+v, %v", exact, err)
	}
	tampered := *uri
	tampered.Host = "elsewhere.example"
	if _, err := svc.ResolveSTRM(ctx, row.ID, &tampered); err == nil {
		t.Fatal("accepted a URL on another origin")
	}
	tampered = *uri
	tampered.RawQuery = "token=bad"
	if _, err := svc.ResolveSTRM(ctx, row.ID, &tampered); err == nil {
		t.Fatal("accepted an invalid token")
	}
	formRequest(qb+"torrents/delete", url.Values{"hashes": {"cache123"}, "deleteFiles": {"false"}}, http.StatusOK)
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
	formRequest(qb+"torrents/add", url.Values{"urls": {"magnet:outage"}}, http.StatusOK)
	if _, err := svc.ResolveSTRM(ctx, row.ID, uri); err != nil {
		t.Fatalf("retry broke the imported link: %v", err)
	}
	formRequest(qb+"torrents/add", url.Values{"urls": {"magnet:pack"}}, http.StatusOK)
	imported := filepath.Join(t.TempDir(), "imported.strm")
	if err := os.WriteFile(imported, link, 0o600); err != nil {
		t.Fatal(err)
	}
	formRequest(qb+"torrents/delete", url.Values{"hashes": {"cache123"}, "deleteFiles": {"true"}}, http.StatusOK)
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Stat(imported); err != nil {
		t.Fatal(err)
	}
	r := req(http.MethodGet, strings.TrimSpace(string(link)), nil)
	r.Header.Set("Range", "bytes=0-5")
	if data := send(r, http.StatusPartialContent); string(data) != "stream" {
		t.Fatal(string(data))
	}

	if result := formRequest(qb+"torrents/add", url.Values{"urls": {"magnet:missing"}}, http.StatusUnprocessableEntity); !strings.Contains(string(result), "unavailable") {
		t.Fatal(string(result))
	}
	uploadRequest(qb+"torrents/add", "torrents", "Movie.torrent", "torrent")

	success := uploadRequest(sab+"&mode=addfile&cat=ether", "name", "Movie.nzb", "live")
	var added struct {
		IDs []string `json:"nzo_ids"`
	}
	if json.Unmarshal(success, &added) != nil || len(added.IDs) != 1 {
		t.Fatal(string(success))
	}
	for _, id := range added.IDs {
		file := filepath.Join(row.DownloadClient.CompletedPath, row.ID, id, "Example.2024.1080p", "Example.2024.1080p.mkv.strm")
		if _, err := os.Stat(file); err != nil {
			t.Fatal(err)
		}
	}
	uploadRequest(sab+"&mode=addfile&cat=ether", "name", "Bad.nzb", "dead")
	history := send(req(http.MethodGet, sab+"&mode=history&category=ether", nil), http.StatusOK)
	if !strings.Contains(string(history), `"status":"Failed"`) || !strings.Contains(string(history), `"status":"Completed"`) {
		t.Fatal(string(history))
	}
	kept := filepath.Join(row.DownloadClient.CompletedPath, row.ID, added.IDs[0], "Example.2024.1080p", "Example.2024.1080p.mkv.strm")
	send(req(http.MethodGet, sab+"&mode=history&name=delete&del_files=0&value="+added.IDs[0], nil), http.StatusOK)
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("delete with del_files=0 removed the published file: %v", err)
	}
	send(req(http.MethodGet, sab+"&mode=history&name=delete&del_files=1&value="+added.IDs[0], nil), http.StatusOK)
	history = send(req(http.MethodGet, sab+"&mode=history", nil), http.StatusOK)
	if strings.Contains(string(history), added.IDs[0]) {
		t.Fatal(string(history))
	}
}

func TestVideoFilesKeepLongNamesAndSeasonFolders(t *testing.T) {
	files, err := videoFiles([]File{
		{Name: "Season 01/Episode 01.mkv"},
		{Name: "Season 02/Episode 01.mkv"},
		{Name: strings.Repeat("é", 125) + ".mkv"},
	})
	if err != nil || len(files) != 3 {
		t.Fatalf("files=%+v, error=%v", files, err)
	}
	if files[0].Name == files[1].Name || !strings.HasSuffix(files[2].Name, ".mkv") || len(streamFilename(files[2].Name)) > 255 {
		t.Fatalf("unusable published names: %+v", files)
	}
}

func TestTruncateAndSafeNameBounds(t *testing.T) {
	// Multi-byte UTF-8 boundary and trailing dots/spaces after cut.
	stem := strings.Repeat("é", 120) + ".... " + strings.Repeat("a", 40)
	got := truncateName(stem, ".mkv", 240)
	if len(got) > 240 || !utf8.ValidString(got) || !strings.HasSuffix(got, ".mkv") {
		t.Fatalf("invalid truncated name: len=%d valid=%v got=%q", len(got), utf8.ValidString(got), got)
	}
	if strings.HasSuffix(strings.TrimSuffix(got, ".mkv"), ".") || strings.HasSuffix(strings.TrimSuffix(got, ".mkv"), " ") {
		t.Fatalf("truncated stem kept trailing dot/space: %q", got)
	}
	// Limit smaller than suffix must never panic.
	if got := truncateName("movie", ".mkv", 2); got != ".mkv" {
		t.Fatalf("small limit = %q, want .mkv", got)
	}
	// All dots before truncation cut falls back cleanly.
	if got := safeName("a" + strings.Repeat(".", 250) + "b"); got != "a" {
		t.Fatalf("safeName with dot run = %q, want a", got)
	}
}

type timedOutSources struct{ fakeSources }

func (timedOutSources) Resolve(context.Context, string, Prepared) ([]File, error) {
	return nil, fmt.Errorf("checking the file: %w", context.DeadlineExceeded)
}

func TestSABImportTimeoutCanBeRetried(t *testing.T) {
	ctx := context.Background()
	row := config.ArrIntegration{ID: "home", Kind: "sonarr", Mode: "full",
		DownloadClient: config.ArrDownloadClient{CompletedPath: t.TempDir(), RemotePath: "/downloads", EtherURL: "http://ether.test"}}
	svc := &Service{DB: store.OpenTest(t), Source: timedOutSources{},
		Lookup: func(id string) (config.ArrIntegration, bool) { return row, id == row.ID }}
	secret, err := svc.Secret(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := svc.Connection(ctx, row.ID)
	if !ok {
		t.Fatal("no download connection")
	}
	request := func() map[string]any {
		t.Helper()
		target := Prefix + row.ID + "/sab/api?mode=addurl&name=fixture&apikey=" + url.QueryEscape(secret)
		w := httptest.NewRecorder()
		Handler{Backend: svc}.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := request(); got["status"] != false || got["error"] != errUsenetImportTimeout.Error() {
		t.Fatalf("timeout response = %v", got)
	}
	jobs, err := svc.History(ctx, c, core.ProtocolUsenet, HistoryFilter{})
	if err != nil || len(jobs) != 0 {
		t.Fatalf("timeout recorded as a completed or failed job: %+v, %v", jobs, err)
	}
	svc.Source = fakeSources{}
	if got := request(); got["status"] != true {
		t.Fatalf("retry response = %v", got)
	}
}
