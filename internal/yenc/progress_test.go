package yenc

import (
	"bytes"
	"errors"
	"testing"
)

// ProgressLines reports each decoded prefix with the =ypart header once at
// least ProgressStep more bytes are ready; every prefix matches the data
// DecodeLines returns from the same lines.
func TestProgressLinesReportsDecodedPrefixes(t *testing.T) {
	data := randBytes(11, 5*ProgressStep+1234)
	enc, err := EncodeBytes(data, EncodeOptions{Name: "f.mkv", Part: 3, Total: 9, Begin: 2*int64(len(data)) + 1, FileSize: 9 * int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	type call struct {
		h Header
		d []byte
	}
	var calls []call
	lr := ProgressLines(NewLineReader(bytes.NewReader(enc)), 0, func(h Header, decoded []byte) {
		calls = append(calls, call{h, decoded})
	})
	p, err := DecodeLines(lr, nil)
	if err != nil || !bytes.Equal(p.Data, data) {
		t.Fatalf("decode: %v", err)
	}
	if len(calls) < 4 || len(calls) > len(data)/ProgressStep {
		t.Fatalf("%d progress calls for %d bytes", len(calls), len(data))
	}
	last := 0
	for _, c := range calls {
		if c.h.Part != 3 || c.h.Begin != p.Header.Begin || c.h.End != p.Header.End || c.h.Size != p.Header.Size {
			t.Fatalf("progress header %+v, want %+v", c.h, p.Header)
		}
		if len(c.d)-last < ProgressStep || len(c.d) > len(data) || !bytes.Equal(c.d, data[:len(c.d)]) {
			t.Fatalf("prefix of %d bytes after %d does not match", len(c.d), last)
		}
		last = len(c.d)
	}
}

// Bytes reported before a failed CRC stay exactly as reported; the error
// still comes from the whole article.
func TestProgressLinesBeforeCRCMismatch(t *testing.T) {
	data := randBytes(12, 3*ProgressStep)
	enc, err := EncodeBytes(data, EncodeOptions{Name: "f.mkv", Part: 1, Total: 2, Begin: 1, FileSize: 2 * int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.LastIndex(enc, []byte("pcrc32="))
	enc[i+7] ^= 1 // still hex, now wrong
	if enc[i+7] < '0' || (enc[i+7] > '9' && enc[i+7] < 'a') || enc[i+7] > 'f' {
		enc[i+7] = '0'
	}
	var seen [][]byte
	_, err = DecodeLines(ProgressLines(NewLineReader(bytes.NewReader(enc)), 0, func(_ Header, d []byte) {
		seen = append(seen, bytes.Clone(d))
	}), nil)
	if !errors.Is(err, ErrCRCMismatch) {
		t.Fatalf("err %v, want CRC mismatch", err)
	}
	if len(seen) == 0 || !bytes.Equal(seen[0], data[:len(seen[0])]) {
		t.Fatalf("no or wrong prefix before the trailer: %d calls", len(seen))
	}
}

// An article smaller than one step, or larger than maxSize, reports nothing.
func TestProgressLinesQuietForSmallOrOversizedArticles(t *testing.T) {
	data := randBytes(13, ProgressStep-1)
	enc, _ := EncodeBytes(data, EncodeOptions{Name: "f", Part: 1, Total: 1, Begin: 1, FileSize: int64(len(data))})
	calls := 0
	if _, err := DecodeLines(ProgressLines(NewLineReader(bytes.NewReader(enc)), 0, func(Header, []byte) { calls++ }), nil); err != nil || calls != 0 {
		t.Fatalf("calls %d err %v", calls, err)
	}
	big := randBytes(14, 4*ProgressStep)
	enc, _ = EncodeBytes(big, EncodeOptions{Name: "f", Part: 1, Total: 1, Begin: 1, FileSize: int64(len(big))})
	if _, err := DecodeLines(ProgressLines(NewLineReader(bytes.NewReader(enc)), 2*ProgressStep, func(Header, []byte) { calls++ }), nil); err != nil || calls != 0 {
		t.Fatalf("oversized: calls %d err %v", calls, err)
	}
}
