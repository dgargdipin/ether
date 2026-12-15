package scan

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	differentDevice = "the folder is on a different device than before"
	unverifiedRoot  = "Can't reach this folder"
)

// checkStorage records a stable identity as soon as the old root is verified.
// A legacy volume number on a share is neither proof of a match nor a mismatch.
func (s *Scanner) checkStorage(root Root, dir *os.File, info os.FileInfo, namesRead int, rec RootRecord, observed storage, st *RootStatus) string {
	st.Device, st.Network = observed.id, observed.network
	if st.Device == "" && !observed.volatile && !rec.Network {
		st.Device = volumeID(root.Path, info)
	}
	if rec.Device == "" || rec.Device == st.Device {
		return ""
	}
	if !legacyVolumeID(rec.Device) {
		if st.Device == "" || strings.HasPrefix(rec.Device, "uuid:") && legacyVolumeID(st.Device) {
			return unverifiedRoot
		}
		return differentDevice
	}
	if rec.Network && !observed.network {
		return unverifiedRoot
	}
	if !observed.volatile && rec.Device == volumeID(root.Path, info) {
		st.PreviousDevice = rec.Device
		return ""
	}
	if !observed.volatile && legacyVolumeID(st.Device) && rec.FileCount == 0 {
		return differentDevice
	}
	if rec.FileCount != 0 && !s.matchesRootFingerprint(root, dir, info, namesRead) {
		return unverifiedRoot
	}
	if st.Device != "" {
		st.PreviousDevice = rec.Device
	}
	return ""
}

func legacyVolumeID(id string) bool {
	vol, ok := strings.CutPrefix(id, "vol:")
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(vol, 10, 64)
	return err == nil
}

// rootIdentitySamples gives us stored evidence even if the root directory's
// mtime changed or was intentionally cleared because it contains links.
type rootIdentitySamples interface {
	RootIdentitySamples(rootID string) ([]Entry, error)
}

func (s *Scanner) matchesRootFingerprint(root Root, dir *os.File, info os.FileInfo, namesRead int) bool {
	if s.State == nil {
		return false
	}
	fp, ok, err := s.State.Dir(root.ID, "")
	if err == nil && ok && !fp.ModTime.IsZero() && fp.ModTime.Equal(info.ModTime()) && matchesEntryCount(dir, namesRead, fp.EntryCount) {
		return true
	}
	samples, ok := s.State.(rootIdentitySamples)
	if !ok {
		return false
	}
	entries, err := samples.RootIdentitySamples(root.ID)
	if err != nil || len(entries) == 0 {
		return false
	}
	folder, err := os.OpenRoot(root.Path)
	if err != nil {
		return false
	}
	defer folder.Close()
	if current, err := folder.Stat("."); err != nil || !os.SameFile(info, current) {
		return false
	}
	for _, entry := range entries {
		rel := entry.DiskRelPath
		if rel == "" {
			rel = entry.RelPath
		}
		file, err := folder.Stat(filepath.FromSlash(rel))
		if err == nil && file.Mode().IsRegular() && file.Size() == entry.Size && file.ModTime().Equal(entry.ModTime) {
			return true
		}
	}
	return false
}

func matchesEntryCount(dir *os.File, count, expected int) bool {
	for count <= expected {
		names, err := dir.Readdirnames(256)
		count += len(names)
		if err != nil {
			return errors.Is(err, io.EOF) && count == expected
		}
	}
	return false
}
