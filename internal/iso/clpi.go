package iso

import (
	"encoding/binary"
	"path"
	"strings"
)

const MaxCLPIBytes = 2 << 20

// ClipInfoPaths returns the primary and backup metadata for a stream.
func ClipInfoPaths(stream string) [2]string {
	name := strings.TrimSuffix(path.Base(stream), path.Ext(stream)) + ".CLPI"
	return [2]string{"BDMV/CLIPINF/" + name, "BDMV/BACKUP/CLIPINF/" + name}
}

// BluRayByteRanges returns a range reader's bounds using CLPI's clock
// sequences and CPI entry points. The index numbers 192-byte source packets.
// Missing metadata keeps the full clip available. An SSIF interleaves two
// streams and its physical packet numbers differ from the base-view index.
func BluRayByteRanges(load func(string) []byte) func(BluRayInterval, int64) (int64, int64) {
	cache := make(map[string][]byte)
	budget := 32 << 20
	return func(item BluRayInterval, size int64) (int64, int64) {
		if !strings.HasSuffix(item.Path, ".M2TS") || size <= 0 || size%192 != 0 {
			return 0, size
		}
		for _, name := range ClipInfoPaths(item.Path) {
			data, found := cache[name]
			if !found && budget >= MaxCLPIBytes {
				data = load(name)
				if len(data) > MaxCLPIBytes {
					data = nil
				}
				budget -= len(data)
				cache[name] = data
			}
			if lo, hi, ok := clipPacketRange(data, item, size/192); ok {
				return lo * 192, (hi - lo) * 192
			}
		}
		return 0, size
	}
}

var be = binary.BigEndian

func clpiSection(data []byte, headerOffset int) []byte {
	off := int(be.Uint32(data[headerOffset:]))
	if off < 20 || off > len(data)-4 {
		return nil
	}
	n := int(be.Uint32(data[off:]))
	if n > len(data)-off-4 {
		return nil
	}
	return data[off+4 : off+4+n]
}

func clipPacketRange(data []byte, item BluRayInterval, packets int64) (int64, int64, bool) {
	if len(data) < 20 || string(data[:4]) != "HDMV" {
		return 0, 0, false
	}
	start, end, first, last, ok := clipClock(clpiSection(data, 8), item.STCID, packets)
	if !ok || start >= end || first >= last || item.OutTime <= start || item.InTime >= end {
		return 0, 0, false
	}
	if item.InTime <= start && item.OutTime >= end {
		return first, last, true
	}
	lo, hi := first, last
	cpi := clpiSection(data, 16)
	if len(cpi) < 16 || cpi[3] == 0 {
		return 0, 0, false
	}
	// The first CPI map is the primary stream's entry point index.
	fields := be.Uint32(cpi[6:10])
	nCoarse := int((fields >> 2) & 0xffff)
	nFine := int(fields&3)<<16 | int(be.Uint16(cpi[10:12]))
	mapOffset := int(be.Uint32(cpi[12:16])) + 2
	if mapOffset < 4+12*int(cpi[3]) || mapOffset > len(cpi)-4 {
		return 0, 0, false
	}
	entries := cpi[mapOffset:]
	fineOffset := int(be.Uint32(entries))
	if nCoarse == 0 || nFine == 0 || fineOffset < 4+8*nCoarse || fineOffset > len(entries) || nFine > (len(entries)-fineOffset)/4 {
		return 0, 0, false
	}
	fine := entries[fineOffset:]
	found := false
	for i := 0; i < nCoarse; i++ {
		c := entries[4+i*8:]
		packed := be.Uint32(c)
		from, to := int(packed>>14), nFine
		if i+1 < nCoarse {
			to = int(be.Uint32(c[8:]) >> 14)
		}
		if from >= to || to > nFine {
			return 0, 0, false
		}
		basePTS := uint64(packed&0x3ffe) << 18
		baseSPN := int64(be.Uint32(c[4:]) &^ 0x1ffff)
		for j := from; j < to; j++ {
			f := be.Uint32(fine[j*4:])
			spn := baseSPN + int64(f&0x1ffff)
			if spn < first || spn >= last {
				continue
			}
			found = true
			pts := basePTS + uint64((f>>17)&0x7ff)<<8
			// Entry times omit the low 8 bits of the 45 kHz timestamp.
			if item.InTime > start && pts <= uint64(item.InTime) {
				lo = max(lo, spn)
			}
			if item.OutTime < end && pts >= uint64(item.OutTime&^255) {
				hi = min(hi, spn)
			}
		}
	}
	return lo, hi, found && lo < hi
}

// clipClock isolates the STC sequence referenced by the MPLS PlayItem.
func clipClock(seq []byte, stc uint8, packets int64) (start, end uint32, first, last int64, found bool) {
	if len(seq) < 2 {
		return
	}
	n := int(seq[1])
	seq = seq[2:]
	last = packets
	for range n {
		if len(seq) < 6 {
			return 0, 0, 0, 0, false
		}
		count, base := int(seq[4]), int(seq[5])
		seq = seq[6:]
		if len(seq) < 14*count {
			return 0, 0, 0, 0, false
		}
		for i := range count {
			spn := int64(be.Uint32(seq[2:]))
			if found {
				last = min(last, spn)
				return
			}
			if base+i == int(stc) {
				first, found = spn, true
				start, end = be.Uint32(seq[6:]), be.Uint32(seq[10:])
			}
			seq = seq[14:]
		}
	}
	return
}

// SliceBluRayFile maps a logical clip range onto the image or folder extents.
func SliceBluRayFile(file File, off, size int64) File {
	if off == 0 && size == file.Size {
		return file
	}
	out := File{Path: file.Path, Size: size}
	left := size
	for _, extent := range file.Extents {
		if off >= extent.Length {
			off -= extent.Length
			continue
		}
		n := min(left, extent.Length-off)
		out.Extents = append(out.Extents, Extent{Offset: extent.Offset + off, Length: n})
		left -= n
		if left == 0 {
			break
		}
		off = 0
	}
	return out
}
