package transcode

import (
	"encoding/binary"
	"fmt"
)

// HEVCConfigInputQuery selects the playback loopback's repaired MP4 view.
const HEVCConfigInputQuery = "hevcConfig"

// CompleteHEVCMovieBox fills a missing hvcC from the selected video track's
// first sync sample. readSync receives the track payload and reads only the
// beginning of the indexed sample. A nil result means hvcC was already complete.
func CompleteHEVCMovieBox(movie []byte, readSync func(track []byte) ([]byte, error)) ([]byte, error) {
	top, err := readBoxes(movie, 0, len(movie))
	if err != nil || len(top) != 1 || top[0].typ != "moov" {
		return nil, fmt.Errorf("invalid MP4 movie box")
	}
	moov := top[0]
	if _, fragmented := child(movie, moov, "mvex"); fragmented {
		return nil, fmt.Errorf("cannot repair a fragmented MP4 movie box")
	}
	tracks, err := readBoxes(movie, moov.start+moov.hdr, moov.end)
	if err != nil {
		return nil, err
	}
	for _, track := range tracks {
		if track.typ != "trak" {
			continue
		}
		mdia, ok := child(movie, track, "mdia")
		if !ok {
			continue
		}
		handler, ok := child(movie, mdia, "hdlr")
		if !ok || len(handler.payload(movie)) < 12 || string(handler.payload(movie)[8:12]) != "vide" {
			continue
		}
		minf, _ := child(movie, mdia, "minf")
		stbl, _ := child(movie, minf, "stbl")
		stsd, ok := child(movie, stbl, "stsd")
		if !ok || len(stsd.payload(movie)) < 8 {
			break
		}
		entries, err := readBoxes(movie, stsd.start+stsd.hdr+8, stsd.end)
		if err != nil || len(entries) != 1 {
			break
		}
		entry := entries[0]
		if entry.typ != "hev1" && entry.typ != "hvc1" && entry.typ != "dvhe" && entry.typ != "dvh1" {
			break
		}
		boxes, err := readBoxes(movie, entry.start+entry.hdr+78, entry.end)
		if err != nil {
			return nil, err
		}
		for _, config := range boxes {
			if config.typ != "hvcC" {
				continue
			}
			record := config.payload(movie)
			if completeHEVCConfig(record) {
				return nil, nil
			}
			if len(record) < 23 || record[0] != 1 {
				break
			}
			sample, err := readSync(track.payload(movie))
			if err != nil {
				return nil, err
			}
			repaired, err := completeHEVCRecord(record, sample)
			if err != nil {
				return nil, err
			}
			delta := len(repaired) - len(record)
			endOfHeader := config.start + config.hdr
			out := make([]byte, 0, len(movie)+delta)
			out = append(out, movie[:endOfHeader]...)
			out = append(out, repaired...)
			out = append(out, movie[config.end:]...)
			for _, box := range []mp4Box{moov, track, mdia, minf, stbl, stsd, entry, config} {
				size := box.end - box.start + delta
				if box.hdr == 16 {
					binary.BigEndian.PutUint64(out[box.start+8:], uint64(size))
				} else {
					binary.BigEndian.PutUint32(out[box.start:], uint32(size))
				}
			}
			return out, nil
		}
		break
	}
	return nil, fmt.Errorf("MP4 video has no repairable HEVC configuration")
}

func completeHEVCRecord(record, sample []byte) ([]byte, error) {
	present, _, ok := hvcCSets(record)
	if !ok {
		return nil, fmt.Errorf("invalid HEVC decoder configuration")
	}
	width := int(record[21]&3) + 1
	var sets [3][][]byte
	for len(sample) >= width {
		var size uint32
		for _, b := range sample[:width] {
			size = size<<8 | uint32(b)
		}
		sample = sample[width:]
		if size < 2 || uint64(size) > uint64(len(sample)) {
			break // The bounded sample prefix can end inside a slice NAL.
		}
		kind := (sample[0] >> 1) & 63
		if kind >= 32 && kind <= 34 && size <= 65535 && !present[kind] {
			sets[kind-32] = append(sets[kind-32], sample[:size])
		}
		sample = sample[size:]
	}
	out := append([]byte(nil), record...)
	for i, units := range sets {
		kind := byte(i + 32)
		if present[kind] {
			continue
		}
		if len(units) == 0 || len(units) > 65535 || out[22] == 255 {
			return nil, fmt.Errorf("first MP4 sync sample did not supply HEVC parameter sets")
		}
		out[22]++
		out = append(out, kind)
		out = binary.BigEndian.AppendUint16(out, uint16(len(units)))
		for _, nal := range units {
			out = binary.BigEndian.AppendUint16(out, uint16(len(nal)))
			out = append(out, nal...)
		}
	}
	return out, nil
}
