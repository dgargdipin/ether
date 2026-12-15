//go:build unix && !linux

package scan

// No portable rotational probe off Linux; stay gentle.
func rotationalClass(string) DeviceClass { return ClassUnknown }
