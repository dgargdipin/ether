package usenet

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func tcpPeerClosed(fd uintptr) bool {
	const (
		sioTCPInfo   = windows.IOC_INOUT | windows.IOC_VENDOR | 39
		tcpClosed    = 0
		tcpCloseWait = 7
	)
	var version, size uint32
	// TCP_INFO_v0 starts with a 32-bit TCPSTATE enum. Use an aligned
	// buffer large enough for the full structure.
	var info [16]uint64
	err := windows.WSAIoctl(windows.Handle(fd), sioTCPInfo,
		(*byte)(unsafe.Pointer(&version)), uint32(unsafe.Sizeof(version)),
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), &size, nil, 0)
	if err != nil || size < 4 {
		return err == windows.WSAECONNRESET || err == windows.WSAENOTCONN
	}
	state := uint32(info[0])
	return state == tcpCloseWait || state == tcpClosed
}
