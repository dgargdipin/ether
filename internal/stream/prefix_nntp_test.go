package stream

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

// withoutPartCRC encodes data as one part of movie.mkv with no pcrc32.
func withoutPartCRC(t *testing.T, data []byte, o yenc.EncodeOptions) []byte {
	t.Helper()
	enc, err := yenc.EncodeBytes(data, o)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.LastIndex(enc, []byte(" pcrc32="))
	return append(enc[:i:i], enc[i+len(" pcrc32=")+8:]...)
}

// A hedge whose copy passes its CRC but is then rejected for the slot must
// not vouch for the winner: the winning copy carries no CRC, so bytes
// handed out from it early do not confirm, even though they are the same.
func TestPrefixConfirmIgnoresRejectedHedgeCRC(t *testing.T) {
	const size = 128 << 10
	data := mkvBytes(41, 6*size)
	first := nntptest.Start(t, nntptest.Options{})
	second := nntptest.Start(t, nntptest.Options{})
	files := map[string][]byte{"movie.mkv": data}
	post, err := first.Post(files, size, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.Post(files, size, nntptest.PostOptions{}); err != nil {
		t.Fatal(err)
	}
	head := post.Files[0].Segments[2].MessageID
	slot := data[2*size : 3*size]
	first.AddArticle(head, withoutPartCRC(t, slot, yenc.EncodeOptions{Name: "movie.mkv", Part: 3, Total: 6, Begin: 2*size + 1, FileSize: 6 * size}))
	// Same bytes and a good pcrc32, but announced as another part.
	if _, err := second.AddYenc(head, slot, yenc.EncodeOptions{Name: "movie.mkv", Part: 4, Total: 6, Begin: 2*size + 1, FileSize: 6 * size}); err != nil {
		t.Fatal(err)
	}
	first.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && arg == head {
			return nntptest.Fault{BodyDelay: 1500 * time.Millisecond, BodyCut: 80 << 10}
		}
		return nntptest.Fault{}
	})
	p, s := first.Provider("first", 4), second.Provider("second", 4)
	s.Priority = 1
	fetcher := usenet.New([]config.UsenetProvider{p, s}, usenet.Options{MinIdle: -1, KeepAlive: -1})
	t.Cleanup(func() { _ = fetcher.Close() })
	e := newTestEngine(t, fetcher, nil, Options{ReadAheadMin: 1, ReadAheadMax: 1})
	src := openSource(t, e, "hedge-crc", post.NZB).(*source)
	if _, err := src.ReadMetadataAtContext(context.Background(), make([]byte, 4096), 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fetch := src.startTestPrefix(ctx)
	got := make([]byte, 4096)
	if n, err := fetch.take(ctx, got, 2*size); err != nil || n != len(got) || !bytes.Equal(got, slot[:n]) {
		t.Fatalf("take %d %v", n, err)
	}
	err = fetch.confirm(ctx)
	if n := second.BodyRequests(head); n == 0 {
		t.Fatal("no hedge BODY on the second provider")
	}
	if !errors.Is(err, core.ErrArticleCorrupt) {
		t.Fatalf("confirm %v, want a corrupt-article error: the primary copy carries no CRC", err)
	}
}
