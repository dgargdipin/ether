//go:build !linux

package remote

func containerInterfaces() map[string]bool { return nil }
