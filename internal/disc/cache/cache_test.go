package cache

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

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
