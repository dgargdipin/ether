package iso

import (
	"encoding/binary"
	"fmt"
)

// MPLSMark contains a raw mark, including link points. Type 1 is a chapter.
type MPLSMark struct {
	Type     uint8
	PlayItem uint16
	Time     uint32 // clip presentation timestamp in 45 kHz ticks
}

// MPLSIGStream identifies an in-mux (type 1) or subpath IG stream.
type MPLSIGStream struct {
	Type, SubPath, SubClip uint8
	PID                    uint16
	Language               string
}

type MPLSSubPath struct {
	Type  uint8
	Items []MPLSSubPlayItem
}

type MPLSSubPlayItem struct {
	SyncPlayItem uint16
	Clips        []string // primary clip followed by alternates
}

func playItemHasIG(item []byte) bool {
	stn, ok := playItemSTN(item)
	return ok && stn[5] != 0
}

func playItemSTN(item []byte) ([]byte, bool) {
	offset := 32
	if len(item) < offset {
		return nil, false
	}
	if item[10]&0x10 != 0 {
		if len(item) < 34 || item[32] == 0 {
			return nil, false
		}
		offset = 34 + 10*(int(item[32])-1)
	}
	stn, _, ok := mplsBlock(item[min(offset, len(item)):], 2)
	return stn, ok && len(stn) >= 14
}

func parseIGStreams(item []byte) ([]MPLSIGStream, error) {
	if len(item) == 20 {
		// Minimal PlayItems accepted by ParseMPLS have no stream table.
		return nil, nil
	}
	stn, ok := playItemSTN(item)
	if !ok {
		return nil, fmt.Errorf("invalid stream table")
	}
	beforeIG := int(stn[2]) + int(stn[3]) + int(stn[4]) + int(stn[8])
	igCount := int(stn[5])
	stn = stn[14:]
	var streams []MPLSIGStream
	for n := 0; n < beforeIG+igCount; n++ {
		entry, rest, ok := mplsBlock(stn, 1)
		attr, next, ok2 := mplsBlock(rest, 1)
		if !ok || !ok2 || len(entry) == 0 || len(attr) == 0 {
			return nil, fmt.Errorf("truncated stream entry")
		}
		stn = next
		if n < beforeIG {
			continue
		}
		stream := MPLSIGStream{Type: entry[0]}
		switch stream.Type {
		case 1:
			if len(entry) >= 3 {
				stream.PID = binary.BigEndian.Uint16(entry[1:3])
			}
		case 2:
			if len(entry) >= 5 {
				stream.SubPath, stream.SubClip = entry[1], entry[2]
				stream.PID = binary.BigEndian.Uint16(entry[3:5])
			}
		case 3, 4:
			if len(entry) >= 4 {
				stream.SubPath = entry[1]
				stream.PID = binary.BigEndian.Uint16(entry[2:4])
			}
		}
		if stream.PID == 0 {
			return nil, fmt.Errorf("invalid IG stream entry")
		}
		if len(attr) >= 4 && attr[0] == 0x91 {
			stream.Language = string(attr[1:4])
		}
		streams = append(streams, stream)
	}
	return streams, nil
}

func (p *MPLSPlayList) parseNavigation(data, subPaths []byte, count int) error {
	for range count {
		body, rest, ok := mplsBlock(subPaths, 4)
		if !ok || len(body) < 6 {
			return fmt.Errorf("mpls: truncated subpath")
		}
		subPaths = rest
		sub := MPLSSubPath{Type: body[1]}
		num := int(body[5])
		body = body[6:]
		for range num {
			item, rest, ok := mplsBlock(body, 2)
			if !ok || len(item) < 28 {
				return fmt.Errorf("mpls: truncated subpath PlayItem")
			}
			body = rest
			entry := MPLSSubPlayItem{SyncPlayItem: binary.BigEndian.Uint16(item[22:24]), Clips: []string{string(item[:5])}}
			if item[12]&1 != 0 {
				if len(item) < 29 || item[28] == 0 || len(item) < 29+10*(int(item[28])-1) {
					return fmt.Errorf("mpls: invalid subpath clip count")
				}
				for n := 29; n < 29+10*(int(item[28])-1); n += 10 {
					entry.Clips = append(entry.Clips, string(item[n:n+5]))
				}
			}
			sub.Items = append(sub.Items, entry)
		}
		p.SubPaths = append(p.SubPaths, sub)
	}

	offset := binary.BigEndian.Uint32(data[12:16])
	if offset == 0 {
		return nil
	}
	if offset < mplsHeaderSize || uint64(offset) >= uint64(len(data)) {
		return fmt.Errorf("mpls: invalid mark table offset")
	}
	marks, _, ok := mplsBlock(data[offset:], 4)
	if !ok || len(marks) < 2 {
		return fmt.Errorf("mpls: truncated mark table")
	}
	count = int(binary.BigEndian.Uint16(marks[:2]))
	marks = marks[2:]
	if count > len(marks)/14 {
		return fmt.Errorf("mpls: truncated mark entries")
	}
	p.Marks = make([]MPLSMark, count)
	for i := range p.Marks {
		p.Marks[i] = MPLSMark{
			Type: marks[1], PlayItem: binary.BigEndian.Uint16(marks[2:4]),
			Time: binary.BigEndian.Uint32(marks[4:8]),
		}
		marks = marks[14:]
	}
	return nil
}

func mplsBlock(data []byte, prefix int) (body, rest []byte, ok bool) {
	if len(data) < prefix {
		return nil, nil, false
	}
	var length uint64
	for _, b := range data[:prefix] {
		length = length<<8 | uint64(b)
	}
	if length > uint64(len(data)-prefix) {
		return nil, nil, false
	}
	end := prefix + int(length)
	return data[prefix:end], data[end:], true
}
