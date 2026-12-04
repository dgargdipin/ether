package stream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
)

const (
	rarLayoutCacheVersion = 1
	rarLayoutCacheKind    = "rar-layout-v1"
	rarHeaderProbeBytes   = 32
)

type cachedRARLayout struct {
	Version  int               `json:"version"`
	Identity string            `json:"identity"`
	Volumes  []cachedRARVolume `json:"volumes"`
}

type cachedRARVolume struct {
	FileIndex    int               `json:"fileIndex"`
	Listing      archive.RARVolume `json:"listing"`
	HeaderOffset int64             `json:"headerOffset,omitempty"`
	HeaderHash   string            `json:"headerHash,omitempty"`
	Headers      []cachedRARHeader `json:"headers,omitempty"`
}

type cachedRARHeader struct {
	Name   string `json:"name"`
	Offset int64  `json:"offset"`
	Hash   string `json:"hash"`
}

// rarVolumeSetIdentity binds a listing to the exact NZB posts and their
// ordering-independent article identities. The release digest is the outer
// cache key; this second digest prevents a candidate regrouping from reusing
// offsets for a different volume set in the same release.
func rarVolumeSetIdentity(vols []*postedFile) string {
	ordered := append([]*postedFile(nil), vols...)
	slices.SortFunc(ordered, func(a, b *postedFile) int { return a.idx - b.idx })
	h := sha256.New()
	for _, pf := range ordered {
		_, _ = fmt.Fprintf(h, "%d\x00%s\x00%d\x00", pf.idx, pf.file.OriginalName(), len(pf.file.Segments))
		for _, segment := range pf.file.Segments {
			_, _ = fmt.Fprintf(h, "%d:%s\x00", segment.Number, segment.MessageID)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func rarHeaderSampleIndexes(n int) map[int]bool {
	out := make(map[int]bool)
	if n <= 0 {
		return out
	}
	const samples = 8
	for i := 0; i < min(n, samples); i++ {
		at := 0
		if n > 1 && min(n, samples) > 1 {
			at = i * (n - 1) / (min(n, samples) - 1)
		}
		out[at] = true
	}
	return out
}

func firstRARHeader(v *archive.RARVolume) int64 {
	if v == nil {
		return -1
	}
	for _, file := range v.Files {
		if file.HeaderOffset >= 0 {
			return file.HeaderOffset
		}
	}
	return -1
}

func (b *builder) rarHeaderHash(ctx context.Context, pf *postedFile, offset int64) (string, error) {
	if offset < 0 || offset > pf.Size()-rarHeaderProbeBytes {
		return "", fmt.Errorf("stream: cached RAR header offset %d is outside %s: %w", offset, pf.Name(), ErrCorrupt)
	}
	var probe [rarHeaderProbeBytes]byte
	n, err := b.reader(ctx, pf).ReadAt(probe[:], offset)
	if n != len(probe) {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return "", err
	}
	sum := sha256.Sum256(probe[:])
	return hex.EncodeToString(sum[:]), nil
}

func (b *builder) storeCachedRARLayout(ctx context.Context, vols []*postedFile, parsed []*archive.RARVolume) {
	started := time.Now()
	if b.e.discLayouts == nil || len(vols) == 0 || len(vols) != len(parsed) || b.rel.digest == "" {
		return
	}
	identity := rarVolumeSetIdentity(vols)
	record := cachedRARLayout{Version: rarLayoutCacheVersion, Identity: identity, Volumes: make([]cachedRARVolume, len(vols))}
	samples := rarHeaderSampleIndexes(len(vols))
	for i := range vols {
		if parsed[i] == nil {
			return
		}
		for _, file := range parsed[i].Files {
			if file.Encrypted || file.Encryption != nil {
				return // decryption state is deliberately process-local
			}
		}
		record.Volumes[i] = cachedRARVolume{FileIndex: vols[i].idx, Listing: *parsed[i]}
		for _, file := range parsed[i].Files {
			hash, err := b.rarHeaderHash(ctx, vols[i], file.HeaderOffset)
			if err != nil {
				return
			}
			record.Volumes[i].Headers = append(record.Volumes[i].Headers, cachedRARHeader{Name: file.Name, Offset: file.HeaderOffset, Hash: hash})
		}
		if samples[i] {
			record.Volumes[i].HeaderOffset = firstRARHeader(parsed[i])
			hash, err := b.rarHeaderHash(ctx, vols[i], record.Volumes[i].HeaderOffset)
			if err != nil {
				return
			}
			record.Volumes[i].HeaderHash = hash
		}
	}
	data, err := json.Marshal(record)
	if err == nil {
		if err = b.e.discLayouts.Put(b.rel.digest, rarLayoutCacheKind, identity, data); err == nil {
			b.e.log.Debug("persisted RAR member layout", "volumes", len(vols), "bytes", len(data), "took", time.Since(started))
		}
	}
}

func (b *builder) loadCachedRARLayout(ctx context.Context, vols []*postedFile) ([]*postedFile, []*archive.RARVolume, func(), func(context.Context, *archive.Member) error, bool) {
	started := time.Now()
	if b.e.discLayouts == nil || len(vols) == 0 || b.rel.digest == "" {
		return nil, nil, nil, nil, false
	}
	identity := rarVolumeSetIdentity(vols)
	data, ok := b.e.discLayouts.Get(b.rel.digest, rarLayoutCacheKind, identity)
	if !ok {
		return nil, nil, nil, nil, false
	}
	drop := sync.OnceFunc(func() {
		_ = b.e.discLayouts.Delete(b.rel.digest, rarLayoutCacheKind, identity)
		b.rel.invalidatePlan.Store(true)
	})
	var record cachedRARLayout
	if json.Unmarshal(data, &record) != nil || record.Version != rarLayoutCacheVersion || record.Identity != identity || len(record.Volumes) != len(vols) {
		drop()
		return nil, nil, nil, nil, false
	}
	byIndex := make(map[int]*postedFile, len(vols))
	for _, pf := range vols {
		byIndex[pf.idx] = pf
	}
	ordered := make([]*postedFile, len(vols))
	parsed := make([]*archive.RARVolume, len(vols))
	for i := range record.Volumes {
		entry := &record.Volumes[i]
		pf := byIndex[entry.FileIndex]
		if pf == nil || entry.Listing.Format != archive.FormatRAR4 && entry.Listing.Format != archive.FormatRAR5 {
			drop()
			return nil, nil, nil, nil, false
		}
		for _, file := range entry.Listing.Files {
			if file.Encrypted || file.Encryption != nil || file.HeaderOffset < 0 || file.DataOffset < 0 || file.PackedSize < 0 {
				drop()
				return nil, nil, nil, nil, false
			}
		}
		if entry.HeaderHash != "" {
			hash, err := b.rarHeaderHash(ctx, pf, entry.HeaderOffset)
			if err != nil || hash != entry.HeaderHash {
				drop()
				return nil, nil, nil, nil, false
			}
		}
		ordered[i], parsed[i] = pf, &entry.Listing
	}
	validate := func(ctx context.Context, member *archive.Member) error {
		seen := make(map[int]bool)
		for _, extent := range member.Extents {
			if extent.Volume < 0 || extent.Volume >= len(record.Volumes) || seen[extent.Volume] {
				continue
			}
			seen[extent.Volume] = true
			entry := &record.Volumes[extent.Volume]
			var header *cachedRARHeader
			for i := range entry.Headers {
				if entry.Headers[i].Name == member.Name {
					header = &entry.Headers[i]
					break
				}
			}
			if header == nil {
				drop()
				return fmt.Errorf("stream: cached RAR member %s has no header in volume %d: %w", member.Name, extent.Volume+1, ErrCorrupt)
			}
			hash, err := b.rarHeaderHash(ctx, ordered[extent.Volume], header.Offset)
			if err != nil || hash != header.Hash {
				drop()
				if err == nil {
					err = ErrCorrupt
				}
				return fmt.Errorf("stream: cached RAR member %s header changed in volume %d: %w", member.Name, extent.Volume+1, err)
			}
		}
		return nil
	}
	b.e.log.Debug("restored persistent RAR member layout", "volumes", len(vols), "bytes", len(data), "took", time.Since(started))
	return ordered, parsed, drop, validate, true
}
