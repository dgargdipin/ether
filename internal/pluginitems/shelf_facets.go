package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("pluginitems", 77, `
CREATE INDEX plugin_collection_facet_counts_order ON plugin_collection_facet_counts
	(collection_id, library_id, field, total DESC, value);
`)
}

// ShelfFacetBuckets reads the catalogue's most common buckets from maintained
// counts. The shelf browse applies the library and viewer policy to each bucket.
func (s *Service) ShelfFacetBuckets(ctx context.Context, lib core.Library, rec KindRecord, field string, limit int) ([]FacetBucket, error) {
	var level string
	if len(rec.Decl.Levels) > 0 {
		level = rec.Decl.Levels[0].Key
	}
	base, _ := libraryfilter.SplitDateDecadeFacet(field)
	var fieldType, baseType string
	var pickerValues []string
	for _, f := range rec.Decl.Fields {
		if f.Key == field {
			fieldType = f.Type
			pickerValues = f.FacetValues
		}
		if f.Key == base {
			baseType = f.Type
		}
	}
	reader := s.catalogueReader(ctx)
	tally := numericTally(rec.LibraryID, level, field, fieldType, baseType)
	if lib.CollectionID == 0 && tally.kind != "" {
		switch tally.kind {
		case "int", "float", "year", "rating":
			// Preserve the same dynamic numeric intervals as the facet UI.
			ready, err := s.shelfProjectionReady(ctx, 3)
			if err != nil {
				return nil, err
			}
			rangeCounts := tally.rangeCounts
			if ready {
				rangeCounts = tally.shelfRangeCounts
			}
			buckets, err := tally.summaryWithRangeCounts(ctx, reader, rangeCounts)
			if err != nil {
				return nil, err
			}
			out := make([]FacetBucket, 0, len(buckets))
			for _, bucket := range buckets {
				out = append(out, bucket.FacetBucket)
			}
			return out, nil
		default:
			numbers, err := tally.page(ctx, reader, "cnt DESC, bucket ASC", nil, 0, limit)
			if err != nil {
				return nil, err
			}
			out := make([]FacetBucket, 0, len(numbers))
			for _, row := range numbers {
				out = append(out, tally.value(row).FacetBucket)
			}
			return out, nil
		}
	}

	var query string
	args := []any{rec.LibraryID, level, field}
	pg := store.DialectOf(s.db) == store.Postgres
	switch {
	case lib.CollectionID > 0:
		args = []any{lib.CollectionID, rec.LibraryID, field}
		query = `SELECT value, total FROM plugin_collection_facet_counts
			WHERE collection_id=? AND library_id=? AND field=?
			` + facetPickerPredicate("value", pickerValues, &args) + ` ORDER BY total DESC,value LIMIT ?`
	case fieldType == "people":
		order := "cnt DESC,label_lower,label,v_int"
		if pg {
			order = "cnt DESC,left(label_lower,256),v_int"
		}
		query = `SELECT label,cnt FROM plugin_item_person_tally
			WHERE library_id=? AND level=? AND field=? ORDER BY ` + order + " LIMIT ?"
	case isTalliedTextType(fieldType):
		order := "cnt DESC,v_lower,v_text"
		if pg {
			order = "cnt DESC,left(v_lower,256)"
		}
		query = `SELECT v_text,cnt FROM plugin_item_field_tally
			WHERE library_id=? AND level=? AND field=?` + facetPickerPredicate("v_text", pickerValues, &args) + " ORDER BY " + order + " LIMIT ?"
	default:
		return nil, nil
	}
	rows, err := reader.QueryContext(ctx, query, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FacetBucket
	for rows.Next() {
		var bucket FacetBucket
		if err := rows.Scan(&bucket.Label, &bucket.Count); err != nil {
			return nil, err
		}
		bucket.ID = bucket.Label
		if strings.TrimSpace(bucket.Label) != "" && bucket.Count > 0 {
			out = append(out, bucket)
		}
	}
	return out, rows.Err()
}
