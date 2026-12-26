package transcode

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
)

// maxJoinedSegment bounds the audio media joinFragments holds in memory.
const maxJoinedSegment = 32 << 20

var errNotJoinable = errors.New("fmp4: fragments cannot be joined")

// fragSample is one sample of a fragment, with its duration and size made
// explicit.
type fragSample struct {
	dur, size uint32
}

// audioFragment is one parsed moof of a single audio track.
type audioFragment struct {
	seq, track uint32
	base       int64
	hasFlags   bool
	flags      uint32 // tfhd default_sample_flags, when hasFlags
	samples    []fragSample
	bytes      int64 // media bytes the samples cover
}

// joinFragments rewrites the fragments of an audio segment as one moof/mdat
// pair holding the same samples at the same times. Each sample's bytes are
// kept; a fragment's last sample lasts until the next fragment starts, which
// is how the muxer times samples inside one fragment.
//
// It returns errNotJoinable for any layout it does not fully understand, so
// the caller can write the fragments unchanged.
func joinFragments(chunks []fmp4Chunk, ti trackInit) ([]byte, []byte, error) {
	if ti.Handler != "soun" || ti.Timescale == 0 {
		return nil, nil, errNotJoinable
	}
	var total int64
	for _, c := range chunks {
		total += c.size
	}
	if total > maxJoinedSegment {
		return nil, nil, errNotJoinable
	}
	var joined audioFragment
	media := make([]byte, 0, total)
	var end int64 // decode time where the joined samples end
	// Priming clamped to zero (moofTiming) leaves the first fragment ending a
	// frame or two after the next one starts. Carry that instead of giving a
	// sample no duration.
	maxCarry := int64(ti.Timescale) / 10
	for _, c := range chunks {
		f, err := openMuxOutput(c.path)
		if err != nil {
			return nil, nil, err
		}
		media, end, err = joinChunk(f, c, ti, &joined, media, end, maxCarry)
		f.Close()
		if err != nil {
			return nil, nil, err
		}
	}
	if len(joined.samples) == 0 {
		return nil, nil, errNotJoinable
	}
	header := joined.moof()
	header = binary.BigEndian.AppendUint32(header, uint32(8+len(media)))
	header = append(header, "mdat"...)
	return header, media, nil
}

// joinChunk appends one chunk's fragments to joined and their bytes to media.
func joinChunk(f io.ReaderAt, c fmp4Chunk, ti trackInit, joined *audioFragment, media []byte, end, maxCarry int64) ([]byte, int64, error) {
	if len(c.parts) == 0 || len(c.parts)%2 != 0 {
		return nil, 0, errNotJoinable
	}
	for i := 0; i < len(c.parts); i += 2 {
		moof, mdat := c.parts[i], c.parts[i+1]
		if moof.off+moof.n != mdat.off {
			return nil, 0, errNotJoinable
		}
		reader := io.NewSectionReader(f, mdat.off, mdat.n)
		headerSize, err := readJoinMDATHeader(reader, mdat.n)
		if err != nil {
			return nil, 0, err
		}
		frag, err := parseAudioFragment(moof.data, ti.DefaultDuration, headerSize)
		if err != nil {
			return nil, 0, err
		}
		if frag.bytes != mdat.n-headerSize {
			return nil, 0, errNotJoinable
		}
		start := len(media)
		media = media[:start+int(frag.bytes)]
		if _, err := io.ReadFull(reader, media[start:]); err != nil {
			return nil, 0, err
		}
		if len(joined.samples) == 0 {
			*joined = frag
			end = frag.base
		} else {
			if frag.track != joined.track || frag.hasFlags != joined.hasFlags || frag.flags != joined.flags {
				return nil, 0, errNotJoinable
			}
			last := &joined.samples[len(joined.samples)-1]
			gap := frag.base - end
			switch dur := int64(last.dur) + gap; {
			case dur > math.MaxUint32 || gap < -maxCarry:
				return nil, 0, errNotJoinable
			case dur > 0:
				last.dur = uint32(dur)
				end += gap
			}
			joined.samples = append(joined.samples, frag.samples...)
		}
		for _, s := range frag.samples {
			end += int64(s.dur)
		}
	}
	return media, end, nil
}

// readJoinMDATHeader leaves r positioned at the start of the media payload.
func readJoinMDATHeader(r io.Reader, size int64) (int64, error) {
	var header [8]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, err
	}
	if string(header[4:]) != "mdat" {
		return 0, errNotJoinable
	}
	headerSize := int64(len(header))
	boxSize := int64(binary.BigEndian.Uint32(header[:4]))
	switch boxSize {
	case 0:
		boxSize = size
	case 1:
		if size < 2*headerSize {
			return 0, errNotJoinable
		}
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return 0, err
		}
		boxSize = int64(binary.BigEndian.Uint64(header[:]))
		headerSize += int64(len(header))
	}
	if boxSize != size || boxSize < headerSize {
		return 0, errNotJoinable
	}
	return headerSize, nil
}

// parseAudioFragment reads a moof holding one track fragment whose samples
// are all alike except for duration and size, as ffmpeg writes audio.
func parseAudioFragment(b []byte, trexDuration uint32, mdatHeader int64) (audioFragment, error) {
	var a audioFragment
	top, err := readBoxes(b, 0, len(b))
	if err != nil || len(top) != 1 || top[0].typ != "moof" {
		return a, errNotJoinable
	}
	kids, err := readBoxes(b, top[0].start+top[0].hdr, top[0].end)
	if err != nil || len(kids) != 2 || kids[0].typ != "mfhd" || kids[1].typ != "traf" {
		return a, errNotJoinable
	}
	mfhd := kids[0].payload(b)
	if len(mfhd) < 8 {
		return a, errNotJoinable
	}
	a.seq = binary.BigEndian.Uint32(mfhd[4:])
	boxes, err := readBoxes(b, kids[1].start+kids[1].hdr, kids[1].end)
	if err != nil || len(boxes) < 3 || boxes[0].typ != "tfhd" || boxes[1].typ != "tfdt" {
		return a, errNotJoinable
	}

	tfhd := boxReader{b: boxes[0].payload(b)}
	flags := tfhd.u32() & 0xffffff
	a.track = tfhd.u32()
	if flags&^uint32(0x02003a) != 0 {
		return a, errNotJoinable
	}
	if flags&0x02 != 0 && tfhd.u32() != 1 { // sample_description_index
		return a, errNotJoinable
	}
	defDur, defSize, hasSize := trexDuration, uint32(0), false
	if flags&0x08 != 0 {
		defDur = tfhd.u32()
	}
	if flags&0x10 != 0 {
		defSize, hasSize = tfhd.u32(), true
	}
	if flags&0x20 != 0 {
		a.flags, a.hasFlags = tfhd.u32(), true
	}

	tfdt := boxReader{b: boxes[1].payload(b)}
	switch tfdt.u32() >> 24 {
	case 0:
		a.base = int64(tfdt.u32())
	case 1:
		a.base = int64(tfdt.u32())<<32 | int64(tfdt.u32())
	default:
		return a, errNotJoinable
	}
	if tfhd.short || tfdt.short || a.base < 0 {
		return a, errNotJoinable
	}

	for i, x := range boxes[2:] {
		if x.typ != "trun" {
			return a, errNotJoinable
		}
		trun := boxReader{b: x.payload(b)}
		flags := trun.u32() & 0xffffff
		// Only data offset, durations and sizes: per-sample flags and
		// composition offsets do not occur in audio and have no place here.
		if flags&^uint32(0x301) != 0 || (flags&0x200 == 0 && !hasSize) ||
			(flags&0x100 == 0 && defDur == 0) || (i == 0 && flags&0x01 == 0) {
			return a, errNotJoinable
		}
		n := trun.u32()
		if flags&0x01 != 0 {
			offset := int64(int32(trun.u32()))
			if offset != int64(len(b))+mdatHeader+a.bytes {
				return a, errNotJoinable
			}
		}
		for ; n > 0 && !trun.short; n-- {
			s := fragSample{dur: defDur, size: defSize}
			if flags&0x100 != 0 {
				s.dur = trun.u32()
			}
			if flags&0x200 != 0 {
				s.size = trun.u32()
			}
			if a.bytes += int64(s.size); a.bytes > maxJoinedSegment {
				return a, errNotJoinable // also bounds n when both fields are defaults
			}
			if flags&0x300 == 0 && s.size == 0 {
				return a, errNotJoinable
			}
			a.samples = append(a.samples, s)
		}
		if trun.short {
			return a, errNotJoinable
		}
	}
	if len(a.samples) == 0 {
		return a, errNotJoinable
	}
	return a, nil
}

// moof writes the fragment header for media that follows in one mdat with an
// eight-byte header.
func (a audioFragment) moof() []byte {
	const mfhdSize, tfdtSize = 16, 20
	tfhdSize, tfhdFlags := 16, uint32(0x020000) // default-base-is-moof
	if a.hasFlags {
		tfhdSize, tfhdFlags = 20, tfhdFlags|0x20
	}
	trunSize := 20 + 8*len(a.samples)
	trafSize := 8 + tfhdSize + tfdtSize + trunSize
	size := 8 + mfhdSize + trafSize

	be := binary.BigEndian
	b := make([]byte, 0, size+8)
	box := func(n int, typ string) {
		b = append(be.AppendUint32(b, uint32(n)), typ...)
	}
	box(size, "moof")
	box(mfhdSize, "mfhd")
	b = be.AppendUint32(b, 0)
	b = be.AppendUint32(b, a.seq)
	box(trafSize, "traf")
	box(tfhdSize, "tfhd")
	b = be.AppendUint32(b, tfhdFlags)
	b = be.AppendUint32(b, a.track)
	if a.hasFlags {
		b = be.AppendUint32(b, a.flags)
	}
	box(tfdtSize, "tfdt")
	b = be.AppendUint32(b, 1<<24)
	b = be.AppendUint64(b, uint64(a.base))
	box(trunSize, "trun")
	b = be.AppendUint32(b, 0x301)
	b = be.AppendUint32(b, uint32(len(a.samples)))
	b = be.AppendUint32(b, uint32(size+8))
	for _, s := range a.samples {
		b = be.AppendUint32(b, s.dur)
		b = be.AppendUint32(b, s.size)
	}
	return b
}

// boxReader reads big-endian fields, remembering when a box ends early.
type boxReader struct {
	b     []byte
	short bool
}

func (r *boxReader) u32() uint32 {
	if len(r.b) < 4 {
		r.short = true
		return 0
	}
	v := binary.BigEndian.Uint32(r.b)
	r.b = r.b[4:]
	return v
}
