package cache

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/disc"
)

type testMedia struct {
	files map[string][]byte
	opens int
}

func (m *testMedia) Open(_ context.Context, path string) (disc.File, error) {
	m.opens++
	data, ok := m.files[path]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return newFile(path, data), nil
}
func (m *testMedia) OpenImage(context.Context) (disc.File, error) { return nil, fs.ErrNotExist }
func (m *testMedia) Select(context.Context, disc.PlaybackTarget) (core.MediaSource, error) {
	return nil, disc.ErrUnsupported
}
func (m *testMedia) Close() error { return nil }

func TestNavigationSurvivesRestartAndExcludesVideo(t *testing.T) {
	dir := t.TempDir()
	first := &testMedia{files: map[string][]byte{
		"BDMV/index.bdmv":        []byte("INDX-navigation"),
		"BDMV/STREAM/00001.m2ts": []byte("video"),
	}}
	wrapped := New(dir, 1<<20).Wrap(first, "release-secret")
	f, err := wrapped.Open(t.Context(), "BDMV/index.bdmv")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	_ = f.Close()
	if string(got) != "INDX-navigation" || first.opens != 1 {
		t.Fatalf("first navigation read=%q opens=%d", got, first.opens)
	}

	second := &testMedia{files: first.files}
	restarted := New(dir, 1<<20).Wrap(second, "release-secret")
	f, err = restarted.Open(t.Context(), "BDMV/index.bdmv")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(f)
	_ = f.Close()
	if string(got) != "INDX-navigation" || second.opens != 0 {
		t.Fatalf("restart navigation read=%q backing opens=%d", got, second.opens)
	}
	for range 2 {
		f, err = restarted.Open(t.Context(), "BDMV/STREAM/00001.m2ts")
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	if second.opens != 2 {
		t.Fatalf("authored video entered navigation cache: backing opens=%d", second.opens)
	}
}

func TestStoreLRUEvictsToBudget(t *testing.T) {
	s := New(t.TempDir(), 12)
	if err := s.Put("release-a", "nav", "one", []byte("12345678")); err != nil {
		t.Fatal(err)
	}
	if err := s.Put("release-b", "nav", "two", []byte("abcdefgh")); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("release-a", "nav", "one"); ok {
		t.Fatal("oldest entry survived a cache budget overrun")
	}
	if got, ok := s.Get("release-b", "nav", "two"); !ok || string(got) != "abcdefgh" {
		t.Fatalf("newest entry missing: %q %v", got, ok)
	}
}

func TestStoreLRUEvictsWithEqualModTimes(t *testing.T) {
	t.Run("writes", func(t *testing.T) {
		testStoreLRUWithEqualModTimes(t, false)
	})
	t.Run("read refreshes recency", func(t *testing.T) {
		testStoreLRUWithEqualModTimes(t, true)
	})
}

func testStoreLRUWithEqualModTimes(t *testing.T, refresh bool) {
	t.Helper()
	s := New(t.TempDir(), 16)
	first, second := "release-a", "release-b"
	if refresh {
		first, second = second, first
	}
	if err := s.Put(first, "nav", "one", []byte("12345678")); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(second, "nav", "one", []byte("abcdefgh")); err != nil {
		t.Fatal(err)
	}
	if refresh {
		if _, ok := s.Get(first, "nav", "one"); !ok {
			t.Fatal("read missed the entry to refresh")
		}
	}
	oldest, newest := s.path("release-a", "nav", "one"), s.path("release-b", "nav", "one")
	stamp := time.Unix(1700000000, 0)
	for _, path := range []string{oldest, newest} {
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	s.maxBytes = 12
	s.pruneLocked()
	if _, err := os.Stat(oldest); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("oldest entry survived a cache budget overrun: %v", err)
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("newest entry missing: %v", err)
	}
}

func TestStoreLRUOrdersRestartedEntriesByModTime(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, 16)
	data := []byte("12345678")
	stamp := time.Unix(1700000000, 0)
	for _, release := range []string{"release-a", "release-b"} {
		if err := s.Put(release, "nav", "one", data); err != nil {
			t.Fatal(err)
		}
		path := s.path(release, "nav", "one")
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		stamp = stamp.Add(time.Minute)
	}
	restarted := New(dir, 16)
	if err := restarted.Put("release-c", "nav", "one", data); err != nil {
		t.Fatal(err)
	}
	if _, ok := restarted.Get("release-a", "nav", "one"); ok {
		t.Fatal("oldest restarted entry survived")
	}
	for _, release := range []string{"release-b", "release-c"} {
		if _, ok := restarted.Get(release, "nav", "one"); !ok {
			t.Fatalf("expected %s to survive", release)
		}
	}
}

func TestStoreGetRejectsAndDeletesOversizedOrEmptyEntries(t *testing.T) {
	s := New(t.TempDir(), defaultMaxBytes)
	for _, tc := range []struct {
		name string
		kind string
		size int64
	}{
		{name: "oversized navigation", kind: "nav", size: maxNavigation + 1},
		{name: "oversized still", kind: "still", size: maxStill + 1},
		{name: "oversized RAR layout", kind: "rar-layout-v1", size: maxRARLayout + 1},
		{name: "empty entry", kind: "nav", size: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := s.path("release", tc.kind, tc.name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if err = f.Truncate(tc.size); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}
			if data, ok := s.Get("release", tc.kind, tc.name); ok || data != nil {
				t.Fatalf("Get returned corrupt entry: %d bytes, ok=%v", len(data), ok)
			}
			if _, err = os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("corrupt cache entry was not deleted: %v", err)
			}
		})
	}
}
