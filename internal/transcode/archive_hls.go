package transcode

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

func (s *Session) archivePlaylistLocked() []byte {
	var b bytes.Buffer
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", int(s.liveTarget/time.Second))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n")
	var start time.Duration
	for n, end := range s.archiveEnds {
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", (end - start).Seconds(), s.segName(n))
		start = end
	}
	if s.archiveEOF {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.Bytes()
}

const archiveTSPacketSize = 188

// trimArchiveAudio removes complete leading audio PES packets from FFmpeg's
// first finalized segment. Stream copy already skips video before the first
// keyframe. Its audio stream can start earlier, so compare the muxed PTS in
// the same clock after seeking, rebasing and TS mux delay have been applied.
func trimArchiveAudio(path string) (result error) {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var packet [archiveTSPacketSize]byte
	var videoPTS int64
	for {
		if _, err := io.ReadFull(r, packet[:]); err != nil {
			return fmt.Errorf("first video PTS: %w", err)
		}
		stream, pts, ok := archiveTSPES(packet[:])
		if ok && stream >= 0xe0 && stream <= 0xef {
			videoPTS = pts
			break
		}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	r.Reset(f)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".archive-opening-*.ts")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	w := bufio.NewWriter(tmp)
	err = copyArchiveOpening(w, r, videoPTS)
	if err == nil {
		err = w.Flush()
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// FFmpeg maps at most one audio stream in this rendition. Once an audio PES
// reaches the first picture's PTS, the rest of the file can be copied as-is.
// Keep the original PAT, PMT, video, PCR and retained audio continuity counter.
func copyArchiveOpening(w io.Writer, r *bufio.Reader, videoPTS int64) error {
	var packet [archiveTSPacketSize]byte
	dropPID := -1
	for {
		if _, err := io.ReadFull(r, packet[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if packet[0] != 0x47 {
			return errors.New("invalid TS sync byte")
		}
		pid := int(packet[1]&31)<<8 | int(packet[2])
		if stream, pts, ok := archiveTSPES(packet[:]); ok &&
			(stream >= 0xc0 && stream <= 0xdf || stream == 0xbd) {
			// Signed distance in the wrapping 33-bit MPEG clock.
			const wrap = int64(1) << 33
			if (pts-videoPTS+wrap/2)&(wrap-1) >= wrap/2 {
				if _, err := w.Write(packet[:]); err != nil {
					return err
				}
				_, err := io.Copy(w, r)
				return err
			}
			dropPID = pid
		}
		if pid != dropPID {
			if _, err := w.Write(packet[:]); err != nil {
				return err
			}
		}
	}
}

func archiveTSPES(packet []byte) (byte, int64, bool) {
	if packet[0] != 0x47 || packet[1]&0x40 == 0 || packet[3]&0x10 == 0 {
		return 0, 0, false
	}
	at := 4
	if packet[3]&0x20 != 0 {
		at += 1 + int(packet[4])
	}
	if at+14 > len(packet) {
		return 0, 0, false
	}
	p := packet[at:]
	if p[0] != 0 || p[1] != 0 || p[2] != 1 || p[7]&0x80 == 0 || p[8] < 5 {
		return 0, 0, false
	}
	pts := int64(p[9]>>1&7)<<30 | int64(p[10])<<22 | int64(p[11]>>1)<<15 |
		int64(p[12])<<7 | int64(p[13]>>1)
	return p[3], pts, true
}
