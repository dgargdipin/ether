package service

import (
	"errors"
	"io/fs"
	"os"
	"sync"
)

// ownerNames is the set of file names in one private owner upload folder.
//
// List pages stamp every poster and backdrop URL with the owner upload's
// version. Asking the disk for each title costs one stat per title and image
// kind on every page, and on Windows a stat of a missing file is slow enough
// that a 400-title page spent seconds outside the database (#1566). Only this
// package writes the folder: upload renames a finished temporary file into
// place and ClearOwner removes files. So the folder is listed once per process
// and each of those writes updates the set, which keeps it exact without
// timers. Only names that really exist are then asked about on disk.
type ownerNames struct {
	mu     sync.Mutex
	loaded bool
	names  map[string]struct{}
}

var ownerFolders sync.Map // folder path → *ownerNames

func ownerFolder(dir string) *ownerNames {
	v, _ := ownerFolders.LoadOrStore(dir, &ownerNames{})
	return v.(*ownerNames)
}

// mayExist reports false only when the folder listing proves name is absent.
// When the folder cannot be listed the caller asks the disk as before.
func (o *ownerNames) mayExist(dir, name string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.loaded {
		// Listing under the lock orders it with a concurrent upload: the
		// upload's add either waits for this listing or is seen by it.
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
		o.names = make(map[string]struct{}, len(entries))
		for _, entry := range entries {
			o.names[entry.Name()] = struct{}{}
		}
		o.loaded = true
	}
	_, ok := o.names[name]
	return ok
}

func (o *ownerNames) add(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.loaded {
		o.names[name] = struct{}{}
	}
}

func (o *ownerNames) remove(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.loaded {
		delete(o.names, name)
	}
}
