// Whole-file entries in the media pool. Only admission and index updates take
// the pool lock. File bodies stream independently; open readers and writers
// hold file leases released by the kernel if the serving process exits.
package blobcache

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/segcache"
)

// FileInfo describes one readable, content-addressed entry in a library.
type FileInfo struct {
	LibraryKey string
	Name       string
	Ref        Ref
	Size       int64
	LastOpen   time.Time
	InUse      bool
	Retained   bool
}

func (c *Cache) isClosed() bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	return closed
}

func (c *Cache) openAllocationFileLocked() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(c.dir, ".allocation.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	c.allocationFile = f
	return f, nil
}

func (c *Cache) dropAllocationFileLocked(f *os.File) {
	_ = f.Close()
	if c.allocationFile == f {
		c.allocationFile = nil
	}
}

func (c *Cache) lockPool(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.options.Unified && !c.options.Shared {
		return func() {}, nil
	}
	if c.options.CheckVolume != nil {
		if e := c.options.CheckVolume(); e != nil {
			return nil, e
		}
	}
	c.poolMu.Lock()
	if !c.options.Shared {
		return c.poolMu.Unlock, nil
	}
	if c.isClosed() {
		c.poolMu.Unlock()
		return nil, ErrClosed
	}
	f := c.allocationFile
	fresh := false
	if f == nil {
		var err error
		f, err = c.openAllocationFileLocked()
		if err != nil {
			c.poolMu.Unlock()
			return nil, err
		}
		fresh = true
	}
	var err error
	for {
		ok, e := tryFileLock(f, true)
		if ok {
			break
		}
		if e != nil {
			if !errors.Is(e, context.Canceled) && !errors.Is(e, context.DeadlineExceeded) {
				c.dropAllocationFileLocked(f)
				if !fresh && !c.isClosed() {
					var openErr error
					f, openErr = c.openAllocationFileLocked()
					if openErr != nil {
						err = openErr
						break
					}
					fresh = true
					continue
				}
			}
			err = e
			break
		}
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
		if err != nil {
			break
		}
	}

	if err != nil {
		c.poolMu.Unlock()
		return nil, err
	}
	unlock := func() {
		if err := unlockFile(f); err != nil {
			// Close releases the kernel lock even when explicit unlock fails.
			c.dropAllocationFileLocked(f)
			c.logger.Error("unlock media allocation", "err", err)
		}
		c.poolMu.Unlock()
	}
	if c.options.CheckVolume != nil {
		if err := c.options.CheckVolume(); err != nil {
			unlock()
			return nil, err
		}
	}
	return unlock, nil
}

// An admission holds the volume lock across both the segment and file decisions.
// Any file mutation invalidates the idle usage snapshot before changing disk.
func (c *Cache) guard(ctx context.Context) (func(), error) {
	unlock, err := c.lockPool(ctx)
	if err != nil {
		return nil, err
	}
	if c.options.Shared {
		if err = c.refreshForMutation(); err != nil {
			unlock()
			return nil, err
		}
	}
	return unlock, nil
}

func (c *Cache) readGuard() (func(), error) {
	unlock, err := c.lockPool(context.Background())
	if err != nil {
		return nil, err
	}
	if c.options.Shared {
		if err = c.refreshShared(); err != nil {
			unlock()
			return nil, err
		}
	}
	return unlock, nil
}

func (c *Cache) refreshForMutation() error {
	err := os.Remove(filepath.Join(c.dir, ".idle-usage"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return c.refreshShared()
}

func (c *Cache) listNamespaces() []*Namespace {
	c.mu.Lock()
	defer c.mu.Unlock()
	list := make([]*Namespace, 0, len(c.namespaces))
	for _, ns := range c.namespaces {
		list = append(list, ns)
	}
	return list
}

func (c *Cache) refreshShared() error {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		n := c.Namespace(entry.Name(), Quota{})
		if err := n.refreshIndex(); err != nil {
			return err
		}
		if err := n.recoverPublication(); err != nil {
			return err
		}
		if err := n.refreshPartials(); err != nil {
			return err
		}
		if err := n.readOwnerQuota(); err != nil {
			return err
		}
	}
	return nil
}

func (n *Namespace) refreshIndex() error { return n.reloadIndex(false) }

// refreshIndexUnlocked is for readers that do not hold the pool lock: a
// concurrent local mutation may not have saved its index yet, and reloading
// the file would drop it, so unsaved local state wins.
func (n *Namespace) refreshIndexUnlocked() error { return n.reloadIndex(true) }

// openMetadata allows Windows readers to share deletion with atomic replacement.
func (n *Namespace) openMetadata(name string) (*os.File, error) {
	if runtime.GOOS != "windows" {
		return os.Open(filepath.Join(n.dir, name))
	}
	root, err := os.OpenRoot(n.dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Open(name)
}

func (n *Namespace) reloadIndex(keepDirty bool) error {
	n.saveMu.Lock()
	defer n.saveMu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	if keepDirty && n.dirty {
		return nil
	}
	f, err := n.openMetadata(filepath.Base(n.indexPath()))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var info os.FileInfo
	var d indexDoc
	if f != nil {
		defer f.Close()
		info, err = f.Stat()
		if err != nil {
			return err
		}
		if n.indexInfo != nil && os.SameFile(info, n.indexInfo) && info.ModTime().Equal(n.indexInfo.ModTime()) {
			return nil
		}
		// Read the same generation whose identity we cache, even if the
		// pathname is replaced while the read is in progress.
		d, err = decodeIndex(f)
		if err != nil {
			return err
		}
	}
	var used, retained int64
	for h, e := range d.Blobs {
		if digest, err := ParseRef("blob:" + h); err != nil || digest != h || e == nil || e.Size < 0 {
			return errors.New("invalid media cache index")
		}
		e.Hash = h
		used += e.Size
		if e.Retained {
			retained += e.Size
		}
	}
	d.rebuildAliases()
	n.used = used
	n.retainedBytes = retained
	n.blobs = d.Blobs
	n.keys = d.Keys
	n.keyCreated = d.KeyCreated
	n.indexInfo = info
	n.dirty = false
	n.rewriteIndex = info != nil && d.Version != compatibleIndexVersion
	return nil
}

// A process may exit between publishing a verified body and replacing its
// index. Recover that single pending publication under the volume lock.
func (n *Namespace) recoverPublication() error {
	marker := filepath.Join(n.dir, ".publishing")
	data, err := os.ReadFile(marker)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	h, err := ParseRef(string(data))
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.blobs[h] == nil {
		if n.isOpenLocked(h) {
			return ErrFileInUse
		}
		if err = os.Remove(n.blobPath(h)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return os.Remove(marker)
}

func (n *Namespace) leasePath(kind, id string) string {
	return filepath.Join(n.dir, ".leases", kind+"-"+id)
}

func (n *Namespace) lease(kind, id string, exclusive bool) (*os.File, error) {
	path := n.leasePath(kind, id)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ok, err := tryFileLock(f, exclusive)
	if ok {
		return f, nil
	}
	f.Close()
	if err == nil {
		err = ErrFileInUse
	}
	return nil, err
}

func (n *Namespace) releaseLeaseLocked(kind, id string, lease *os.File) {
	if lease == nil {
		return
	}
	_ = lease.Close()
	if !n.remoteBusy(kind, id) {
		_ = os.Remove(n.leasePath(kind, id))
	}
}

// ErrFileInUse indicates an active reader or writer protects the requested entry.
var ErrFileInUse = errors.New("cache file in use")

// ErrFileRetained indicates durable data that cannot be cleared as cache.
var ErrFileRetained = errors.New("cache file retained")

func (n *Namespace) remoteBusy(kind, id string) bool {
	busy, err := n.remoteLeaseBusy(kind, id)
	return busy || err != nil
}

func (n *Namespace) remoteLeaseBusy(kind, id string) (bool, error) {
	if !n.cache.options.Shared {
		return false, nil
	}
	f, err := os.OpenFile(n.leasePath(kind, id), os.O_RDWR, 0)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	idle, err := tryFileLock(f, true)
	return !idle, err
}

func (n *Namespace) refreshPartials() error {
	dir, err := os.OpenRoot(n.partialsDir())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for id := range n.partials {
		if n.partialLocks[id] == nil {
			n.updatePartialLocked(id, 0, 0)
		}
	}
	for id := range n.partialReservations {
		if n.partialLocks[id] == nil {
			n.setPartialReservationLocked(id, 0)
		}
	}
	var claims []string
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".claim"); ok && len(id) == 64 && n.partialLocks[id] == nil {
			claims = append(claims, id)
		}
		id, ok := strings.CutSuffix(e.Name(), ".partial")
		if !ok || len(id) != 64 || n.partialLocks[id] != nil {
			continue
		}
		// On Windows, directory entries can report the pre-write size of
		// open files. Lstat on the root queries the file by handle and
		// shares delete access with the writer.
		st, err := dir.Lstat(e.Name())
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		n.updatePartialLocked(id, st.Size(), st.ModTime().UnixNano())
	}
	for _, id := range claims {
		path := filepath.Join(n.partialsDir(), id+".claim")
		if !n.remoteBusy("write", id) {
			_ = os.Remove(path)
			continue
		}
		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		size, ranged := strings.CutSuffix(string(raw), " range")
		total, err := strconv.ParseInt(size, 10, 64)
		if err != nil {
			return err
		}
		if e := n.partials[id]; e != nil {
			total -= e.Size
			if ranged {
				// Checkpoints may trail in-flight writes, conservatively keeping
				// the not-yet-checkpointed bytes reserved against disk headroom.
				data, err := os.ReadFile(n.partialMetaPath(id))
				if err != nil && !os.IsNotExist(err) {
					return err
				}
				var meta PartialMeta
				if err == nil {
					if err = json.Unmarshal(data, &meta); err != nil {
						return err
					}
				}
				e.Holes = max(e.Size-meta.Size, 0)
			}
		}
		n.setPartialReservationLocked(id, max(total, 0))
	}
	return nil
}

// busyReadersLocked only probes known reader lease files. Unopened entries
// never create or acquire lease files during owner statistics polling.
func (n *Namespace) busyReadersLocked() map[string]bool {
	busy := make(map[string]bool, len(n.openCounts))
	for h := range n.openCounts {
		busy[h] = true
	}
	if n.cache.options.Shared {
		entries, err := os.ReadDir(filepath.Join(n.dir, ".leases"))
		if err != nil && !os.IsNotExist(err) {
			for h := range n.blobs {
				busy[h] = true
			}
			return busy
		}
		for _, e := range entries {
			h, ok := strings.CutPrefix(e.Name(), "read-")
			if ok && n.blobs[h] != nil && n.remoteBusy("read", h) {
				busy[h] = true
			}
		}
	}
	return busy
}

type disposition uint8

const (
	fileIdle    disposition = 0
	fileReading disposition = 1 << iota
	fileRetained
	fileWriting
)

func fileDisposition(entry *blobEntry, reading bool) disposition {
	state := fileIdle
	if reading {
		state |= fileReading
	}
	if entry.Retained {
		state |= fileRetained
	}
	return state
}

func (n *Namespace) partialDispositionLocked(id string) disposition {
	if n.partialLocks[id] != nil || n.remoteBusy("write", id) {
		return fileWriting
	}
	return fileIdle
}

// ProtectedBytes counts retained files and resident bytes protected by active readers or writers.
func (c *Cache) ProtectedBytes() int64 {
	_, protected, _ := c.DiskSpace()
	return protected
}

// DiskSpace counts resident bytes and the subset that eviction must preserve.
func (c *Cache) DiskSpace() (retained, protected int64, err error) {
	inventory, err := c.Inventory(false)
	return inventory.Retained, inventory.Protected, err
}

type FileInventory struct {
	Retained, Protected int64
	Files               []FileInfo
}

// Inventory reads byte counts and, on request, file rows under one volume guard.
func (c *Cache) Inventory(includeFiles bool) (FileInventory, error) {
	unlock, err := c.readGuard()
	if err != nil {
		return FileInventory{}, err
	}
	defer unlock()
	var out FileInventory
	for _, n := range c.listNamespaces() {
		n.mu.Lock()
		out.Retained += n.used
		out.Protected += n.retainedBytes
		for h := range n.busyReadersLocked() {
			if e := n.blobs[h]; e != nil && fileDisposition(e, true) == fileReading {
				out.Protected += e.Size
			}
		}
		for id, pe := range n.partials {
			size := pe.Size - pe.Holes
			out.Retained += size
			if n.partialDispositionLocked(id) != fileIdle {
				out.Protected += size
			}
		}
		n.mu.Unlock()
	}
	if includeFiles {
		out.Files = c.filesLocked()
	}
	return out, nil
}

func (c *Cache) filesLocked() []FileInfo {
	var out []FileInfo
	for _, n := range c.listNamespaces() {
		n.mu.Lock()
		busy := n.busyReadersLocked()
		for h, e := range n.blobs {
			state := fileDisposition(e, busy[h])
			out = append(out, FileInfo{
				LibraryKey: n.libraryKey, Name: e.Name, Ref: Ref("blob:" + h),
				Size: e.Size, LastOpen: time.Unix(0, e.LastOpen),
				InUse: state&fileReading != 0, Retained: state&fileRetained != 0,
			})
		}
		n.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastOpen.Before(out[j].LastOpen) })
	return out
}

func (c *Cache) Files() []FileInfo {
	u, e := c.readGuard()
	if e != nil {
		return nil
	}
	defer u()
	return c.filesLocked()
}

func (c *Cache) EvictFile(key string, ref Ref) (int64, error) {
	u, e := c.guard(context.Background())
	if e != nil {
		return 0, e
	}
	defer u()
	h, e := ref.Hash()
	if e != nil {
		return 0, e
	}
	n := c.Namespace(key, Quota{})
	n.mu.Lock()
	if entry := n.blobs[h]; entry != nil && fileDisposition(entry, false)&fileRetained != 0 {
		n.mu.Unlock()
		return 0, ErrFileRetained
	}
	v, err := n.removeFileLocked(h)
	n.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return v, n.saveIndex()
}

// ClearFiles removes complete and interrupted transfers that are idle. Active
// readers and reservations remain visible and keep their capacity charge.
func (c *Cache) ClearFiles() (int64, error) {
	unlock, err := c.guard(context.Background())
	if err != nil {
		return 0, err
	}
	defer unlock()
	var freed int64
	var failures []error
	for _, n := range c.listNamespaces() {
		bytes, err := n.clearEligible()
		freed += bytes
		if err != nil {
			failures = append(failures, err)
		}
	}
	return freed, errors.Join(failures...)
}

func (n *Namespace) clearEligible() (int64, error) {
	var freed int64
	var failures []error
	n.mu.Lock()
	for h, entry := range n.blobs {
		if fileDisposition(entry, false)&fileRetained != 0 {
			continue
		}
		size, err := n.removeFileLocked(h)
		freed += size
		if err != nil {
			failures = append(failures, err)
		}
	}
	for id, pe := range n.partials {
		if n.partialDispositionLocked(id) != fileIdle {
			failures = append(failures, ErrFileInUse)
			continue
		}
		if size := n.removePartialLocked(pe); size > 0 {
			freed += size
		} else {
			failures = append(failures, errors.New("could not remove staged file"))
		}
	}
	if n.partialReserved > 0 {
		failures = append(failures, ErrFileInUse)
	}
	n.mu.Unlock()
	failures = append(failures, n.saveIndex())
	return freed, errors.Join(failures...)
}

func (c *Cache) AccountedBytes() int64 {
	a, b, e := c.FileUsage()
	if e != nil {
		return 0
	}
	return a + b
}

func (c *Cache) FileUsage() (int64, int64, error) {
	var retained, reserved int64
	err := c.WithAllocation(context.Background(), func(accounted, unwritten int64, _ segcache.FileCandidates) error {
		retained, reserved = accounted-unwritten, unwritten
		return nil
	})
	return retained, reserved, err
}

func (c *Cache) usage() (accounted, reserved int64) {
	for _, n := range c.listNamespaces() {
		n.mu.Lock()
		accounted += n.used + n.partialUsed + n.partialReserved
		reserved += n.partialReserved
		for _, pe := range n.partials {
			reserved += pe.Holes
		}
		n.mu.Unlock()
	}
	return
}

func (c *Cache) WithAllocation(ctx context.Context, fn func(int64, int64, segcache.FileCandidates) error) error {
	return c.runEvictionPasses(ctx, segcache.ErrPoolFull, func(pass *evictionPass) error {
		return c.withAllocation(ctx, fn, pass)
	})
}

func (c *Cache) withAllocation(ctx context.Context, fn func(int64, int64, segcache.FileCandidates) error, pass *evictionPass) error {
	unlock, err := c.lockPool(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if !c.options.Shared {
		a, r := c.usage()
		return fn(a, r, pass.fileCandidates)
	}
	// In steady-state, segment fills require one small counter read regardless
	// of the number of indexed items or libraries on the volume.
	path := filepath.Join(c.dir, ".idle-usage")
	if data, err := os.ReadFile(path); err == nil {
		if accounted, err := strconv.ParseInt(string(data), 10, 64); err == nil && accounted >= 0 {
			return fn(accounted, 0, func() ([]segcache.FileCandidate, error) {
				if err := c.refreshForMutation(); err != nil {
					return nil, err
				}
				return pass.fileCandidates()
			})
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := c.refreshShared(); err != nil {
		return err
	}
	a, r := c.usage()
	if r == 0 {
		gate, err := os.OpenFile(filepath.Join(c.dir, ".staging.lock"), os.O_RDWR, 0)
		if err != nil {
			return err
		}
		idle, err := tryFileLock(gate, true)
		gate.Close()
		if err != nil {
			return err
		}
		if idle {
			if err := atomicfile.Write(path, []byte(strconv.FormatInt(a, 10)), 0600); err != nil {
				return err
			}
		}
	}
	return fn(a, r, func() ([]segcache.FileCandidate, error) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		return pass.fileCandidates()
	})
}

func (n *Namespace) applyQuotaLocked() {
	n.quota = n.declared
	if n.owner != nil {
		if n.owner.MaxBytes > 0 {
			n.quota.MaxBytes = n.owner.MaxBytes
		}
		n.quota.TTL = n.owner.TTL
	}
	if !n.cache.options.Unified && n.quota.MaxBytes <= 0 {
		n.quota.MaxBytes = DefaultMaxBytes
	}
}

func (n *Namespace) readOwnerQuota() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	f, err := n.openMetadata("quota.json")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	var q Quota
	if err = json.Unmarshal(raw, &q); err != nil {
		return err
	}
	if q.MaxBytes < 0 || q.TTL < 0 {
		return errors.New("invalid stored library quota")
	}
	n.owner = &q
	n.applyQuotaLocked()
	return nil
}

// SetOwnerQuota persists an owner override independently of the manifest.
func (n *Namespace) SetOwnerQuota(q Quota) error {
	if n.cache.options.Disabled {
		return ErrTooLarge
	}
	if q.MaxBytes < 0 || q.TTL < 0 {
		return errors.New("invalid library quota")
	}
	u, e := n.cache.guard(context.Background())
	if e != nil {
		return e
	}
	defer u()
	data, e := json.Marshal(q)
	if e != nil {
		return e
	}
	p := filepath.Join(n.dir, "quota.json")
	if e = atomicfile.Write(p, data, 0600); e != nil {
		return e
	}
	n.mu.Lock()
	n.owner = &q
	n.applyQuotaLocked()
	n.mu.Unlock()
	n.sweep(0, "")
	return nil
}

func (n *Namespace) putUnified(ctx context.Context, key string, r io.Reader, size int64, expected, mime string, retained bool, verify func(Stat) error, imported *blobEntry) (Ref, error) {
	var id [16]byte
	rand.Read(id[:])
	p, err := n.OpenPartial(ctx, fmt.Sprintf("put-%x", id))
	if err != nil {
		return "", err
	}
	p.verifiedPut = true
	p.expectedDigest = strings.ToLower(strings.TrimSpace(expected))
	defer p.Close()
	defer func() {
		if !p.committed {
			_ = p.Discard()
		}
	}()
	if err = p.Reserve(ctx, size); err != nil {
		return "", err
	}
	var src io.Reader = &ctxReader{ctx, r}
	if size >= 0 {
		// A dishonest length must not displace other files before the mismatch
		// is noticed. Reserve rejected impossible sizes before they reach here.
		src = &boundedUploadReader{ctx: ctx, r: r, left: size}
	}
	stat, err := copyWithDigests(p.Writer(ctx), src)
	if err != nil {
		return "", err
	}
	if size >= 0 && p.size != size {
		return "", fmt.Errorf("blobcache: size mismatch: got %d, expected %d", p.size, size)
	}
	if expected != "" && !strings.EqualFold(strings.TrimSpace(expected), stat.SHA256) {
		return "", errors.New("blobcache: sha256 mismatch")
	}
	if verify != nil {
		if err := verify(stat); err != nil {
			return "", err
		}
	}
	result, err := p.commit(ctx, key, mime, &stat, retained, imported)
	if err == nil && n.cache.debugOn(ctx) {
		n.cache.logger.Debug("blobcache: put", "namespace_hash", blobKeyHash(n.key), "ref", result.Ref, "size", p.size, "key_hash", blobKeyHash(key), "unified", true)
	}
	return result.Ref, err
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *ctxReader) Read(b []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	return r.r.Read(b)
}
