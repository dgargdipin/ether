package nzb

import (
	"encoding/xml"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func FuzzDecodeSegment(f *testing.F) {
	for _, s := range []string{`<segment bytes="42" number="01">x</segment>`, `<segment bytes="42" bytes="20" ns:number="3">x&amp;y</segment>`, `<segment>prefix<skipped>abc</skipped>suffix</segment>`, `<segment><![CDATA[x&y]]></segment>`, `<segment number='0'>one<segment>two</segment>`, `<segment>`, `<segment>left<!--x-->right</segment><segment/>`, `<segment number="1" number="2" bytes="3">dup</segment>`, `<segment xmlns:a="urn:a" bytes="8" a:bytes="7">prefixed last</segment>`, `<segment xmlns="urn:a">unclosed</segments>`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 1<<16 {
			return
		}
		type plain xmlSegment
		var want struct {
			Segments []plain `xml:"segments>segment"`
		}
		var got xmlFile
		decode := func(dst any) error {
			d := xml.NewDecoder(strings.NewReader("<file><segments>" + s + "</segments></file>"))
			d.Strict = false
			d.Entity = xml.HTMLEntity
			return d.Decode(dst)
		}
		err1, err2 := decode(&want), decode(&got)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("decode: %v vs %v", err1, err2)
		}
		if err1 != nil {
			return
		}
		var entries []plain
		for _, seg := range got.Segments {
			entries = append(entries, plain(seg))
		}
		if !reflect.DeepEqual(entries, want.Segments) {
			t.Fatalf("got %+v, want %+v", entries, want.Segments)
		}
	})
}

// A namespaced segment closed by the wrong end tag is still rejected.
func TestParseRejectsUnclosedNamespacedSegment(t *testing.T) {
	// The first file is valid, so only the error itself rejects the document.
	doc := `<nzb><file subject="a (1/1)"><groups><group>g</group></groups><segments><segment bytes="1" number="1">a@b</segment></segments></file>` +
		`<file subject="b (1/1)"><groups><group>g</group></groups><segments><segment xmlns="urn:a" bytes="1" number="1">b@b</segments></file></nzb>`
	if _, err := Parse([]byte(doc)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("got %v, want ErrInvalid", err)
	}
}
