package artwork

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// Generated JPEGs are read into memory and published by rename. Coordinate
// the daily sweep with reads and publication so a file cannot expire between
// opening it and recording its use, or be replaced just before removal.
var generatedJPEGs sync.RWMutex

func ReadCachedJPEG(path string) ([]byte, error) {
	generatedJPEGs.RLock()
	defer generatedJPEGs.RUnlock()
	data, err := os.ReadFile(path)
	if err == nil && len(data) > 0 {
		if info, statErr := os.Lstat(path); statErr == nil && info.Mode().IsRegular() {
			now := time.Now()
			_ = os.Chtimes(path, now, now)
		}
	}
	return data, err
}

func PublishCachedJPEG(temp, path string) error {
	generatedJPEGs.Lock()
	defer generatedJPEGs.Unlock()
	return os.Rename(temp, path)
}

// PruneCachedJPEGs expires the published images in a dedicated flat cache.
func PruneCachedJPEGs(ctx context.Context, dir string, cutoff time.Time, validKey func(string) bool) (int64, error) {
	return SweepImageCache(ctx, dir, func(root *os.Root, name string) (bool, error) {
		key, ok := strings.CutSuffix(name, ".jpg")
		if !ok || !validKey(key) {
			return false, nil
		}
		generatedJPEGs.Lock()
		defer generatedJPEGs.Unlock()
		return RemoveInactiveImage(root, name, cutoff)
	})
}

// SweepImageCache visits published files in bounded batches. The visitor
// coordinates with that cache's readers and writers before removing a file.
func SweepImageCache(ctx context.Context, dir string, visit func(*os.Root, string) (bool, error)) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	before, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !before.IsDir() {
		return 0, errors.New("image cache path is not a directory")
	}
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer root.Close()
	after, err := root.Stat(".")
	if err != nil {
		return 0, err
	}
	if !os.SameFile(before, after) {
		return 0, errors.New("image cache directory changed")
	}
	f, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	defer f.Close()

	var count int64
	for {
		entries, err := f.ReadDir(256)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return count, err
			}
			if !entry.Type().IsRegular() {
				continue
			}
			removed, err := visit(root, entry.Name())
			if err != nil {
				return count, err
			}
			if removed {
				count++
			}
		}
		if errors.Is(err, io.EOF) {
			return count, ctx.Err()
		}
		if err != nil {
			return count, err
		}
		select {
		case <-ctx.Done():
			return count, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// RemoveInactiveImage checks current recency under the caller's cache lock.
func RemoveInactiveImage(root *os.Root, name string, cutoff time.Time) (bool, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
		return false, err
	}
	err = root.Remove(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
