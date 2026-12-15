package newznab

import (
	"crypto/sha256"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	maxTorrentDescriptors     = 2048
	maxCachedTorrentFileList  = 2000
	maxTorrentDescriptorBytes = 32 << 20
	torrentDescriptorTTL      = time.Hour
)

type torrentDescriptor struct {
	hash, magnet string
	private      bool
	files        []core.ReleaseFile
	source       *core.TorrentSource
	cost         int64
	expires      time.Time
}

type torrentDescriptorCache struct {
	mu      sync.Mutex
	entries *lru.Cache[[32]byte, torrentDescriptor]
}

// Include the configuration and download identity, so replacing an indexer or
// its credentials cannot reuse an old descriptor. The cache stores no release
// targets, ranking, viewer information or negative availability decisions.
func torrentDescriptorKey(cfg config.Indexer, r core.Release) [32]byte {
	b, _ := json.Marshal(struct {
		Config        config.Indexer
		ID, GUID, URL string
	}{cfg, r.ID, r.GUID, r.NZBURL})
	return sha256.Sum256(b)
}

func (c *torrentDescriptorCache) get(key [32]byte, now time.Time) (torrentDescriptor, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return torrentDescriptor{}, false
	}
	e, ok := c.entries.Get(key)
	if ok && !now.Before(e.expires) {
		c.entries.Remove(key)
		ok = false
	}
	e.files = slices.Clone(e.files)
	return e, ok
}

func (c *torrentDescriptorCache) put(key [32]byte, r core.Release, now time.Time) {
	// Trackers and display names come from external torrent documents. Do
	// not let one oversized magnet defeat the cache's memory bound.
	magnetSize := len(r.TorrentMagnet())
	if magnetSize > 16<<10 {
		return
	}
	var cachedFiles []core.ReleaseFile
	if len(r.TorrentFiles) > 0 && len(r.TorrentFiles) <= maxCachedTorrentFileList {
		cachedFiles = slices.Clone(r.TorrentFiles)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = lru.New(lru.Options[[32]byte, torrentDescriptor]{
			MaxEntries: maxTorrentDescriptors,
			MaxCost:    maxTorrentDescriptorBytes,
			Cost:       func(_ [32]byte, e torrentDescriptor) int64 { return e.cost },
		})
	}
	c.entries.Add(key, torrentDescriptor{
		hash: r.InfoHash, magnet: r.MagnetURL, private: r.Private, files: cachedFiles,
		source: r.TorrentSource(), cost: int64(magnetSize + len(r.TorrentData())), expires: now.Add(torrentDescriptorTTL),
	})
}
