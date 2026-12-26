package match

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

type providerTransport func(*http.Request) (*http.Response, error)

func (f providerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Every measured kind must have an open dispatch at the wire and pay
// exactly once. Other kinds make no mutation, including plugin providers.
func TestExecuteProviders(t *testing.T) {
	measured := []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox, config.DebridOffcloud}
	off := []string{
		config.DebridTorrin, config.DebridDebridLink, config.DebridPremiumize, config.DebridDebridge,
		config.DebridEasyDebrid, config.DebridDebrider, "plugin:fixture",
	}
	for _, kind := range append(slices.Clone(config.DebridKinds), "plugin:fixture") {
		on := slices.Contains(measured, kind)
		if !on && !slices.Contains(off, kind) {
			t.Fatalf("missing expectation for %s", kind)
		}
		cases := []string{"disabled"}
		if on {
			cases = append(cases, "ready", "pending", "refused", "failed")
		}
		for _, state := range cases {
			t.Run(kind+"/"+state, func(t *testing.T) {
				ctx := t.Context()
				s, j := execution(t)
				s.Download = func() bool { return state == "pending" }
				adds := 0
				transport := scriptedProvider(t, s, j, kind, state, &adds)
				cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: kind, Enabled: true, APIKey: "test-key-123"}}}
				svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
				t.Cleanup(svc.Close)
				if state != "disabled" {
					check(t, svc.SetKeepAdds(true, measured...))
				}
				if !on && !errors.Is(svc.SetKeepAdds(true, kind), debrid.ErrKeepUnmeasured) {
					t.Fatal("unexpected measured kind")
				}
				s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
				r := s.NewPass().Run(ctx, j)
				if state == "disabled" {
					if adds != 0 || r.Settle != nil || r.Verdict != runner.AwaitingAdd {
						t.Fatal(adds, r)
					}
					return
				}
				got := settle(t, s, j, r)
				rows := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
				if adds != 1 || got.Adds != 1 {
					t.Fatal(adds, got, r.Settle, r.Err)
				}
				if state == "pending" {
					if len(rows) != 1 || got.Outcome != keep.JobDownloading || kind == config.DebridTorBox && (rows[0].ItemID != "" || rows[0].QueueID != "555") {
						t.Fatal(got, rows)
					}
				} else if state == "ready" {
					if got.Status != keep.JobDone || len(rows) != 0 {
						t.Fatal(got, r.Settle, r.Err)
					}
					b := must(s.Store.Bindings(ctx, j.KeepID))[0]
					want := keep.OriginMatched
					if kind == config.DebridRealDebrid {
						want = keep.OriginAdded
					}
					if must(s.Store.AllRoutes(ctx, b.HoldID))[0].Origin != want {
						t.Fatal(r.Settle)
					}
				} else if len(rows) != 0 || got.Attempts[0].Outcome != state {
					t.Fatal(got, rows)
				}
			})
		}
	}
}

func scriptedProvider(t *testing.T, s Sources, j keep.Job, kind, state string, adds *int) providerTransport {
	return func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		code := 200
		body := map[string]string{
			"/user":          `{"username":"owner","type":"premium"}`,
			"/v4/user":       `{"status":"success","data":{"user":{"username":"owner","isPremium":true}}}`,
			"/user/me":       `{"success":true,"data":{"email":"owner","plan":1}}`,
			"/account/infos": `{"success":true,"value":{"username":"owner","accountType":1}}`,
			"/account/info":  `{"user_id":"owner","is_premium":true}`,
			"/api/me":        `{"email":"owner"}`,
			"/torrents":      "[]", "/cloud/history": "[]", "/api/jobs": "[]",
			"/seedbox/list":         `{"success":true,"value":[]}`,
			"/queued/getqueued":     `{"success":true,"data":[]}`,
			"/torrents/mylist":      `{"success":true,"data":[]}`,
			"/v4.1/magnet/status":   `{"status":"success","data":{"magnets":[]}}`,
			"/unrestrict/link":      `{"download":"https://cdn.example/file","filesize":1000000000}`,
			"/v4/magnet/files":      `{"status":"success","data":{"magnets":[{"id":"77","files":[{"n":"Signal.S01E02.mkv","s":1000000000,"l":"https://alldebrid.com/f/file"}]}]}}`,
			"/v4/link/unlock":       `{"status":"success","data":{"link":"https://cdn.example/file","filesize":1000000000}}`,
			"/torrents/requestdl":   `{"success":true,"data":"https://cdn.example/file"}`,
			"/cloud/explore/77":     `[{"id":"1","path":"Signal.S01E02.mkv","size":1000000000,"url":"https://cdn.example/file"}]`,
			"/cache/info":           `[{"cached":true}]`,
			"/torrents/checkcached": `{"success":true,"data":{}}`,
		}[path]
		hash := rankedHash(0)
		switch path {
		case "/torrents/addMagnet", "/v4/magnet/upload", "/torrents/createtorrent", "/cloud":
			(*adds)++
			rows, err := s.Store.TitleDispatches(r.Context(), j.KeepID, j.TitleKey)
			if err != nil || len(rows) != 1 || rows[0].ProviderKind != kind || rows[0].ClaimID == "" || rows[0].CachedOnly == s.Download() {
				t.Errorf("dispatch at send: %+v %v", rows, err)
			}
			switch kind {
			case config.DebridRealDebrid:
				code, body = 201, `{"id":"77"}`
				if state == "refused" {
					code, body = 451, `{"error":"infringing_file","error_code":35}`
				}
			case config.DebridAllDebrid:
				body = `{"status":"success","data":{"magnets":[{"id":77,"ready":false}]}}`
				if state == "refused" {
					body = `{"status":"error","error":{"code":"MAGNET_INFRINGING_FILE","message":"blocked"}}`
				}
			case config.DebridTorBox:
				body = `{"success":true,"data":{"torrent_id":77}}`
				if state == "pending" {
					body = fmt.Sprintf(`{"success":true,"data":{"queued_id":555,"hash":"%s"}}`, hash)
				}
				if state == "refused" {
					body = `{"success":false,"error":"DOWNLOAD_TOO_LARGE","detail":"too large"}`
				}
			case config.DebridOffcloud:
				body = `{"requestId":"77"}`
				if state == "refused" {
					body = `{"error":"blocked (dmca)"}`
				}
			}
		case "/torrents/info/77":
			status := "downloading"
			if state == "ready" {
				status = "downloaded"
			}
			if state == "failed" {
				status = "dead"
			}
			body = fmt.Sprintf(`{"id":"77","hash":"%s","status":"%s","files":[{"id":1,"path":"/Signal.S01E02.mkv","bytes":1000000000,"selected":1}],"links":["https://rd.example/file"]}`, hash, status)
		case "/v4.1/magnet/status":
			if r.URL.Query().Get("id") != "" {
				status := 1
				if state == "ready" {
					status = 4
				}
				if state == "failed" {
					status = 11
				}
				body = fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":77,"hash":"%s","statusCode":%d}]}}`, hash, status)
			}
		case "/torrents/mylist":
			if r.URL.Query().Get("id") != "" {
				body = fmt.Sprintf(`{"success":true,"data":{"id":77,"hash":"%s","download_present":true,"files":[]}}`, hash)
				if state == "ready" {
					body = fmt.Sprintf(`{"success":true,"data":{"id":77,"hash":"%s","download_present":true,"download_finished":true,"download_state":"completed","files":[{"id":1,"name":"Signal.S01E02.mkv","size":1000000000}]}}`, hash)
				}
			}
		case "/cloud/status":
			body = `{"status":"downloading"}`
			if state == "ready" {
				body = `{"status":"downloaded"}`
			}
			if state == "failed" {
				body = `{"status":"error"}`
			}
		}
		if body == "" {
			t.Errorf("unexpected request %s", path)
			return nil, errors.New("unexpected request")
		}
		h := http.Header{}
		if path == "/torrents" {
			h.Set("X-Total-Count", "0")
		}
		return &http.Response{Request: r, StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}
