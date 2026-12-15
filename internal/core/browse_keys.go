package core

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strconv"
)

const browseKeyVersion = "browse-v1"

// BrowseFilterKey identifies the complete filter, including internal scope and
// policy fields that the public JSON format omits. Keep collection boundaries
// and distinguish nil from an explicitly empty membership list.
func BrowseFilterKey(f Filter) string {
	return browseKeyDigest(browseKeyValue(reflect.ValueOf(f)))
}

// BrowseContinuationKey binds a boundary to its filter and effective sort
// order. Page size and the boundary itself do not affect that order.
func BrowseContinuationKey(q BrowseQuery) string {
	primary := SortSpec{Sort: q.Sort, Desc: q.Desc}
	if primary.Sort == "" {
		primary = SortSpec{Sort: SortPopularity, Desc: true}
	}
	return browseKeyDigest(struct {
		Filter         string
		Order          []SortSpec
		Terms          []BrowseSortTerm
		SortLastViewed bool
		SortViewerID   int64
	}{
		BrowseFilterKey(q.Filter),
		append([]SortSpec{primary}, q.SecondarySorts...),
		q.SortTerms, q.SortLastViewed, q.SortViewerID,
	})
}

func browseKeyDigest(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err) // browseKeyValue emits only JSON primitives and containers
	}
	sum := sha256.Sum256(raw)
	return browseKeyVersion + ":" + hex.EncodeToString(sum[:])
}

// Browse filters are Go data, independent of the wire tags used to expose a
// subset of them. Encode exported fields by name so a new field participates
// in keys without maintaining a second filter declaration.
func browseKeyValue(v reflect.Value) any {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		return browseKeyValue(v.Elem())
	case reflect.Struct:
		fields := make(map[string]any)
		for i := 0; i < v.NumField(); i++ {
			field := v.Type().Field(i)
			value := v.Field(i)
			if field.IsExported() && !value.IsZero() {
				fields[field.Name] = browseKeyValue(value)
			}
		}
		return fields
	case reflect.Slice:
		if v.IsNil() {
			return nil
		}
		switch values := v.Interface().(type) {
		case []RatingKey:
			// Keep legacy materialized key lists out of the serialized key.
			return browseMembershipDigest(values)
		case json.RawMessage:
			return []byte(values)
		}
		switch v.Type().Elem().Kind() {
		case reflect.Struct, reflect.Float64:
			values := make([]any, v.Len())
			for i := range values {
				values[i] = browseKeyValue(v.Index(i))
			}
			return values
		}
	case reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'g', -1, 64)
	}
	return v.Interface()
}

func browseMembershipDigest(keys []RatingKey) string {
	digest := sha256.New()
	var block [256 * 8]byte
	for len(keys) > 0 {
		n := min(len(keys), len(block)/8)
		for i, key := range keys[:n] {
			binary.LittleEndian.PutUint64(block[i*8:], uint64(key))
		}
		digest.Write(block[:n*8])
		keys = keys[n:]
	}
	return hex.EncodeToString(digest.Sum(nil))
}
