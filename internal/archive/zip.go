package archive

import (
	"bufio"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

const (
	// Supported ZIP compression methods.
	ZIPMethodStore   uint16 = 0
	ZIPMethodDeflate uint16 = 8
	ZIPMethodZstd    uint16 = 93
	zipZstdMaxWindow        = 64 << 20

	zipEOCDLen        = 22
	zip64LocLen       = 20
	zip64EOCDMinLen   = 56
	zipCDHeaderMinLen = 46
	zipLocalHdrMinLen = 30
	zipMaxTailSearch  = 65535 + zipEOCDLen + zip64LocLen
	// ZIPMaxTailSearch is the maximum tail window scanned for a ZIP EOCD record.
	ZIPMaxTailSearch  = zipMaxTailSearch
	zipMaxCDSize      = 32 << 20
	zipMaxMembers     = 131072
	zipAttrDirectory  = 0x10
	zipFlagDescriptor = 1 << 3
	zipFlagUTF8       = 1 << 11
)

var (
	sigZIPEOCD      = []byte("PK\x05\x06")
	sigZIP64Locator = []byte("PK\x06\x07")
	sigZIP64EOCD    = []byte("PK\x06\x06")
	sigZIPCD        = []byte("PK\x01\x02")
	sigZIPLocal     = []byte("PK\x03\x04")
)

var zipMethodNames = map[uint16]string{
	0:  "store",
	1:  "shrink",
	6:  "implode",
	8:  "deflate",
	9:  "deflate64",
	12: "bzip2",
	14: "lzma",
	93: "zstd",
	95: "xz",
	98: "ppmd",
	99: "aes",
}

func zipMethodName(m uint16) string {
	if s, ok := zipMethodNames[m]; ok {
		return s
	}
	return fmt.Sprintf("zip:%d", m)
}

// ZIPEntry is one record parsed from a ZIP Central Directory without reading
// each member's Local File Header. Call ResolveZIPEntry to read only the chosen
// member's Local File Header and locate its payload offset.
type ZIPEntry struct {
	Member
	RawName     string // unmodified bytes from the central directory
	CompSize    int64
	CRC32       uint32
	MethodCode  uint16
	Flags       uint16
	LocalOffset int64 // global offset of the 30-byte Local File Header
}

// ZIPDirectoryMembers returns member metadata in directory order. Each stored
// member retains its exact record for later resolution, including duplicates.
func ZIPDirectoryMembers(entries []ZIPEntry) []Member {
	members := make([]Member, len(entries))
	for i := range entries {
		members[i] = entries[i].Member
		if entries[i].Stored && !entries[i].Dir {
			members[i].zipEntry = &entries[i]
		}
	}
	return members
}

// ResolveStoredZIP locates a directory member's stored payload, with extents
// relative to the concatenated volumes. The boolean reports whether the member
// needed ZIP resolution.
func (m Member) ResolveStoredZIP(vols []Volume) (Member, bool, error) {
	if m.zipEntry == nil {
		return m, false, nil
	}
	resolved, _, err := ResolveZIPEntry(vols, *m.zipEntry)
	return resolved, true, err
}

func zipVolumeBounds(vols []Volume) ([]int64, int64, error) {
	if len(vols) == 0 {
		return nil, 0, fmt.Errorf("archive: zip has no volumes: %w", ErrNotArchive)
	}
	starts := make([]int64, len(vols)+1)
	for i, v := range vols {
		if v.Size < 0 {
			return nil, 0, fmt.Errorf("archive: zip volume %d has negative size: %w", i, ErrCorrupt)
		}
		if v.Size > math.MaxInt64-starts[i] {
			return nil, 0, fmt.Errorf("archive: zip volume sizes overflow: %w", ErrCorrupt)
		}
		starts[i+1] = starts[i] + v.Size
	}
	totalSize := starts[len(vols)]
	if totalSize < zipEOCDLen {
		return nil, 0, fmt.Errorf("archive: zip too short (%d bytes): %w", totalSize, ErrNotArchive)
	}
	return starts, totalSize, nil
}

// ReadZIPDirectory reads only the End of Central Directory (including ZIP64
// extensions) and Central Directory of a single or split ZIP archive. Unlike
// ListZIP, it does not probe offset 0 or read per-member Local File Headers,
// keeping remote range reads O(1) even for multi-thousand-file archives.
func ReadZIPDirectory(vols []Volume) ([]ZIPEntry, error) {
	starts, totalSize, err := zipVolumeBounds(vols)
	if err != nil {
		return nil, err
	}
	mr := NewMultiReader(vols)

	tailLen := min(totalSize, int64(zipMaxTailSearch))
	tailOff := totalSize - tailLen
	tail := make([]byte, tailLen)
	if err := readAt(mr, tail, tailOff, totalSize); err != nil {
		return nil, err
	}

	var loc zipDirectoryLocation
	var endErr error
	// An EOCD-shaped sequence may occur inside the actual ZIP comment.
	for i := len(tail) - zipEOCDLen; i >= 0; i-- {
		if !bytes.Equal(tail[i:i+4], sigZIPEOCD) || int(binary.LittleEndian.Uint16(tail[i+20:i+22])) != len(tail)-i-zipEOCDLen {
			continue
		}
		loc, err = locateZIPDirectory(vols, starts, mr, tail, tailOff, i, totalSize)
		if err == nil {
			break
		}
		endErr = err
	}
	if err != nil {
		return nil, endErr
	}
	if !loc.valid {
		return nil, fmt.Errorf("archive: zip EOCD not found: %w", ErrCorrupt)
	}
	cdSize, cdGlobalOff, numRecords := loc.size, loc.offset, loc.count

	if cdSize > zipMaxCDSize {
		return nil, fmt.Errorf("archive: zip central directory %d bytes exceeds %d limit: %w", cdSize, zipMaxCDSize, ErrUnsupported)
	}
	if numRecords > zipMaxMembers {
		return nil, fmt.Errorf("archive: zip member count %d exceeds %d limit: %w", numRecords, zipMaxMembers, ErrUnsupported)
	}

	cd := make([]byte, cdSize)
	if err := readAt(mr, cd, cdGlobalOff, totalSize); err != nil {
		return nil, err
	}

	entries := make([]ZIPEntry, 0, numRecords)
	pos := 0
	for i := uint64(0); i < numRecords; i++ {
		if len(cd)-pos < zipCDHeaderMinLen || !bytes.Equal(cd[pos:pos+4], sigZIPCD) {
			return nil, fmt.Errorf("archive: zip central directory entry %d corrupt: %w", i, ErrCorrupt)
		}
		hdr := cd[pos : pos+zipCDHeaderMinLen]
		flags := binary.LittleEndian.Uint16(hdr[8:10])
		method := binary.LittleEndian.Uint16(hdr[10:12])
		wantCRC := binary.LittleEndian.Uint32(hdr[16:20])
		compSize := uint64(binary.LittleEndian.Uint32(hdr[20:24]))
		uncompSize := uint64(binary.LittleEndian.Uint32(hdr[24:28]))
		nameLen := int(binary.LittleEndian.Uint16(hdr[28:30]))
		extraLen := int(binary.LittleEndian.Uint16(hdr[30:32]))
		commentLen := int(binary.LittleEndian.Uint16(hdr[32:34]))
		diskStart := uint32(binary.LittleEndian.Uint16(hdr[34:36]))
		extAttrs := binary.LittleEndian.Uint32(hdr[38:42])
		localOff := uint64(binary.LittleEndian.Uint32(hdr[42:46]))

		recLen := zipCDHeaderMinLen + nameLen + extraLen + commentLen
		if recLen > len(cd)-pos {
			return nil, fmt.Errorf("archive: zip central directory entry %d truncated: %w", i, ErrCorrupt)
		}
		nameBytes := cd[pos+zipCDHeaderMinLen : pos+zipCDHeaderMinLen+nameLen]
		extra := cd[pos+zipCDHeaderMinLen+nameLen : pos+zipCDHeaderMinLen+nameLen+extraLen]
		pos += recLen

		if uncompSize == 0xffffffff || compSize == 0xffffffff || localOff == 0xffffffff || diskStart == 0xffff {
			var err error
			uncompSize, compSize, localOff, diskStart, err = parseZIP64Extra(extra, uncompSize, compSize, localOff, diskStart)
			if err != nil {
				return nil, err
			}
		}
		if uncompSize > math.MaxInt64 || compSize > math.MaxInt64 {
			return nil, fmt.Errorf("archive: zip member size overflows int64: %w", ErrCorrupt)
		}

		name := zipDisplayName(nameBytes, flags, extra)
		creator := hdr[5]
		unixDir := (creator == 3 || creator == 19) && (extAttrs>>16)&0170000 == 0040000
		isDir := unixDir || strings.HasSuffix(name, "/") || strings.HasSuffix(string(nameBytes), "/") ||
			strings.HasSuffix(string(nameBytes), `\`) || (extAttrs&zipAttrDirectory != 0 && uncompSize == 0)
		encrypted := (flags&0x01) != 0 || method == 99
		stored := method == ZIPMethodStore && !encrypted && compSize == uncompSize

		var localGlobalOff int64
		if !isDir {
			if len(vols) > 1 && int(diskStart) < len(vols) && localOff < uint64(vols[diskStart].Size) {
				localGlobalOff = starts[diskStart] + int64(localOff)
			} else if localOff < uint64(totalSize) {
				localGlobalOff = int64(localOff)
			} else {
				return nil, fmt.Errorf("archive: zip member %q local header offset %d out of range: %w", name, localOff, ErrCorrupt)
			}
		}

		entries = append(entries, ZIPEntry{
			Member: Member{
				Name:      name,
				Size:      int64(uncompSize),
				Stored:    stored,
				Encrypted: encrypted,
				Dir:       isDir,
				Method:    zipMethodName(method),
			},
			RawName:     string(nameBytes),
			CompSize:    int64(compSize),
			CRC32:       wantCRC,
			MethodCode:  method,
			Flags:       flags,
			LocalOffset: localGlobalOff,
		})
	}
	// The optional central-directory digital signature may follow the file records.
	rest := cd[pos:]
	if len(rest) != 0 && (len(rest) < 6 || !bytes.Equal(rest[:4], []byte("PK\x05\x05")) ||
		int(binary.LittleEndian.Uint16(rest[4:6])) != len(rest)-6) {
		return nil, fmt.Errorf("archive: extra data after zip directory entries: %w", ErrCorrupt)
	}
	return entries, nil
}

// ResolveZIPEntry reads only entry's Local File Header to compute the
// global payload data offset inside vols (and populates Extents on the
// returned Member when entry is stored uncompressed).
func ResolveZIPEntry(vols []Volume, entry ZIPEntry) (Member, int64, error) {
	_, totalSize, err := zipVolumeBounds(vols)
	if err != nil {
		return Member{}, 0, err
	}
	if entry.LocalOffset < 0 || entry.LocalOffset >= totalSize {
		return Member{}, 0, fmt.Errorf("archive: zip member %q local header offset %d out of range: %w", entry.Name, entry.LocalOffset, ErrCorrupt)
	}
	mr := NewMultiReader(vols)
	var lfh [zipLocalHdrMinLen]byte
	if err := readAt(mr, lfh[:], entry.LocalOffset, totalSize); err != nil {
		return Member{}, 0, err
	}
	if !bytes.Equal(lfh[:4], sigZIPLocal) {
		return Member{}, 0, fmt.Errorf("archive: zip member %q missing local header signature: %w", entry.Name, ErrCorrupt)
	}
	lfhFlags := binary.LittleEndian.Uint16(lfh[6:8])
	lfhMethod := binary.LittleEndian.Uint16(lfh[8:10])
	if lfhMethod != entry.MethodCode || (lfhFlags^entry.Flags)&(0x01|zipFlagDescriptor) != 0 {
		return Member{}, 0, fmt.Errorf("archive: zip member %q local flags or method disagree with directory: %w", entry.Name, ErrCorrupt)
	}
	lfhNameLen := int64(binary.LittleEndian.Uint16(lfh[26:28]))
	lfhExtraLen := int64(binary.LittleEndian.Uint16(lfh[28:30]))
	nameOff := entry.LocalOffset + zipLocalHdrMinLen
	if lfhNameLen+lfhExtraLen > totalSize-nameOff {
		return Member{}, 0, fmt.Errorf("archive: zip member %q has a truncated local header: %w", entry.Name, ErrCorrupt)
	}
	dataOff := nameOff + lfhNameLen + lfhExtraLen
	if err := verifyZIPLocal(mr, entry, lfh[:], nameOff, lfhNameLen, lfhExtraLen, totalSize); err != nil {
		return Member{}, 0, err
	}
	dataSize := entry.CompSize
	if entry.Stored {
		dataSize = entry.Size
	}
	if dataOff < 0 || dataSize < 0 || dataOff > totalSize || dataSize > totalSize-dataOff {
		return Member{}, 0, fmt.Errorf("archive: zip member %q data [%d,+%d) exceeds archive size %d: %w", entry.Name, dataOff, dataSize, totalSize, ErrCorrupt)
	}
	m := entry.Member
	if entry.Stored {
		m.zipCRC = &entry.CRC32
		if entry.Size > 0 {
			m.Extents = []Extent{{Volume: 0, Offset: dataOff, Size: entry.Size}}
		}
	}
	return m, dataOff, nil
}

func verifyZIPLocal(mr *MultiReader, entry ZIPEntry, lfh []byte, nameOff, nameLen, extraLen, totalSize int64) error {
	if nameLen != int64(len(entry.RawName)) {
		return fmt.Errorf("archive: zip member %q local name disagrees with directory: %w", entry.Name, ErrCorrupt)
	}
	crc := binary.LittleEndian.Uint32(lfh[14:18])
	comp := uint64(binary.LittleEndian.Uint32(lfh[18:22]))
	uncomp := uint64(binary.LittleEndian.Uint32(lfh[22:26]))
	descriptor := entry.Flags&zipFlagDescriptor != 0
	zip64Sizes := comp == 0xffffffff || uncomp == 0xffffffff
	readLen := nameLen
	if zip64Sizes && !descriptor {
		readLen += extraLen
	}
	local := make([]byte, readLen)
	if err := readAt(mr, local, nameOff, totalSize); err != nil {
		return err
	}
	if string(local[:nameLen]) != entry.RawName {
		return fmt.Errorf("archive: zip member %q local name disagrees with directory: %w", entry.Name, ErrCorrupt)
	}
	if zip64Sizes && !descriptor {
		var err error
		uncomp, comp, _, _, err = parseZIP64Extra(local[nameLen:], uncomp, comp, 0, 0)
		if err != nil {
			return err
		}
	}
	if (crc != entry.CRC32 && !(descriptor && crc == 0)) ||
		(comp != uint64(entry.CompSize) && !(descriptor && (comp == 0 || comp == 0xffffffff))) ||
		(uncomp != uint64(entry.Size) && !(descriptor && (uncomp == 0 || uncomp == 0xffffffff))) {
		return fmt.Errorf("archive: zip member %q local sizes or checksum disagree with directory: %w", entry.Name, ErrCorrupt)
	}
	return nil
}

// ZIPMethodSupported reports whether a ZIP member can be decoded.
func ZIPMethodSupported(method uint16) bool {
	return method == ZIPMethodStore || method == ZIPMethodDeflate || method == ZIPMethodZstd
}

// NewZIPZstdReader streams a Zstandard member with a bounded decoder window.
// Callers must verify the ZIP member's uncompressed size and CRC-32.
func NewZIPZstdReader(r io.Reader, maxWindow uint64) (io.ReadCloser, error) {
	src := bufio.NewReader(r)
	if _, err := src.Peek(1); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	decoder, err := zstd.NewReader(src, zstd.WithDecoderConcurrency(1), zstd.WithDecodeBuffersBelow(0),
		zstd.WithDecoderMaxMemory(min(maxWindow, zipZstdMaxWindow)))
	if err != nil {
		return nil, err
	}
	return decoder.IOReadCloser(), nil
}

// OpenZIPDataReader decodes a ZIP member payload stream r
// and checks uncompressed length during reads and IEEE CRC-32 at EOF.
func OpenZIPDataReader(r io.Reader, name string, method uint16, uncompSize int64, wantCRC uint32) (io.ReadCloser, error) {
	if uncompSize < 0 {
		return nil, fmt.Errorf("archive: zip member %q has negative size: %w", name, ErrCorrupt)
	}
	var raw io.ReadCloser
	switch method {
	case ZIPMethodStore:
		raw = io.NopCloser(r)
	case ZIPMethodDeflate:
		raw = flate.NewReader(r)
	case ZIPMethodZstd:
		var err error
		raw, err = NewZIPZstdReader(r, zipZstdMaxWindow)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("archive: zip member %q method %s: %w", name, zipMethodName(method), ErrUnsupported)
	}
	return &zipVerifyReader{
		rc:        raw,
		crc:       crc32.NewIEEE(),
		wantCRC:   wantCRC,
		wantSize:  uncompSize,
		remaining: uncompSize,
		name:      name,
	}, nil
}

// ListZIP reads the End of Central Directory (including ZIP64 extensions) and
// Central Directory of a single or concatenated/split ZIP archive, then
// inspects each stored member's 30-byte Local File Header to compute exact
// zero-extract data extents across vols.
func ListZIP(vols []Volume) ([]Member, error) {
	_, totalSize, err := zipVolumeBounds(vols)
	if err != nil {
		return nil, err
	}
	mr := NewMultiReader(vols)
	var head [8]byte
	if err := readAt(mr, head[:4], 0, totalSize); err != nil {
		return nil, err
	}
	if Detect(head[:4]) != FormatZIP {
		return nil, fmt.Errorf("archive: zip missing PK signature: %w", ErrNotArchive)
	}

	entries, err := ReadZIPDirectory(vols)
	if err != nil {
		return nil, err
	}
	members := make([]Member, 0, len(entries))
	for _, entry := range entries {
		if entry.Dir || !entry.Stored {
			members = append(members, entry.Member)
			continue
		}
		m, _, err := ResolveZIPEntry(vols, entry)
		if err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, nil
}

// OpenZIPMember sequentially decodes a ZIP member matched
// by match(nonDirIndex, member). It verifies CRC-32 and uncompressed size when
// the returned reader reaches EOF.
func OpenZIPMember(vols []Volume, match func(nonDirIndex int, m Member) bool) (io.ReadCloser, Member, error) {
	_, totalSize, err := zipVolumeBounds(vols)
	if err != nil {
		return nil, Member{}, err
	}
	mr := NewMultiReader(vols)
	var head [8]byte
	if err := readAt(mr, head[:4], 0, totalSize); err != nil {
		return nil, Member{}, err
	}
	if Detect(head[:4]) != FormatZIP {
		return nil, Member{}, fmt.Errorf("archive: zip missing PK signature: %w", ErrNotArchive)
	}

	entries, err := ReadZIPDirectory(vols)
	if err != nil {
		return nil, Member{}, err
	}
	for curIdx, entry := range FileEntries(entries) {
		if match == nil || !match(curIdx, entry.Member) {
			continue
		}
		if entry.Encrypted {
			return nil, entry.Member, fmt.Errorf("archive: zip member %q: %w", entry.Name, ErrEncrypted)
		}
		if !ZIPMethodSupported(entry.MethodCode) {
			return nil, entry.Member, fmt.Errorf("archive: zip member %q method %s: %w", entry.Name, entry.Method, ErrUnsupported)
		}
		m, dataOff, err := ResolveZIPEntry(vols, entry)
		if err != nil {
			return nil, entry.Member, err
		}
		sec := io.NewSectionReader(mr, dataOff, entry.CompSize)
		rc, err := OpenZIPDataReader(sec, entry.Name, entry.MethodCode, entry.Size, entry.CRC32)
		if err != nil {
			return nil, m, err
		}
		return rc, m, nil
	}
	return nil, Member{}, fmt.Errorf("archive: zip member not found: %w", ErrCorrupt)
}

type zipVerifyReader struct {
	rc        io.ReadCloser
	crc       hash.Hash32
	remaining int64
	wantCRC   uint32
	wantSize  int64
	name      string
}

func (z *zipVerifyReader) Read(p []byte) (int, error) {
	if z.remaining < 0 {
		return 0, z.sizeOverrun()
	}
	// Read at most one byte beyond the declared length to detect excess
	// output without returning those bytes to the caller.
	if int64(len(p)) > z.remaining {
		p = p[:z.remaining+1]
	}
	n, err := z.rc.Read(p)
	if int64(n) > z.remaining {
		n = int(z.remaining)
		z.remaining = -1
		return n, z.sizeOverrun()
	}
	z.remaining -= int64(n)
	_, _ = z.crc.Write(p[:n])
	if err == io.EOF {
		if z.remaining != 0 {
			return n, fmt.Errorf("archive: zip member %q unpacked %d bytes, want %d: %w", z.name, z.wantSize-z.remaining, z.wantSize, ErrCorrupt)
		}
		if got := z.crc.Sum32(); got != z.wantCRC {
			return n, fmt.Errorf("archive: zip member %q crc32 %#08x, want %#08x: %w", z.name, got, z.wantCRC, ErrCorrupt)
		}
	}
	return n, err
}

func (z *zipVerifyReader) sizeOverrun() error {
	return fmt.Errorf("archive: zip member %q unpacked more than %d bytes: %w", z.name, z.wantSize, ErrCorrupt)
}

func (z *zipVerifyReader) Close() error {
	return z.rc.Close()
}

type zipDirectoryLocation struct {
	offset      int64
	size, count uint64
	valid       bool
}

func locateZIPDirectory(vols []Volume, starts []int64, mr *MultiReader, tail []byte, tailOff int64, eocdIdx int, totalSize int64) (zipDirectoryLocation, error) {
	eocd := tail[eocdIdx : eocdIdx+zipEOCDLen]
	cdEnd := tailOff + int64(eocdIdx)
	cdDisk := uint32(binary.LittleEndian.Uint16(eocd[6:8]))
	numRecords := uint64(binary.LittleEndian.Uint16(eocd[10:12]))
	cdSize := uint64(binary.LittleEndian.Uint32(eocd[12:16]))
	cdOffset := uint64(binary.LittleEndian.Uint32(eocd[16:20]))

	// Check for ZIP64 End of Central Directory Locator immediately preceding EOCD.
	if eocdIdx >= zip64LocLen && bytes.Equal(tail[eocdIdx-zip64LocLen:eocdIdx-zip64LocLen+4], sigZIP64Locator) {
		loc := tail[eocdIdx-zip64LocLen : eocdIdx]
		z64Disk := binary.LittleEndian.Uint32(loc[4:8])
		z64Off := binary.LittleEndian.Uint64(loc[8:16])
		var z64GlobalOff int64
		if int(z64Disk) < len(vols) && z64Off <= uint64(vols[z64Disk].Size) {
			z64GlobalOff = starts[z64Disk] + int64(z64Off)
		} else if z64Off <= uint64(totalSize) {
			z64GlobalOff = int64(z64Off)
		} else {
			return zipDirectoryLocation{}, fmt.Errorf("archive: zip64 EOCD offset out of range: %w", ErrCorrupt)
		}
		var z64 [zip64EOCDMinLen]byte
		locatorOff := cdEnd - zip64LocLen
		if locatorOff < z64GlobalOff || locatorOff-z64GlobalOff < zip64EOCDMinLen {
			return zipDirectoryLocation{}, fmt.Errorf("archive: zip64 end record outside directory bounds: %w", ErrCorrupt)
		}
		if err := readAt(mr, z64[:], z64GlobalOff, totalSize); err != nil {
			return zipDirectoryLocation{}, err
		}
		if !bytes.Equal(z64[:4], sigZIP64EOCD) || binary.LittleEndian.Uint64(z64[4:12]) != uint64(locatorOff-z64GlobalOff-12) {
			return zipDirectoryLocation{}, fmt.Errorf("archive: invalid zip64 end record: %w", ErrCorrupt)
		}
		cdEnd = z64GlobalOff
		cdDisk = binary.LittleEndian.Uint32(z64[20:24])
		numRecords = binary.LittleEndian.Uint64(z64[32:40])
		cdSize = binary.LittleEndian.Uint64(z64[40:48])
		cdOffset = binary.LittleEndian.Uint64(z64[48:56])
	}

	if cdSize <= uint64(cdEnd) {
		cdStart := cdEnd - int64(cdSize)
		// Standard split ZIP offsets are disk-relative. Raw splits use
		// global offsets, just like a single-volume archive.
		if cdOffset == uint64(cdStart) ||
			(len(vols) > 1 && uint64(cdDisk) < uint64(len(vols)) &&
				cdOffset <= uint64(vols[cdDisk].Size) && cdStart >= starts[cdDisk] &&
				cdOffset == uint64(cdStart-starts[cdDisk])) {
			return zipDirectoryLocation{offset: cdStart, size: cdSize, count: numRecords, valid: true}, nil
		}
	}
	return zipDirectoryLocation{}, fmt.Errorf("archive: zip central directory does not reach the end record: %w", ErrCorrupt)
}

func zipDisplayName(raw []byte, flags uint16, extra []byte) string {
	if flags&zipFlagUTF8 == 0 {
		for len(extra) >= 4 {
			size := int(binary.LittleEndian.Uint16(extra[2:4]))
			if size > len(extra)-4 {
				break
			}
			field := extra[4 : 4+size]
			if binary.LittleEndian.Uint16(extra[:2]) == 0x7075 && len(field) > 5 &&
				field[0] == 1 && binary.LittleEndian.Uint32(field[1:5]) == crc32.ChecksumIEEE(raw) &&
				utf8.Valid(field[5:]) {
				raw = field[5:]
				break
			}
			extra = extra[4+size:]
		}
	}
	return strings.ReplaceAll(string(raw), `\`, "/")
}

func parseZIP64Extra(extra []byte, uncomp, comp, localOff uint64, disk uint32) (uint64, uint64, uint64, uint32, error) {
	for len(extra) >= 4 {
		id := binary.LittleEndian.Uint16(extra[0:2])
		sz := int(binary.LittleEndian.Uint16(extra[2:4]))
		extra = extra[4:]
		if sz > len(extra) {
			return 0, 0, 0, 0, fmt.Errorf("archive: zip64 extra field truncated: %w", ErrCorrupt)
		}
		field := extra[:sz]
		extra = extra[sz:]
		if id != 0x0001 {
			continue
		}
		if uncomp == 0xffffffff {
			if len(field) < 8 {
				return 0, 0, 0, 0, fmt.Errorf("archive: zip64 unpacked size missing: %w", ErrCorrupt)
			}
			uncomp = binary.LittleEndian.Uint64(field[:8])
			field = field[8:]
		}
		if comp == 0xffffffff {
			if len(field) < 8 {
				return 0, 0, 0, 0, fmt.Errorf("archive: zip64 packed size missing: %w", ErrCorrupt)
			}
			comp = binary.LittleEndian.Uint64(field[:8])
			field = field[8:]
		}
		if localOff == 0xffffffff {
			if len(field) < 8 {
				return 0, 0, 0, 0, fmt.Errorf("archive: zip64 local header offset missing: %w", ErrCorrupt)
			}
			localOff = binary.LittleEndian.Uint64(field[:8])
			field = field[8:]
		}
		if disk == 0xffff {
			if len(field) < 4 {
				return 0, 0, 0, 0, fmt.Errorf("archive: zip64 disk number missing: %w", ErrCorrupt)
			}
			disk = binary.LittleEndian.Uint32(field[:4])
		}
		return uncomp, comp, localOff, disk, nil
	}
	return 0, 0, 0, 0, fmt.Errorf("archive: zip64 extra field (0x0001) not found: %w", ErrCorrupt)
}
