package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestArrDownloadCachedTorrentFiles(t *testing.T) {
	const hash = "0123456789012345678901234567890123456789"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrents/checkcached":
			fmt.Fprintf(w, `{"success":true,"data":{"%s":{}}}`, hash)
		case "/torrents/mylist":
			if r.URL.Query().Get("id") == "" {
				io.WriteString(w, `{"success":true,"data":[]}`)
				return
			}
			fmt.Fprintf(w, `{"success":true,"data":{"id":91,"hash":"%s","name":"Example.S01.1080p","download_present":true,"download_finished":true,"files":[{"id":0,"name":"Example.S01E01.1080p.mkv","size":9999999,"mimetype":"video/x-matroska"},{"id":1,"name":"Example.S01E02.1080p.mkv","size":20000000,"mimetype":"video/x-matroska"}]}}`, hash)
		case "/torrents/createtorrent":
			io.WriteString(w, `{"success":true,"data":{"torrent_id":91}}`)
		case "/torrents/requestdl":
			fmt.Fprintf(w, `{"success":true,"data":"http://%s/media.mkv"}`, r.Host)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	svc := debrid.NewService(config.Debrid{CachedOnly: true, Providers: []config.DebridProvider{
		{ID: "torbox", Kind: "torbox", Name: "Test TorBox", APIKey: "test-key", Enabled: true},
	}}, debrid.Options{ProviderOptions: debrid.ProviderOptions{BaseURL: server.URL, HTTPClient: server.Client()}})
	engine := debrid.NewEngine(svc, debrid.EngineOptions{})
	defer engine.Close()
	src := arrDownloadSource{app: &App{debrid: svc}}
	ctx := context.Background()
	prepared, err := src.Prepare(ctx, arrdownload.Grab{
		Protocol: core.ProtocolTorrent, URL: "magnet:?xt=urn:btih:" + hash + "&dn=Example.S01.1080p",
	})
	if err != nil || prepared.ID != hash {
		t.Fatalf("prepare: %+v, %v", prepared, err)
	}
	files, err := src.Resolve(ctx, "sonarr", prepared)
	if err != nil || len(files) != 2 {
		t.Fatalf("resolve: %+v, %v", files, err)
	}
	for _, file := range files {
		if file.Release.InfoHash != hash || file.Release.Target.ExactFile != file.Name {
			t.Fatalf("file not pinned to its original torrent member: %+v", file)
		}
	}
}

// TestArrDownloadAddIsUnmarkedPlay drives a Sonarr/Radarr grab through the
// download client's Add down to the debrid add gate: the census must count
// it as a Play no marker vouches for. If a marker is added upstream, this
// fails: update the census notes (Keep step 1) with it.
func TestArrDownloadAddIsUnmarkedPlay(t *testing.T) {
	const hash = "1123456789012345678901234567890123456789"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrents/checkcached":
			fmt.Fprintf(w, `{"success":true,"data":{"%s":{}}}`, hash)
		case "/torrents/mylist":
			if r.URL.Query().Get("id") == "" {
				io.WriteString(w, `{"success":true,"data":[]}`)
				return
			}
			fmt.Fprintf(w, `{"success":true,"data":{"id":92,"hash":"%s","name":"Example.2024.1080p","download_present":true,"download_finished":true,"files":[{"id":0,"name":"Example.2024.1080p.mkv","size":9999999,"mimetype":"video/x-matroska"}]}}`, hash)
		case "/torrents/createtorrent":
			io.WriteString(w, `{"success":true,"data":{"torrent_id":92}}`)
		case "/torrents/requestdl":
			fmt.Fprintf(w, `{"success":true,"data":"http://%s/media.mkv"}`, r.Host)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	svc := debrid.NewService(config.Debrid{CachedOnly: true, Providers: []config.DebridProvider{
		{ID: "torbox", Kind: "torbox", Name: "Test TorBox", APIKey: "test-key", Enabled: true},
	}}, debrid.Options{ProviderOptions: debrid.ProviderOptions{BaseURL: server.URL, HTTPClient: server.Client()}})
	row := config.ArrIntegration{ID: "home", Kind: "radarr", Mode: "full",
		DownloadClient: config.ArrDownloadClient{CompletedPath: t.TempDir(), RemotePath: "/downloads", EtherURL: "http://ether.test"}}
	downloads := &arrdownload.Service{DB: store.OpenTest(t), Source: arrDownloadSource{app: &App{debrid: svc}},
		Lookup: func(id string) (config.ArrIntegration, bool) { return row, id == row.ID }}
	ctx := context.Background()
	if _, err := downloads.Secret(ctx, row.ID); err != nil {
		t.Fatal(err)
	}
	c, ok := downloads.Connection(ctx, row.ID)
	if !ok {
		t.Fatal("no download connection")
	}
	before := lane.Unmarked(lane.SiteAcquireAdd)
	if _, err := downloads.Add(ctx, c, arrdownload.Grab{Protocol: core.ProtocolTorrent,
		URL: "magnet:?xt=urn:btih:" + hash + "&dn=Example.2024.1080p"}); err != nil {
		t.Fatal(err)
	}
	if lane.Unmarked(lane.SiteAcquireAdd) == before {
		t.Fatal("the download client's add was not counted as unmarked Play at the add gate")
	}
}

type arrTestArticles struct{ dead bool }

func (a arrTestArticles) Body(_ context.Context, _ string, _ []string, _ core.Priority) ([]byte, error) {
	if a.dead {
		return nil, core.ErrArticleMissing
	}
	b := make([]byte, 32768)
	copy(b, []byte{0x1a, 0x45, 0xdf, 0xa3})
	return b, nil
}

func (a arrTestArticles) BodyPart(ctx context.Context, id string, groups []string, priority core.Priority) ([]byte, core.ArticlePart, error) {
	b, err := a.Body(ctx, id, groups, priority)
	return b, core.ArticlePart{Name: "Example.2024.1080p.mkv", FileSize: int64(len(b)), Part: 1, Total: 1, Begin: 1, End: int64(len(b))}, err
}

func (a arrTestArticles) Stat(context.Context, string) (bool, error) { return !a.dead, nil }

func TestArrDownloadUsesVaultForNZB(t *testing.T) {
	for _, dead := range []bool{false, true} {
		t.Run(fmt.Sprintf("dead=%t", dead), func(t *testing.T) {
			ctx := context.Background()
			v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
			if err != nil {
				t.Fatal(err)
			}
			e := stream.New(arrTestArticles{dead: dead}, nil, stream.Options{}, nil)
			defer e.Close()
			src := arrDownloadSource{app: &App{vault: v, engine: e}}
			g := arrdownload.Grab{Protocol: core.ProtocolUsenet, Name: "Example.2024.1080p.nzb", Data: []byte(`<?xml version="1.0"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file poster="p" date="1700000000" subject="Example.2024.1080p.mkv (1/1)">
<groups><group>alt.binaries.test</group></groups><segments><segment bytes="32768" number="1">movie@test</segment></segments></file></nzb>`)}
			prepared, err := src.Prepare(ctx, g)
			if err != nil || vault.KeyOf(prepared.Release) == "" {
				t.Fatalf("vault prepare: %+v, %v", prepared, err)
			}
			files, err := src.Resolve(ctx, "radarr", prepared)
			if dead {
				if err == nil || !strings.Contains(err.Error(), "missing") {
					t.Fatalf("expected a dead NZB failure, got %v", err)
				}
			} else if err != nil || len(files) != 1 || files[0].Name != "Example.2024.1080p.mkv" {
				t.Fatalf("resolve: %+v, %v", files, err)
			}
		})
	}
}

func TestArrUsenetPackChecksFilesInParallel(t *testing.T) {
	const count = 180
	var xml strings.Builder
	xml.WriteString("<nzb>")
	files := make([]arrdownload.File, count)
	for i := range files {
		name := fmt.Sprintf("Show.S01E%03d.mkv", i)
		fmt.Fprintf(&xml, `<file subject="%s"><segments><segment bytes="4096" number="1">%d@test</segment></segments></file>`, name, i)
		files[i].Release = core.Release{ID: name, Target: &core.ReleaseTarget{FileIndex: &i}}
	}
	xml.WriteString("</nzb>")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var started atomic.Int32
	var active atomic.Int32
	firstBatch := make(chan struct{})
	err := checkArrUsenetFiles(ctx, []byte(xml.String()), files, func(ctx context.Context, _ string, _ []byte) (bool, error) {
		if n := active.Add(1); n > 4 {
			t.Errorf("too many simultaneous file checks: %d", n)
		}
		defer active.Add(-1)
		if started.Add(1) == 4 {
			close(firstBatch)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-firstBatch:
			return true, nil
		}
	})
	if err != nil || started.Load() != count {
		t.Fatalf("checked %d of %d files: %v", started.Load(), count, err)
	}
}

func TestArrUsenetReportsTooManyMissingPieces(t *testing.T) {
	const sparse = `<file subject="Example.2024.mkv"><segments><segment bytes="32768" number="100">sparse@test</segment></segments></file>`
	const parity = `<file subject="Example.2024.par2"><segments><segment bytes="128" number="1">parity@test</segment></segments></file>`
	const video = `<file subject="Example.2024.1080p.mkv"><segments><segment bytes="32768" number="1">movie@test</segment></segments></file>`
	for _, tc := range []struct {
		name, extra string
		wantFiles   int
	}{
		{name: "sparse only"},
		{name: "parity survives", extra: parity},
		{name: "playable video survives", extra: video, wantFiles: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
			if err != nil {
				t.Fatal(err)
			}
			e := stream.New(arrTestArticles{}, nil, stream.Options{}, nil)
			defer e.Close()
			src := arrDownloadSource{app: &App{vault: v, engine: e}}
			grab, err := src.Prepare(ctx, arrdownload.Grab{Protocol: core.ProtocolUsenet,
				Name: "Example.2024.nzb", Data: []byte("<nzb>" + sparse + tc.extra + "</nzb>")})
			var files []arrdownload.File
			if err == nil {
				defer grab.ReleaseHold()
				files, err = src.Resolve(ctx, "radarr", grab)
			}
			if tc.wantFiles == 0 {
				if !errors.Is(err, nzb.ErrTooManyMissingPieces) {
					t.Fatalf("expected sparse-post refusal, got %v", err)
				}
			} else if err != nil || len(files) != tc.wantFiles {
				t.Fatalf("playable files: %+v, %v", files, err)
			}
		})
	}
}
