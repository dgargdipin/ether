//go:build freebsd || dragonfly

package scan

func bsdVolumeUUID([]byte) string { return "" }
