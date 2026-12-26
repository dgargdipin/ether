//go:build !linux && !darwin && !windows

package usenet

func tcpPeerClosed(uintptr) bool { return false }
