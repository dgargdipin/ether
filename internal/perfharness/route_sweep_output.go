package perfharness

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
)

type sweepPageEvidence struct {
	Items       int    `json:"items"`
	Total       *int   `json:"total,omitempty"`
	OrderSHA256 string `json:"orderSha256"`
}

// Retain exact reply totals and an order-sensitive digest for the named
// fixture requests without putting item IDs or response bodies in CI output.
func sweepOrderedPageEvidence(route string, body []byte) *sweepPageEvidence {
	var hints, latest bool
	switch route {
	case "GET /jellyfin/Search/Hints", "GET /emby/Search/Hints",
		"GET /jellyfin/Search/Hints?searchTerm=star&limit=24&userId={userId}",
		"GET /emby/Search/Hints?SearchTerm=star&Limit=24&UserId={userId}":
		hints = true
	case "GET /jellyfin/Items?SortBy=PremiereDate&Limit=16&Recursive=true&IncludeItemTypes=Movie%2CSeries&userId={userId}":
	case "GET /emby/Users/{userId}/Items/Latest?ParentId={moviesView}&Limit=16&Fields=PrimaryImageAspectRatio":
		latest = true
	default:
		return nil
	}
	type item struct {
		ID     string `json:"Id"`
		ItemID string `json:"ItemId"`
	}
	var rows []item
	var total *int
	if latest {
		if json.Unmarshal(body, &rows) != nil {
			return nil
		}
	} else {
		var reply struct {
			Items       []item `json:"Items"`
			SearchHints []item `json:"SearchHints"`
			Total       *int   `json:"TotalRecordCount"`
		}
		if json.Unmarshal(body, &reply) != nil || reply.Total == nil {
			return nil
		}
		rows, total = reply.Items, reply.Total
		if hints {
			rows = reply.SearchHints
		}
	}
	if rows == nil {
		return nil
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
		if hints {
			ids[i] = row.ItemID
		}
		if ids[i] == "" {
			return nil
		}
	}
	ordered, _ := json.Marshal(ids)
	return &sweepPageEvidence{Items: len(ids), Total: total, OrderSHA256: fmt.Sprintf("%x", sha256.Sum256(ordered))}
}

// responseOutputRows is the length of the longest list in a response: the
// entries of a JSON array, or the child elements of one XML element. A
// paged listing returns the same page at both sweep sizes; a full listing
// (every collection in a manifest, say) returns more entries for the larger
// library, by design.
func responseOutputRows(body []byte) int64 {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return 0
	}
	switch body[0] {
	case '{', '[':
		var doc any
		if json.Unmarshal(body, &doc) != nil {
			return 0
		}
		return longestJSONList(doc)
	case '<':
		return longestXMLList(body)
	}
	return 0
}

func longestJSONList(v any) int64 {
	var longest int64
	switch v := v.(type) {
	case []any:
		longest = int64(len(v))
		for _, item := range v {
			longest = max(longest, longestJSONList(item))
		}
	case map[string]any:
		for _, item := range v {
			longest = max(longest, longestJSONList(item))
		}
	}
	return longest
}

func longestXMLList(body []byte) int64 {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	decoder.Strict = false
	var children []int64
	var longest int64
	for {
		token, err := decoder.Token()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return 0
			}
			return longest
		}
		switch token.(type) {
		case xml.StartElement:
			if n := len(children); n > 0 {
				children[n-1]++
				longest = max(longest, children[n-1])
			}
			children = append(children, 0)
		case xml.EndElement:
			if n := len(children); n > 0 {
				children = children[:n-1]
			}
		}
	}
}
