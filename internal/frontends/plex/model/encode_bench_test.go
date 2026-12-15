package model

import (
	"strconv"
	"strings"
	"testing"
)

func BenchmarkMarshalPage(b *testing.B) {
	page := sample()
	item := page.Metadata[0]
	page.Size = 100
	page.Metadata = make([]Metadata, page.Size)
	for i := range page.Metadata {
		item.RatingKey = strconv.Itoa(100000 + i)
		item.Key = "/library/metadata/" + item.RatingKey
		item.Title = "Fjord Harbor " + item.RatingKey
		item.Summary = strings.Repeat("A ship drifts into the harbor. ", 8)
		if i%3 == 0 {
			item.Title += " – 日本語"
			item.Summary += "\n\"Pourquoi ?\""
		}
		page.Metadata[i] = item
	}
	for _, tc := range []struct {
		name string
		f    Format
	}{{"JSON", JSON}, {"XML", XML}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Marshal(&page, tc.f); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
