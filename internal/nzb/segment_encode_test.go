package nzb

import (
	"bytes"
	"strconv"
	"testing"
)

func FuzzWriteSegment(f *testing.F) {
	for i := 0; i < 256; i++ {
		f.Add(i-1, int64(i), "a"+string([]byte{byte(i)})+"b")
	}
	f.Add(maxSegmentNumber, int64(-1<<63), "é<&>日本語")
	f.Fuzz(func(t *testing.T, number int, size int64, id string) {
		var b bytes.Buffer
		writeSegment(&b, number, size, id)
		want := "<segment bytes=\"" + strconv.FormatInt(size, 10) + "\" number=\"" + strconv.Itoa(number) + "\">" + escText(id) + "</segment>"
		if b.String() != want {
			t.Fatalf("got %q, want %q", b.String(), want)
		}
	})
}
