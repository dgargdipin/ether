package transcode

import (
	"bufio"
	"errors"
	"io"
	"os"
)

// The first mapped stream is video. Explicitly set its PID on the
// intermediate MPEG-TS output so the filter can leave other PIDs alone.
const archiveVideoPID = 256

// 126 is reserved in H.264. Temporarily using it for recovery points keeps
// every message the same size until the HLS muxer has chosen its cuts.
const archiveRecoveryPoint, archiveMaskedRecoveryPoint = 6, 126

// archiveSEIWriter masks recovery-point messages in the intermediate H.264
// stream. The second FFmpeg demux then detects IDRs without treating
// recovery-point I pictures as keyframes. Other SEI (including captions)
// and the TS packet layout, clocks and continuity counters are preserved.
type archiveSEIWriter struct {
	dst       io.Writer
	from, to  byte
	changed   bool
	buf       []byte
	scan      bool
	zeros     int
	nalHeader bool
	sei       archiveSEIState
	size      int
}

type archiveSEIState uint8

const (
	archiveOutsideSEI archiveSEIState = iota
	archiveSEIType
	archiveSEIExtendedType
	archiveSEISize
	archiveSEIPayload
)

func (w *archiveSEIWriter) Write(data []byte) (int, error) {
	buf := append(w.buf, data...)
	complete := len(buf) / archiveTSPacketSize * archiveTSPacketSize
	for at := 0; at < complete; at += archiveTSPacketSize {
		if err := w.filterPacket(buf[at : at+archiveTSPacketSize]); err != nil {
			return 0, err
		}
	}
	if complete > 0 {
		if n, err := w.dst.Write(buf[:complete]); err != nil {
			return 0, err
		} else if n != complete {
			return 0, io.ErrShortWrite
		}
	}
	tail := copy(buf, buf[complete:])
	w.buf = buf[:tail]
	return len(data), nil
}

func (w *archiveSEIWriter) filterPacket(packet []byte) error {
	if packet[0] != 0x47 {
		return errors.New("invalid archive TS sync byte")
	}
	if int(packet[1]&31)<<8|int(packet[2]) != archiveVideoPID || packet[3]&0x10 == 0 {
		return nil
	}
	at := 4
	if packet[3]&0x20 != 0 {
		at += 1 + int(packet[4])
	}
	if at >= len(packet) {
		return nil
	}
	payload := packet[at:]
	if packet[1]&0x40 != 0 {
		if len(payload) < 9 || payload[0] != 0 || payload[1] != 0 || payload[2] != 1 || 9+int(payload[8]) > len(payload) {
			return errors.New("invalid archive video PES header")
		}
		payload = payload[9+int(payload[8]):]
		w.scan, w.zeros, w.nalHeader, w.sei = true, 0, false, archiveOutsideSEI
	}
	for i := range payload {
		if !w.scan {
			break
		}
		w.filterByte(&payload[i])
	}
	return nil
}

func (w *archiveSEIWriter) filterByte(value *byte) {
	b := *value
	zeros := w.zeros
	if b == 0 {
		w.zeros++
	} else {
		w.zeros = 0
	}
	switch {
	case w.nalHeader:
		w.nalHeader = false
		switch nalType := b & 31; {
		case nalType == 6:
			w.sei = archiveSEIType
		case nalType >= 1 && nalType <= 5:
			w.scan = false // the leading NALs of this access unit are done
		}
		return
	case zeros >= 2 && b == 1:
		w.nalHeader, w.sei = true, archiveOutsideSEI
		return
	case zeros == 2 && b == 3:
		return // emulation-prevention byte isn't part of the SEI message
	}
	switch w.sei {
	case archiveSEIType:
		if b == w.from {
			*value = w.to
			w.changed = true
		}
		if b == 255 {
			w.sei = archiveSEIExtendedType
			return
		}
		w.sei, w.size = archiveSEISize, 0
	case archiveSEIExtendedType:
		if b != 255 {
			w.sei, w.size = archiveSEISize, 0
		}
	case archiveSEISize:
		w.size += int(b)
		if b != 255 {
			w.sei = archiveSEIPayload
			if w.size == 0 {
				w.sei = archiveSEIType
			}
		}
	case archiveSEIPayload:
		w.size--
		if w.size == 0 {
			w.sei = archiveSEIType
		}
	}
}

// Restore recovery-point SEI after the segment is finalized and before it is
// published. The writer changes header bytes only, so retained segments
// keep their original packet layout and all caption and recovery payloads.
func restoreArchiveSEI(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	filter := archiveSEIWriter{from: archiveMaskedRecoveryPoint, to: archiveRecoveryPoint}
	r := bufio.NewReaderSize(f, 32*1024)
	var packet [archiveTSPacketSize]byte
	for at := int64(0); ; at += archiveTSPacketSize {
		if _, err := io.ReadFull(r, packet[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		filter.changed = false
		if err := filter.filterPacket(packet[:]); err != nil {
			return err
		}
		if filter.changed {
			if _, err := f.WriteAt(packet[:], at); err != nil {
				return err
			}
		}
	}
}
