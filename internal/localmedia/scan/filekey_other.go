//go:build !unix && !windows

package scan

import "os"

func fileKeyOf(string, os.FileInfo) FileKey { return FileKey{} }

func deviceClassFor(string) DeviceClass { return ClassUnknown }
