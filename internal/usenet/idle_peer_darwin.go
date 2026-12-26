package usenet

import "golang.org/x/sys/unix"

func tcpPeerClosed(fd uintptr) bool {
	// TCP_CONNECTION_INFO reports the states from <netinet/tcp_fsm.h>.
	const (
		tcpClosed    = 0
		tcpCloseWait = 5
	)
	info, err := unix.GetsockoptTCPConnectionInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_CONNECTION_INFO)
	return err == nil && (info.State == tcpCloseWait || info.State == tcpClosed)
}
