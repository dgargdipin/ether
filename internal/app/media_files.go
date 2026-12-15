package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/segcache"
)

func (a *App) openMediaFiles(disk segcache.DiskUsageFunc) error {
	dir := filepath.Join(a.cache.Directory(), "plugin-media")
	legacy := filepath.Join(a.opts.DataDir, "blobcache")
	persistent := a.cfg.OperatorPolicy().Allows(operatorpolicy.PersistentCache)
	if persistent && !a.cache.Shared() {
		// A same-volume rename adopts the complete store, including open-ended
		// resumable downloads and index metadata, without copying media.
		if src, err := os.Lstat(legacy); err == nil && src.IsDir() {
			if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
				_ = os.Rename(legacy, dir) // Cross-volume and existing stores use verified import below.
			}
		}
	}
	files, err := blobcache.Open(dir, blobcache.Options{
		Disabled:        !persistent,
		SweepPeriod:     -1,
		DiskUsage:       disk,
		Unified:         true,
		Shared:          a.cache.Shared(),
		CheckVolume:     a.cache.CheckVolume,
		PoolCapacity:    a.cache.MediaFileCapacity,
		MakeFileRoom:    a.cache.MakeFileRoom,
		MakeStagingRoom: a.cache.MakeStagingRoom,
	})
	if err != nil {
		return err
	}
	a.mediaFiles = files
	a.cache.SetFilePool(files)
	a.closers = append(a.closers, func() {
		a.cache.SetFilePool(nil)
		_ = files.Close()
	})
	return nil
}

// Cross-volume import reads, copies and verifies cached media. Even one
// file can be large, so only do this after the listener is ready.
func (a *App) importLegacyMediaFiles(ctx context.Context) {
	if !a.cfg.OperatorPolicy().Allows(operatorpolicy.PersistentCache) {
		return
	}
	legacy := filepath.Join(a.opts.DataDir, "blobcache")
	if _, err := os.Lstat(legacy); errors.Is(err, os.ErrNotExist) {
		return
	}
	started := time.Now()
	a.log.Info("media cache: importing legacy files")
	if err := a.mediaFiles.ImportLegacy(ctx, legacy); err != nil {
		a.log.Warn("media cache: legacy import incomplete; retained source files will be retried on restart", "err", err)
		return
	}
	a.log.Info("media cache: legacy import finished", "duration", time.Since(started))
}
