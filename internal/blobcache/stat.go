package blobcache

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/lru"
)

// Stat describes the bytes of a blob. Digests are lowercase hexadecimal.
type Stat struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	SHA1   string `json:"sha1"`
	MD5    string `json:"md5"`
	CRC32  string `json:"crc32"`
}

const InteractiveStatBytes = 256 << 10
const MaxStatBytes int64 = 1 << 30

var errStatMismatch = errors.New("blobcache: bytes do not match the blob reference")

var errStatBusy = errors.New("blobcache: all digest workers are busy")

type verifiedStat struct {
	Stat
	file os.FileInfo
}

// Digests are reusable only for the same backing file and generation.
var digestCache = struct {
	sync.Mutex
	entries *lru.Cache[string, verifiedStat]
}{entries: lru.New(lru.Options[string, verifiedStat]{MaxEntries: 4096})}

var digestWorkers = make(chan struct{}, 2)

func copyWithDigests(dst io.Writer, src io.Reader) (Stat, error) {
	sha, shaOne, md, crc := sha256.New(), sha1.New(), md5.New(), crc32.NewIEEE()
	size, err := io.Copy(io.MultiWriter(dst, sha, shaOne, md, crc), src)
	if err != nil {
		return Stat{}, err
	}
	return Stat{
		Size: size, SHA256: hex.EncodeToString(sha.Sum(nil)), SHA1: hex.EncodeToString(shaOne.Sum(nil)),
		MD5: hex.EncodeToString(md.Sum(nil)), CRC32: hex.EncodeToString(crc.Sum(nil)),
	}, nil
}

func sameFileGeneration(a, b os.FileInfo) bool {
	return a != nil && b != nil && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

func rememberStat(stat Stat, info os.FileInfo) {
	if info == nil || info.Size() != stat.Size {
		return
	}
	digestCache.Lock()
	digestCache.entries.Add(stat.SHA256, verifiedStat{stat, info})
	digestCache.Unlock()
}

type stagedSource struct {
	*fileSource
	stat verifiedStat
}

// StatOwned describes a source already opened through the plugin's ownership
// checks. maxBytes limits cold reads, while staged and cached digests take no
// file reads. The caller closes src.
func StatOwned(ctx context.Context, ref Ref, src io.ReadSeekCloser, maxBytes int64) (Stat, error) {
	var info os.FileInfo
	var err error
	var file *os.File
	switch source := src.(type) {
	case *stagedSource:
		current, err := source.f.Stat()
		if err != nil {
			return Stat{}, err
		}
		if !sameFileGeneration(source.stat.file, current) {
			return Stat{}, errStatMismatch
		}
		return source.stat.Stat, nil
	case *fileSource:
		file = source.f
		info, err = file.Stat()
		if err != nil {
			return Stat{}, err
		}
	}
	var size int64
	if info != nil {
		size = info.Size()
	} else if s, ok := src.(interface{ Size() int64 }); ok {
		size = s.Size()
	} else {
		var err error
		size, err = src.Seek(0, io.SeekEnd)
		if err != nil {
			return Stat{}, err
		}
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return Stat{}, err
		}
	}
	hash, err := ref.Hash()
	if strings.HasPrefix(ref.String(), DurableRefPrefix) {
		hash, err = ParseDurableRef(ref)
	}
	if err != nil {
		return Stat{}, err
	}
	digestCache.Lock()
	verified, ok := digestCache.entries.Get(hash)
	digestCache.Unlock()
	if ok && sameFileGeneration(verified.file, info) {
		return verified.Stat, nil
	}
	if size < 0 || size > maxBytes {
		return Stat{}, ErrTooLarge
	}
	select {
	case digestWorkers <- struct{}{}:
		defer func() { <-digestWorkers }()
	default:
		return Stat{}, errStatBusy
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return Stat{}, err
	}
	stat, err := copyWithDigests(io.Discard, &boundedUploadReader{ctx: ctx, r: src, left: size})
	if err != nil {
		return Stat{}, err
	}
	if stat.Size != size || stat.SHA256 != hash {
		return Stat{}, errStatMismatch
	}
	if file != nil {
		after, err := file.Stat()
		if err != nil {
			return Stat{}, err
		}
		if !sameFileGeneration(info, after) {
			return Stat{}, errStatMismatch
		}
		rememberStat(stat, after)
	}
	return stat, nil
}
