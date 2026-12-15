package nzb

import (
	"bytes"
	"fmt"
	"testing"
)

func BenchmarkParseArticleList(b *testing.B) {
	for _, files := range []int{1, 100} {
		b.Run(fmt.Sprint(files), func(b *testing.B) {
			var buf bytes.Buffer
			const n = 10000
			buf.WriteString("<nzb>")
			for f := 0; f < files; f++ {
				fmt.Fprintf(&buf, `<file subject="&quot;Night.%03d.mkv&quot; yEnc (1/%d)"><segments>`, f, n/files)
				for i := 1; i <= n/files; i++ {
					fmt.Fprintf(&buf, `<segment number="%d" bytes="790000">%032x@example.invalid</segment>`, i, f*n+i)
				}
				buf.WriteString("</segments></file>")
			}
			buf.WriteString("</nzb>")
			b.SetBytes(int64(buf.Len()))
			b.ReportAllocs()
			for b.Loop() {
				doc, err := Parse(buf.Bytes())
				if err != nil || len(doc.Files) != files || len(doc.Files[0].Segments) != n/files {
					b.Fatal("unexpected parse", err)
				}
			}
		})
	}
}
