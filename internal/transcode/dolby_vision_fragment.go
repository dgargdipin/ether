package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
)

// FFmpeg's HLS muxer writes a moof followed by its mdat, with trun data
// offsets relative to moof. Leave the original decode and composition times,
// flags, and audio intact. Only video sample sizes and data offsets change.
type dvFragment struct {
	moof, mdat mp4Box
	tracks     []dvTraf
	runs       []*dvTrun // mdat order
}

type dvTraf struct {
	box  mp4Box
	runs []*dvTrun // trun box order
}

type dvTrun struct {
	box                     mp4Box
	start, end              int
	fields, sizesAt, stride int
	samples                 []dvSample // video only
	newOffset               int
}

type dvSample struct {
	size  int
	units [][]byte // nil for the original RPU, to be filled in after conversion
}

var errFMP4FragmentLayout = errors.New("unsupported fMP4 fragment layout")

func parseDVFragment(data []byte, moof, mdat mp4Box, init dv81Init, input *bytes.Buffer) (dvFragment, int, error) {
	f, err := parseFMP4FragmentLayout(data, moof, mdat, init.track)
	if err != nil {
		return f, 0, err
	}
	count := 0
	for _, r := range f.runs {
		at := r.start
		for i, sample := range r.samples {
			parsed, err := extractDVSample(data[at:at+sample.size], init.nalLength, input)
			if err != nil {
				return f, 0, err
			}
			r.samples[i] = parsed
			at += sample.size
			count++
		}
	}
	return f, count, nil
}

func parseFMP4FragmentLayout(data []byte, moof, mdat mp4Box, videoTrack uint32) (dvFragment, error) {
	f := dvFragment{moof: moof, mdat: mdat}
	children, err := readBoxes(data, moof.start+moof.hdr, moof.end)
	if err != nil {
		return f, err
	}
	for _, box := range children {
		if box.typ != "traf" {
			continue
		}
		traf := dvTraf{box: box}
		tfhd, ok := child(data, box, "tfhd")
		if !ok {
			return f, errFMP4FragmentLayout
		}
		header := tfhd.payload(data)
		if len(header) < 8 || binary.BigEndian.Uint32(header)&1 != 0 {
			return f, errFMP4FragmentLayout // no absolute base_data_offset
		}
		flags := binary.BigEndian.Uint32(header)
		video := binary.BigEndian.Uint32(header[4:]) == videoTrack
		var defaultSize uint32
		if flags&0x10 != 0 {
			at := 8
			if flags&2 != 0 {
				at += 4
			}
			if flags&8 != 0 {
				at += 4
			}
			if len(header) < at+4 {
				return f, errShortBox
			}
			defaultSize = binary.BigEndian.Uint32(header[at:])
		}
		kids, err := readBoxes(data, box.start+box.hdr, box.end)
		if err != nil {
			return f, err
		}
		for _, trun := range kids {
			switch trun.typ {
			case "trun":
				r, err := parseDVTrun(data, moof, mdat, trun, video, defaultSize)
				if err != nil {
					return f, err
				}
				traf.runs = append(traf.runs, r)
				f.runs = append(f.runs, r)
			case "saio", "saiz", "senc":
				return f, errFMP4FragmentLayout // encrypted samples or auxiliary offsets
			}
		}
		f.tracks = append(f.tracks, traf)
	}
	sort.SliceStable(f.runs, func(i, j int) bool { return f.runs[i].start < f.runs[j].start })
	end := mdat.start + mdat.hdr
	for _, r := range f.runs {
		if r.start < end {
			return f, errFMP4FragmentLayout
		}
		end = r.end
	}
	return f, nil
}

func parseDVTrun(data []byte, moof, mdat, box mp4Box, video bool, defaultSize uint32) (*dvTrun, error) {
	p := box.payload(data)
	if len(p) < 12 || p[3]&1 == 0 {
		return nil, errFMP4FragmentLayout
	}
	start := moof.start + int(int32(binary.BigEndian.Uint32(p[8:])))
	n := int(binary.BigEndian.Uint32(p[4:]))
	flags := binary.BigEndian.Uint32(p)
	fields, stride := 12, 0
	if flags&4 != 0 {
		fields += 4
	}
	for _, mask := range []uint32{0x100, 0x200, 0x400, 0x800} {
		if flags&mask != 0 {
			stride += 4
		}
	}
	if start < mdat.start+mdat.hdr || start > mdat.end || n > min(1<<20, mdat.end-start) || fields+n*stride != len(p) {
		return nil, errFMP4FragmentLayout
	}
	sizeAt := fields
	if flags&0x100 != 0 {
		sizeAt += 4
	}
	r := &dvTrun{box: box, start: start, end: start, fields: fields, sizesAt: sizeAt, stride: stride}
	for i := 0; i < n; i++ {
		size := int(defaultSize)
		if flags&0x200 != 0 {
			size = int(binary.BigEndian.Uint32(p[sizeAt+i*stride:]))
		}
		if size < 1 || size > mdat.end-r.end {
			return nil, errFMP4FragmentLayout
		}
		if video {
			r.samples = append(r.samples, dvSample{size: size})
		}
		r.end += size
	}
	return r, nil
}

func extractDVSample(data []byte, nalLength int, input *bytes.Buffer) (dvSample, error) {
	sample := dvSample{size: len(data)}
	rpu := false
	for len(data) >= nalLength {
		var size int
		for _, b := range data[:nalLength] {
			size = size<<8 | int(b)
		}
		if size < 2 || size > len(data)-nalLength {
			return sample, errFMP4FragmentLayout
		}
		nal := data[nalLength : nalLength+size]
		switch nal[0] >> 1 & 63 {
		case 62:
			if rpu || input.Len()+size+4 > maxDVSegment {
				return sample, errors.New("invalid Dolby Vision RPU count or size")
			}
			rpu = true
			input.Write(rpuStart)
			input.Write(nal[2:])
			sample.units = append(sample.units, nil)
		case 63: // encapsulated enhancement-layer NAL
		default:
			sample.units = append(sample.units, nal)
		}
		data = data[nalLength+size:]
	}
	if len(data) != 0 || !rpu {
		return sample, errors.New("Dolby Vision video sample has no complete RPU")
	}
	return sample, nil
}

func writeDVSample(out *bytes.Buffer, sample *dvSample, n int, rpu []byte) error {
	var length [4]byte
	start := out.Len()
	for _, unit := range sample.units {
		if unit == nil {
			unit = rpu
		}
		binary.BigEndian.PutUint32(length[:], uint32(len(unit)))
		if uint64(len(unit)) >= uint64(1)<<(n*8) {
			return errFMP4FragmentLayout
		}
		out.Write(length[4-n:])
		out.Write(unit)
	}
	sample.size = out.Len() - start
	return nil
}

func rewriteDVFragment(out io.Writer, data []byte, f dvFragment, n int, rpus [][]byte) ([][]byte, error) {
	var payload bytes.Buffer
	at := f.mdat.start + f.mdat.hdr
	for _, r := range f.runs {
		payload.Write(data[at:r.start])
		r.newOffset = payload.Len()
		if len(r.samples) == 0 {
			payload.Write(data[r.start:r.end])
		} else {
			for i := range r.samples {
				if err := writeDVSample(&payload, &r.samples[i], n, rpus[0]); err != nil {
					return nil, err
				}
				rpus = rpus[1:]
			}
		}
		at = r.end
	}
	payload.Write(data[at:f.mdat.end])

	// Make sample sizes explicit even when FFmpeg used tfhd's default size
	// for every sample. The extra trun fields also shift the start of mdat.
	moofSize := f.moof.end - f.moof.start
	for _, r := range f.runs {
		if r.box.payload(data)[2]&2 == 0 {
			moofSize += 4 * len(r.samples)
		}
	}
	var moof bytes.Buffer
	at = f.moof.start + f.moof.hdr
	for _, t := range f.tracks {
		moof.Write(data[at:t.box.start])
		var traf bytes.Buffer
		at = t.box.start + t.box.hdr
		for _, r := range t.runs {
			traf.Write(data[at:r.box.start])
			p := r.box.payload(data)
			var trun bytes.Buffer
			trun.Write(p[:12])
			if len(r.samples) == 0 {
				trun.Write(p[12:])
			} else {
				hadSizes := p[2]&2 != 0
				trun.Write(p[12:r.fields])
				for i, sample := range r.samples {
					row := r.fields + i*r.stride
					pos := r.sizesAt + i*r.stride
					trun.Write(p[row:pos])
					var size [4]byte
					binary.BigEndian.PutUint32(size[:], uint32(sample.size))
					trun.Write(size[:])
					if hadSizes {
						pos += 4
					}
					trun.Write(p[pos : row+r.stride])
				}
				trun.Bytes()[2] |= 2
			}
			binary.BigEndian.PutUint32(trun.Bytes()[8:], uint32(moofSize+8+r.newOffset))
			traf.Write(makeMP4Box("trun", trun.Bytes()))
			at = r.box.end
		}
		traf.Write(data[at:t.box.end])
		moof.Write(makeMP4Box("traf", traf.Bytes()))
		at = t.box.end
	}
	moof.Write(data[at:f.moof.end])
	if moof.Len()+8 != moofSize {
		return nil, errFMP4FragmentLayout
	}
	if _, err := out.Write(makeMP4Box("moof", moof.Bytes())); err != nil {
		return nil, err
	}
	var header [8]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(header)+payload.Len()))
	copy(header[4:], "mdat")
	if _, err := out.Write(header[:]); err != nil {
		return nil, err
	}
	_, err := payload.WriteTo(out)
	return rpus, err
}

func convertDV81Segment(ctx context.Context, runner Runner, tool, path string, init dv81Init) error {
	stat, err := os.Stat(path)
	if err != nil {
		return err
	}
	if stat.Size() > maxDVSegment {
		return errors.New("Dolby Vision segment is too large")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	boxes, err := readBoxes(data, 0, len(data))
	if err != nil {
		return err
	}
	var input bytes.Buffer
	var fragments []dvFragment
	count := 0
	for i := 0; i < len(boxes); i++ {
		switch boxes[i].typ {
		case "styp", "sidx":
		case "moof":
			if i+1 == len(boxes) || boxes[i+1].typ != "mdat" {
				return errFMP4FragmentLayout
			}
			f, n, err := parseDVFragment(data, boxes[i], boxes[i+1], init, &input)
			if err != nil {
				return err
			}
			fragments = append(fragments, f)
			count += n
			i++
		default:
			return fmt.Errorf("%w: %s", errFMP4FragmentLayout, boxes[i].typ)
		}
	}
	if len(fragments) == 0 {
		return errFMP4FragmentLayout
	}
	if count == 0 {
		return nil // audio-only lead-in or tail
	}
	rpus, err := convertRPUs(ctx, runner, tool, filepath.Dir(path), input.Bytes(), count)
	if err != nil {
		return err
	}
	return replaceDVFile(path, func(out io.Writer) error {
		for _, box := range boxes {
			if box.typ == "styp" {
				if _, err := out.Write(data[box.start:box.end]); err != nil {
					return err
				}
				break
			}
		}
		for _, f := range fragments {
			// HLS addresses complete files. The original sidx's byte ranges
			// would point at the old sample data, so omit that optional index.
			var err error
			rpus, err = rewriteDVFragment(out, data, f, init.nalLength, rpus)
			if err != nil {
				return err
			}
		}
		return nil
	})
}
