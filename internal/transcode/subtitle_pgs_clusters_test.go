package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

func TestPGSClusterWindowReusesBlockHeaderReads(t *testing.T) {
	const pairs = 48
	video := ebmlEl(mkvSimpleBlock, 0, []byte{0x81, 0x00, 0x00, 0x80}, make([]byte, 64))
	audio := ebmlEl(mkvBlockGroup, 0, ebmlEl(mkvBlock, 0, []byte{0x82, 0x00, 0x00, 0x00}, make([]byte, 64)))
	// A wide size field leaves too few bytes in the first read for the
	// selected block's full track header. The fallback read must still work.
	packet := []byte{0x80, 0, 0}
	pgs := ebmlEl(mkvBlockGroup, 0, ebmlEl(mkvBlock, 8, []byte{0x83, 0xff, 0xfe, 0x00}, packet))
	cluster := ebmlEl(mkvCluster, 0, ebmlU(mkvTimestamp, 1000),
		bytes.Repeat(append(video, audio...), pairs), pgs)
	size := int64(len(cluster))
	src := &countedSubtitleReader{Reader: bytes.NewReader(cluster)}
	index := pgsIndex{track: 3, scale: uint64(time.Millisecond)}
	got, err := index.readClusterRun(context.Background(), src, size, 0, size, 0, 2*time.Second, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := binary.BigEndian.AppendUint32([]byte("PG"), 998*90)
	want = binary.BigEndian.AppendUint32(want, 0)
	want = append(want, packet...)
	if !bytes.Equal(got, want) {
		t.Fatalf("SUP packet = %x, want %x", got, want)
	}
	// One read for each video block and two for each audio group. The
	// cluster header, timestamp and selected PGS group take seven more.
	if calls := src.calls.Load(); calls > 3*pairs+7 {
		t.Fatalf("cluster used %d reads, want at most %d", calls, 3*pairs+7)
	}
}

func TestPGSClusterWindowRejectsTruncatedBlockHeader(t *testing.T) {
	// The rest of the cluster contains enough bytes to look like a header,
	// but the block itself ends before the required timestamp and flags.
	cluster := ebmlEl(mkvCluster, 0, ebmlU(mkvTimestamp, 1000),
		ebmlEl(mkvSimpleBlock, 0, []byte{0x81}), ebmlEl(mkvSimpleBlock, 0, []byte{0x82, 0x00, 0x00, 0x00}))
	size := int64(len(cluster))
	index := pgsIndex{track: 3, scale: uint64(time.Millisecond)}
	got, err := index.readClusterRun(context.Background(), bytes.NewReader(cluster), size, 0, size, 0, 2*time.Second, 0)
	if !errors.Is(err, errNoSubtitleIndex) || got != nil {
		t.Fatalf("truncated block returned %x, %v", got, err)
	}
}
