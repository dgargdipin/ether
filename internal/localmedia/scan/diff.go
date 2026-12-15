package scan

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

func readDirOS(abs string) ([]os.DirEntry, error) {
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	var raw []os.DirEntry
	for {
		chunk, rerr := f.ReadDir(1000)
		raw = append(raw, chunk...)
		if rerr != nil {
			_ = f.Close()
			if errors.Is(rerr, io.EOF) {
				return raw, nil
			}
			return nil, rerr
		}
	}
}

// listAndDiff reads one directory, diffs it, records its fingerprint, and
// returns its subdirectories.
func (run *scanRun) listAndDiff(ctx context.Context, rel, diskRel, abs string, dirInfo os.FileInfo, priorFP DirFingerprint, haveFP bool, knownSubs []string, childAncestors []FileKey) ([]subDir, error) {
	s := run.s
	run.pendingInDir = 0
	release := s.acquire(run.device, run.class)
	readFn := readDirOS
	if s.readDirFn != nil {
		readFn = s.readDirFn
	}
	raw, err := readFn(abs)
	release()
	if err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			if offline, oerr := run.checkOffline(); oerr != nil || offline {
				return nil, oerr
			}
		}
		return nil, nil // unreadable or interrupted read: skip, lose nothing
	}
	sort.Slice(raw, func(i, j int) bool { return raw[i].Name() < raw[j].Name() })

	// A full walk that finds differences under an unmoved fingerprint
	// proves directory times unreliable on this root.
	fingerprintMoved := !haveFP || !priorFP.ModTime.Equal(dirInfo.ModTime()) || priorFP.EntryCount != len(raw)

	ign := run.ignoresFor(rel, diskRel)

	prior, err := s.State.Files(run.root.ID, rel)
	if err != nil {
		return nil, err
	}
	priorByKey := make(map[string]Entry, len(prior))
	for _, p := range prior {
		priorByKey[p.RelPath] = p
	}
	seen := make(map[string]bool, len(prior))
	presentSubs := make(map[string]bool)
	var subs []subDir
	var changedHere []Entry
	dirChanged := false
	dirIncomplete := false

	currentFiles := 0
	hasLinks := false
	for _, de := range raw {
		name := de.Name()
		if isClutter(name) || isPartialName(name) {
			continue
		}
		childRel := joinRel(rel, normName(name))
		childDiskRel := joinRel(diskRel, name)
		childAbs := filepath.Join(abs, name)
		isDir := de.IsDir()
		var linkTarget string
		if IsLink(de.Type()) {
			hasLinks = true
			resolved, err := run.links.Resolve(childAbs)
			if err != nil {
				run.sum.SkippedLinks = append(run.sum.SkippedLinks, childRel)
				continue
			}
			linkTarget = resolved
			if st, serr := os.Stat(resolved); serr == nil && st.IsDir() {
				isDir = true
			}
		}
		if ign.ignored(childRel, isDir) {
			continue
		}
		if isDir {
			statAbs := childAbs
			if linkTarget != "" {
				statAbs = linkTarget
			}
			isDisc, discUnreadable := discDirStatus(statAbs)
			if isDisc {
				e, serr := run.entryFor(childRel, childDiskRel, statAbs, Disc)
				if serr != nil {
					if !errors.Is(serr, fs.ErrNotExist) {
						seen[childRel] = true
						dirIncomplete = true
					}
					continue
				}
				if err := run.noteSeen(e, priorByKey, seen, &dirChanged, &changedHere); err != nil || run.offline {
					return nil, err
				}
				currentFiles++
				continue
			}
			if discUnreadable {
				if p, ok := priorByKey[childRel]; ok && p.Kind == Disc {
					seen[childRel] = true
					dirIncomplete = true
					continue
				}
			}
			// Loop detection: a directory whose key is already an ancestor.
			if st, serr := os.Stat(statAbs); serr == nil {
				k := fileKeyOf(statAbs, st)
				if !k.IsZero() && keyIn(k, childAncestors) {
					run.sum.SkippedLinks = append(run.sum.SkippedLinks, childRel)
					continue
				}
			}
			presentSubs[childRel] = true
			subs = append(subs, subDir{rel: childRel, diskRel: childDiskRel, abs: statAbs, ancestors: childAncestors})
			continue
		}
		kind := kindOf(name)
		if kind == Other {
			continue
		}
		if linkTarget != "" {
			childAbs = linkTarget
		}
		e, serr := run.entryFor(childRel, childDiskRel, childAbs, kind)
		if serr != nil {
			if !errors.Is(serr, fs.ErrNotExist) {
				seen[childRel] = true
				dirIncomplete = true
				if !errors.Is(serr, fs.ErrPermission) {
					if offline, oerr := run.checkOffline(); oerr != nil || offline {
						return nil, oerr
					}
				}
			}
			continue
		}
		currentFiles++
		if err := run.noteSeen(e, priorByKey, seen, &dirChanged, &changedHere); err != nil || run.offline {
			return nil, err
		}
	}

	// Missing: recorded here, not seen. Pair with adds from this directory
	// first (the common rename), then the bounded cross-directory window.
	var missingHere []Entry
	for _, p := range prior {
		if !seen[p.RelPath] {
			missingHere = append(missingHere, p)
		}
	}
	var vanishedSubs []string
	for _, ks := range knownSubs {
		if !presentSubs[ks] {
			vanishedSubs = append(vanishedSubs, ks)
		}
	}
	if len(missingHere) > 0 || len(vanishedSubs) > 0 {
		if offline, oerr := run.checkOffline(); oerr != nil || offline {
			return nil, oerr
		}
	}
	if len(missingHere) > 0 {
		dirChanged = true
	}
	if err := run.reconcileDirectory(ctx, changedHere, missingHere, priorByKey); err != nil {
		return nil, err
	}
	// Vanished subdirectories: their recorded files go Missing.
	for _, ks := range vanishedSubs {
		dirChanged = true
		if err := run.emitMissingTree(ctx, ks); err != nil {
			return nil, err
		}
	}
	if dirChanged && haveFP && !fingerprintMoved {
		run.sum.Status.DirTimesUnreliable = true
		run.force = true
	}
	run.sum.FilesSeen += int64(currentFiles)
	// While anything here is still settling or unreadable, keep the old
	// fingerprint so the next scan lists this directory again.
	if run.pendingInDir == 0 && !dirIncomplete {
		fp := DirFingerprint{ModTime: dirInfo.ModTime(), EntryCount: len(raw)}
		// A link can change on its mount without touching this directory.
		if hasLinks {
			fp.ModTime = time.Time{}
		}
		if diskRel != rel {
			fp.DiskRel = diskRel
		}
		if err := s.Sink.DirSeen(run.root.ID, rel, fp); err != nil {
			return nil, err
		}
	}
	return subs, nil
}

// noteSeen compares a current entry with its prior record.
func (run *scanRun) noteSeen(e Entry, priorByKey map[string]Entry, seen map[string]bool, dirChanged *bool, changed *[]Entry) error {
	seen[e.RelPath] = true
	if p, ok := priorByKey[e.RelPath]; ok {
		if !p.version().Changed(e.version()) {
			return nil
		}
		if run.sum.Status.SameStorage && !e.VerifiedRootVolume && p.Key.SameIndexOnDifferentVolume(e.Key) {
			// The root may have remounted after the scan started. Verify the
			// new volume before applying the same-index exception.
			if offline, err := run.checkOffline(); offline || err != nil {
				return err
			}
			e.VerifiedRootVolume = e.Key.Volume == run.sum.Status.FileKeyVolume
		}
		if e.volumeOnlyChangeFrom(p) {
			// A different OS volume alone needs no quiet period or mtime fallback.
			*changed = append(*changed, e)
			return nil
		}
	}
	*dirChanged = true
	if run.settled(e) {
		*changed = append(*changed, e)
	} else {
		run.pendingInDir++
		run.sum.Pending = append(run.sum.Pending, e)
	}
	return nil
}

func (e Entry) rekeys(p Entry) bool {
	return e.VerifiedRootVolume && p.Key.SameIndexOnDifferentVolume(e.Key)
}

func (e Entry) volumeOnlyChangeFrom(p Entry) bool {
	return e.rekeys(p) && p.Size == e.Size && p.ModTime.Equal(e.ModTime) && p.Kind == e.Kind && p.DiskRelPath == e.DiskRelPath
}

func (e Entry) version() FileVersion {
	return FileVersion{Size: e.Size, ModTime: e.ModTime, Key: e.Key}
}

// settled reports whether a file stopped changing long enough ago and is no
// longer growing since the previous observation.
func (run *scanRun) settled(e Entry) bool {
	s := run.s
	key := e.RootID + "\x00" + e.RelPath
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	prev, wasPending := s.pending[key]
	changed := wasPending && prev.version.Changed(e.version())
	observed := run.now
	if wasPending && !changed {
		observed = prev.observed
	}
	// A clock ahead of Ether must not keep a file pending forever.
	// In that case, give the observed version a full quiet period.
	quietSince := e.ModTime
	if quietSince.After(observed) {
		quietSince = observed
	}
	if !changed && !quietSince.After(run.now.Add(-s.settleAge())) {
		delete(s.pending, key)
		return true
	}
	if !wasPending || changed {
		if s.pending == nil {
			s.pending = make(map[string]pendingSample)
		}
		s.pending[key] = pendingSample{version: e.version(), observed: observed}
		run.sum.Recheck = append(run.sum.Recheck, e)
	}
	return false
}

func (run *scanRun) entryFor(rel, diskRel, abs string, kind Kind) (Entry, error) {
	release := run.s.acquire(run.device, run.class)
	st, err := os.Stat(abs)
	if err != nil {
		release()
		return Entry{}, err
	}
	key := fileKeyOf(abs, st)
	release()
	size := st.Size()
	mod := st.ModTime()
	if st.IsDir() {
		size = 0
		if kind == Disc {
			mod = discModTime(abs, mod)
		}
	}
	return Entry{
		RootID: run.root.ID, RelPath: rel, DiskRelPath: diskRel,
		Size: size, ModTime: mod, Kind: kind,
		Key: key, VerifiedRootVolume: run.sum.Status.SameStorage && key.Volume != 0 && key.Volume == run.sum.Status.FileKeyVolume,
	}, nil
}

// discModTime returns the newest mtime among the disc root and its BDMV/VIDEO_TS
// subfolders so an in-progress rip into BDMV/STREAM isn't emitted early.
func discModTime(abs string, base time.Time) time.Time {
	latest := base
	for _, sub := range []string{"BDMV", filepath.Join("BDMV", "STREAM"), "VIDEO_TS"} {
		if st, err := os.Stat(filepath.Join(abs, sub)); err == nil && st.ModTime().After(latest) {
			latest = st.ModTime()
		}
	}
	return latest
}

func keyIn(k FileKey, list []FileKey) bool {
	for _, x := range list {
		if x == k {
			return true
		}
	}
	return false
}

func discDirStatus(abs string) (isDisc bool, unreadable bool) {
	for _, name := range []string{"BDMV", "VIDEO_TS"} {
		st, err := os.Stat(filepath.Join(abs, name))
		if err == nil && st.IsDir() {
			return true, false
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			unreadable = true
		}
	}
	return false, unreadable
}

func isDiscDir(abs string) bool {
	isDisc, _ := discDirStatus(abs)
	return isDisc
}
