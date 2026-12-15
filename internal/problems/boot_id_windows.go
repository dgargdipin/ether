package problems

import (
	"context"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

func hostBootID(context.Context) string {
	var timeOfDay [6]int64
	if err := windows.NtQuerySystemInformation(windows.SystemTimeOfDayInformation, unsafe.Pointer(&timeOfDay), uint32(unsafe.Sizeof(timeOfDay)), nil); err != nil || timeOfDay[0] <= 0 {
		return ""
	}
	return strconv.FormatInt(timeOfDay[0], 10)
}
