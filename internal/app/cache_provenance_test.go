package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/segcache"
)

func TestCacheSnapshotExplainsReleasesAndOwnerPin(t *testing.T) {
	a := setupTestApp(t, true)
	if err := a.users.SetOwner(context.Background(), plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	if err := a.cache.Put("release", 0, []byte("cached")); err != nil {
		t.Fatal(err)
	}
	a.cache.RecordProvenance(core.CacheProvenance{ReleaseID: "release", File: "Film.mkv", Source: "Release.Name", Title: "Film", Size: 100, Cause: core.CacheCausePlaying})

	call := func(method, path, body, csrf string) *httptest.ResponseRecorder {
		var reader *strings.Reader
		if body == "" {
			reader = strings.NewReader("")
		} else {
			reader = strings.NewReader(body)
		}
		r := httptest.NewRequest(method, "http://localhost"+path, reader)
		r.RemoteAddr = "127.0.0.1:1000"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Plex-Token", "test-owner")
		if csrf != "" {
			r.Header.Set("X-Ether-Request", csrf)
		}
		w := httptest.NewRecorder()
		a.handler.ServeHTTP(w, r)
		return w
	}
	if w := call("POST", "/ether/api/cache/pin", `{"releaseId":"release","pinned":true}`, "1"); w.Code != 204 {
		t.Fatalf("pin %d %s", w.Code, w.Body)
	}
	w := call("GET", "/ether/api/cache/", "", "")
	if w.Code == http.StatusAccepted {
		a.cacheSnapshots.mu.Lock()
		done := a.cacheSnapshots.summary.refreshDone
		a.cacheSnapshots.mu.Unlock()
		// A nil channel means the refresh is no longer running.
		if done != nil {
			select {
			case <-done:
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			}
		}
		w = call("GET", "/ether/api/cache/", "", "")
	}
	if w.Code != 200 {
		t.Fatalf("snapshot %d %s", w.Code, w.Body)
	}
	var snapshot struct {
		Releases []struct {
			ReleaseID string `json:"ReleaseID"`
			Reason    *struct {
				Causes    []core.CacheCause `json:"causes"`
				Retention struct {
					Kind string   `json:"kind"`
					Pins []string `json:"pins"`
				} `json:"retention"`
				File   string `json:"file"`
				Source string `json:"source"`
			} `json:"reason"`
		} `json:"releases"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range snapshot.Releases {
		if r.ReleaseID != "release" {
			continue
		}
		found = true
		if r.Reason == nil || r.Reason.File != "Film.mkv" || r.Reason.Source != "Release.Name" {
			t.Fatalf("reason = %+v", r.Reason)
		}
		codes := map[string]bool{}
		for _, c := range r.Reason.Causes {
			codes[c.Code] = true
		}
		if !codes[core.CacheCausePlayed] || !codes[core.CacheCauseOwnerPin] || codes[core.CacheCausePlaying] || codes[core.CacheCausePaused] {
			t.Fatalf("causes = %+v", r.Reason.Causes)
		}
		if r.Reason.Retention.Kind != "pinned" || len(r.Reason.Retention.Pins) == 0 {
			t.Fatalf("retention = %+v", r.Reason.Retention)
		}
	}
	if !found {
		t.Fatal("release missing from snapshot")
	}
	for _, key := range []string{`"Username"`, `"UserID"`, `"username"`, `"userId"`, `"accountId"`} {
		if strings.Contains(w.Body.String(), key) {
			t.Fatalf("snapshot exposes %s", key)
		}
	}
}

func TestCacheSnapshotPollsWhileVolumeIsBlocked(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var pgURL string
			if backend == "postgres" {
				pgURL = clusterSchemaURL(t)
			}
			a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
				if pgURL != "" {
					c.Database = config.Database{Driver: config.DatabasePostgres, URL: pgURL}
				}
			})
			if err := a.users.SetOwner(t.Context(), plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
				t.Fatal(err)
			}
			if err := a.cache.Put("known-release", 0, []byte("known")); err != nil {
				t.Fatal(err)
			}
			if err := a.cache.Account(t.Context()); err != nil {
				t.Fatal(err)
			}
			started := make(chan struct{})
			unblock := make(chan struct{})
			release := sync.OnceFunc(func() { close(unblock) })
			var checkOnce sync.Once
			var blockVolume atomic.Bool
			files, err := blobcache.Open(t.TempDir(), blobcache.Options{
				Unified: true, SweepPeriod: -1,
				CheckVolume: func() error {
					if blockVolume.Load() {
						checkOnce.Do(func() {
							close(started)
							<-unblock
						})
					}
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := files.Namespace("library", blobcache.Quota{}).Put(t.Context(), "movie.mkv", strings.NewReader("file"), 4); err != nil {
				t.Fatal(err)
			}
			blockVolume.Store(true)
			original := a.mediaFiles
			a.mediaFiles = files
			t.Cleanup(func() {
				release()
				a.Close()
				_ = files.Close()
				a.mediaFiles = original
			})
			poll := func(query string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodGet, "http://localhost/ether/api/cache/"+query, nil)
				r.RemoteAddr = "127.0.0.1:1000"
				r.Header.Set("X-Plex-Token", "test-owner")
				a.handler.ServeHTTP(w, r)
				return w
			}
			for _, query := range []string{"", "?files=1"} {
				if w := poll(query); w.Code != http.StatusAccepted && w.Code != http.StatusOK {
					t.Fatalf("cold poll %q: %d %s", query, w.Code, w.Body)
				}
			}
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("snapshot did not reach blocked volume")
			}
			read := func(query string, reading bool) cacheFixtureSnapshot {
				t.Helper()
				deadline := time.Now().Add(2 * time.Second)
				for {
					w := poll(query)
					var snapshot cacheFixtureSnapshot
					switch w.Code {
					case http.StatusOK:
						if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil {
							t.Fatal(err)
						}
						if snapshot.ReadingDrive == reading {
							return snapshot
						}
					case http.StatusAccepted:
					default:
						t.Fatalf("poll %q: %d %s", query, w.Code, w.Body)
					}
					if time.Now().After(deadline) {
						t.Fatalf("waiting for poll %q readingDrive=%t, last status=%d", query, reading, w.Code)
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			for _, query := range []string{"", "?files=1"} {
				snapshot := read(query, true)
				if snapshot.Used != 5 || len(snapshot.Releases) != 1 || snapshot.Releases[0].ReleaseID != "known-release" || len(snapshot.Files) != 0 {
					t.Fatalf("visible while blocked %q: %+v", query, snapshot)
				}
			}
			release()
			ready := read("?files=1", false)
			if ready.Used != 9 || len(ready.Releases) != 1 || len(ready.Files) != 1 {
				t.Fatalf("snapshot after the volume woke: %+v", ready)
			}
			a.invalidateCacheSnapshots()
			if w := poll("?files=1"); w.Code != http.StatusOK {
				t.Fatalf("poll after invalidation: %d %s", w.Code, w.Body)
			}
		})
	}
}

type cacheFixtureSnapshot struct {
	ReadingDrive bool
	Used         int64
	Releases     []segcache.ReleaseUsage
	Files        []json.RawMessage
}

func TestCacheSnapshotReportsUnfinishedDiskAccounting(t *testing.T) {
	dir := t.TempDir()
	seed, err := segcache.Open(dir, 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Put("stored-release", 0, []byte("stored")); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Cache.Dir = dir
	})
	read := func() cacheFixtureSnapshot {
		t.Helper()
		body, err := a.buildCacheSnapshot(t.Context(), false, false)
		if err != nil {
			t.Fatal(err)
		}
		var shot cacheFixtureSnapshot
		if err := json.Unmarshal(body, &shot); err != nil {
			t.Fatal(err)
		}
		return shot
	}
	if snapshot := read(); !snapshot.ReadingDrive || len(snapshot.Releases) != 0 {
		t.Fatalf("before accounting: %+v", snapshot)
	}
	if err := a.cache.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	if snapshot := read(); snapshot.ReadingDrive || snapshot.Used != 6 || len(snapshot.Releases) != 1 || snapshot.Releases[0].ReleaseID != "stored-release" {
		t.Fatalf("after accounting: %+v", snapshot)
	}
}
