package bdj

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	startCommand byte = iota + 1
	keyCommand
	pointerCommand
	stopCommand
	pingCommand
	blockReply
	clockCommand
	rateCommand
	touchEnableCommand
)

const (
	readyFrame byte = iota + 0x81
	pongFrame
	navigationFrame
	overlayFrame
	errorFrame
	blockFrame
	statsFrame
)

const (
	touchFrame      = 0x8c
	maxTouchTargets = 16
	maxTouchPayload = 1 + maxTouchTargets*8
	maxWidth        = 1920
	maxHeight       = 1080
	sectorSize      = 2048
	maxBlocks       = 256
	maxFrameSize    = 1 + 18 + 4*maxWidth*maxHeight
)

var le = binary.LittleEndian

func readFrame(r io.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := le.Uint32(h[:4])
	if n == 0 || n > maxFrameSize {
		return 0, nil, fmt.Errorf("invalid BD-J frame size %d", n)
	}
	limit := uint32(40)
	switch h[4] {
	case touchFrame:
		limit = maxTouchPayload
	case errorFrame, vfsOpenFrame, vfsDirFrame:
		limit = maxVFSPath
	}
	if h[4] != overlayFrame && n-1 > limit {
		return 0, nil, errors.New("oversized BD-J control frame")
	}
	data := make([]byte, n-1)
	if _, err := io.ReadFull(r, data); err != nil {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return h[4], data, nil
}

func writeFrame(w io.Writer, kind byte, data []byte) error {
	var h [5]byte
	le.PutUint32(h[:4], uint32(1+len(data)))
	h[4] = kind
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	if len(data) != 0 {
		_, err := w.Write(data)
		return err
	}
	return nil
}

func readBlocks(r io.ReaderAt, size int64, req []byte) ([]byte, error) {
	if r == nil || len(req) != 8 {
		return nil, errors.New("invalid BD-J block request")
	}
	lba, blocks := int64(le.Uint32(req)), int64(le.Uint32(req[4:]))
	if blocks < 1 || blocks > maxBlocks {
		return nil, errors.New("invalid BD-J block count")
	}
	offset, length := lba*sectorSize, blocks*sectorSize
	if offset > size || length > size-offset {
		return nil, nil
	}
	data := make([]byte, length)
	n, err := r.ReadAt(data, offset)
	if int64(n) != length || (err != nil && !errors.Is(err, io.EOF)) {
		return nil, nil // libudfread may probe locations beyond the image
	}
	return data, nil
}
