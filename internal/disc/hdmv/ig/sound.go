package ig

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// Sound is one button sound from sound.bdmv (BCLK): LPCM samples, big-endian
// on disc. Samples are interleaved signed 16-bit (or 8-bit if coded so).
type Sound struct {
	SampleRate    int
	Channels      int
	BitsPerSample int
	Samples       []int16 // interleaved; 8-bit sources widened to 16-bit
}

type SoundData struct {
	Sounds []*Sound
}

// ParseSoundBDMV parses BDMV/AUXDATA/sound.bdmv.
func ParseSoundBDMV(data []byte) (*SoundData, error) {
	if len(data) < 48 || string(data[0:4]) != "BCLK" {
		return nil, fmt.Errorf("ig: sound.bdmv: missing BCLK signature")
	}
	// BDMV header: type(4) version(4) data_start(4) extension_start(4) reserved(24) => 40
	dataStart := int(binary.BigEndian.Uint32(data[8:12]))
	r := newBitReader(data[40:])
	_ = r.bits(32) // length of sound data block
	r.skip(8)      // reserved
	numSounds := int(r.u8())
	if r.err != nil {
		return nil, r.err
	}
	if numSounds < 1 || numSounds > 128 {
		return nil, fmt.Errorf("ig: sound.bdmv: bad sound count %d", numSounds)
	}
	type idx struct {
		s        *Sound
		offset   int
		numBytes int
	}
	var indexes []idx
	for i := 0; i < numSounds; i++ {
		s := &Sound{}
		switch ch := r.bits(4); ch {
		case 1:
			s.Channels = 1
		case 3:
			s.Channels = 2
		default:
			s.Channels = 1
		}
		switch sr := r.bits(4); sr {
		case 1:
			s.SampleRate = 48000
		default:
			s.SampleRate = 48000
		}
		switch bps := r.bits(2); bps {
		case 1:
			s.BitsPerSample = 16
		case 2:
			s.BitsPerSample = 24
		case 3:
			s.BitsPerSample = 8
		default:
			s.BitsPerSample = 16
		}
		r.skip(6)
		off := int(r.bits(32))
		numBytes := int(r.bits(32)) // sound_data_size in bytes
		if r.err != nil {
			return nil, r.err
		}
		indexes = append(indexes, idx{s, off, numBytes})
	}
	out := &SoundData{}
	for i, ix := range indexes {
		start := dataStart + ix.offset
		if start < 0 || start+ix.numBytes > len(data) {
			return nil, fmt.Errorf("ig: sound.bdmv: sound %d at %d+%d outside %d-byte file", i, start, ix.numBytes, len(data))
		}
		raw := data[start : start+ix.numBytes]
		switch ix.s.BitsPerSample {
		case 16:
			n := len(raw) / 2
			ix.s.Samples = make([]int16, n)
			for j := 0; j < n; j++ {
				ix.s.Samples[j] = int16(binary.BigEndian.Uint16(raw[j*2:]))
			}
		case 8:
			ix.s.Samples = make([]int16, len(raw))
			for j, b := range raw {
				ix.s.Samples[j] = int16(int(b)-128) << 8
			}
			ix.s.BitsPerSample = 16
		case 24:
			n := len(raw) / 3
			ix.s.Samples = make([]int16, n)
			for j := 0; j < n; j++ {
				v := int32(raw[j*3])<<16 | int32(raw[j*3+1])<<8 | int32(raw[j*3+2])
				if v&0x800000 != 0 {
					v |= ^int32(0xFFFFFF)
				}
				ix.s.Samples[j] = int16(v >> 8)
			}
			ix.s.BitsPerSample = 16
		}
		out.Sounds = append(out.Sounds, ix.s)
	}
	return out, nil
}

// WAV encodes one sound as a WAV file (PCM16 little-endian). Index out of
// range returns nil.
func (d *SoundData) WAV(id int) []byte {
	if d == nil || id < 0 || id >= len(d.Sounds) {
		return nil
	}
	s := d.Sounds[id]
	var buf bytes.Buffer
	dataBytes := len(s.Samples) * 2
	ch := max(s.Channels, 1)
	sr := s.SampleRate
	if sr == 0 {
		sr = 48000
	}
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataBytes))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(&buf, binary.LittleEndian, uint16(ch))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sr))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sr*ch*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(ch*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataBytes))
	tmp := make([]byte, 2)
	for _, v := range s.Samples {
		binary.LittleEndian.PutUint16(tmp, uint16(v))
		buf.Write(tmp)
	}
	return buf.Bytes()
}

// WriteWAV writes sound id as WAV to w.
func (d *SoundData) WriteWAV(w io.Writer, id int) error {
	b := d.WAV(id)
	if b == nil {
		return fmt.Errorf("ig: no sound %d", id)
	}
	_, err := w.Write(b)
	return err
}
