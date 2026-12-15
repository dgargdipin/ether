package plex

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/conform"
)

// Protocol implements the Plex conformance dialect.
type Protocol struct{}

var _ conform.Protocol = Protocol{}

func (Protocol) Clients() map[string]conform.Client { return Clients() }
func (Protocol) Corpus(string) []conform.Request    { return Corpus() }
func (Protocol) Formats() []bool                    { return []bool{false, true} }
func (Protocol) Discover(ctx context.Context, c *http.Client, base, token, profile string, align *conform.DiscoveredIDs) conform.DiscoveredIDs {
	return Discover(ctx, c, base, token, profile, align)
}
func (Protocol) Fetch(ctx context.Context, c *http.Client, base, token string, r conform.Request, profile string, vars map[string]string, jsonMode bool) (conform.Response, error) {
	return Fetch(ctx, c, base, token, r, profile, vars, jsonMode)
}
func (Protocol) FixtureName(profile string, r conform.Request, jsonMode bool) string {
	return conform.FixtureName(profile, r.Path, jsonMode)
}
func (Protocol) Compare(a, b conform.Response) conform.Report { return Compare(a, b) }

func (Protocol) Redact(r conform.Response) conform.Response { return r }

func (Protocol) IgnorePaths() []string { return nil }

// Compare preserves the Plex-specific response header contract and
// promotes load-bearing value mismatches (including hub #order) to
// blocking. Shared Compare leaves KindValue informational so other
// dialects are not gated on this list.
func Compare(a, b conform.Response) conform.Report {
	headers := []string{"Content-Type", "X-Plex-Protocol", "Access-Control-Allow-Origin", "Access-Control-Allow-Headers", "Access-Control-Allow-Methods"}
	r := conform.CompareHeaders(a, b, headers)
	if !slices.ContainsFunc(r.Differences, func(d conform.Difference) bool { return d.Kind == conform.KindParse }) {
		r.Differences = append(r.Differences, hubDiffs(a.Body, b.Body)...)
	}
	for i := range r.Differences {
		r.Differences[i].Blocking = plexBlocking(r.Differences[i])
	}
	return r
}

func plexBlocking(d conform.Difference) bool {
	if d.Kind != conform.KindValue {
		return true
	}
	if strings.HasSuffix(d.Path, "/#hubSet") || strings.HasSuffix(d.Path, "/#hubDuplicates") {
		return true
	}
	if strings.HasSuffix(d.Path, "#order") {
		return strings.Contains(d.Path, "/Hub")
	}
	return conform.LoadBearing(d.Path)
}

type hubList struct {
	path   string
	parent int
}

type hubOccurrence struct {
	id   string
	body []byte
}

func hubDiffs(ref, tgt []byte) []conform.Difference {
	a, b := extractHubs(ref), extractHubs(tgt)
	lists := make([]hubList, 0, len(a)+len(b))
	for list := range a {
		lists = append(lists, list)
	}
	for list := range b {
		if _, ok := a[list]; !ok {
			lists = append(lists, list)
		}
	}
	slices.SortFunc(lists, func(a, b hubList) int {
		return cmp.Or(strings.Compare(a.path, b.path), cmp.Compare(a.parent, b.parent))
	})

	var out []conform.Difference
	for _, list := range lists {
		path := list.path
		left, right := a[list], b[list]
		refIDs, tgtIDs := hubIDs(left), hubIDs(right)
		leftCounts, rightCounts := hubCounts(refIDs), hubCounts(tgtIDs)

		// Composition can vary by endpoint. Report it separately from
		// duplicate IDs and the relative order of rows both sides emit.
		var refCommon, tgtCommon, duplicates []string
		for _, id := range refIDs {
			if rightCounts[id] > 0 {
				refCommon = append(refCommon, id)
			}
		}
		for _, id := range tgtIDs {
			if leftCounts[id] > 0 {
				tgtCommon = append(tgtCommon, id)
			}
		}
		if len(refCommon) != len(refIDs) || len(tgtCommon) != len(tgtIDs) {
			out = append(out, hubListDiff(path+"/#hubSet", "hub identifiers differ", refIDs, tgtIDs))
		}
		for id, count := range rightCounts {
			if count > 1 {
				duplicates = append(duplicates, id)
			}
		}
		if len(duplicates) > 0 {
			sort.Strings(duplicates)
			out = append(out, hubListDiff(path+"/#hubDuplicates", "duplicated hub identifiers: "+strings.Join(duplicates, ","), refIDs, tgtIDs))
		}
		refCommon, tgtCommon = uniqueHubIDs(refCommon), uniqueHubIDs(tgtCommon)
		if !slices.Equal(refCommon, tgtCommon) {
			out = append(out, hubListDiff(path+"/#order", "relative order of shared hubs", refCommon, tgtCommon))
		}

		targets := make(map[string][][]byte)
		for _, hub := range right {
			targets[hub.id] = append(targets[hub.id], hub.body)
		}
		occurrences := make(map[string]int)
		for _, hub := range left {
			index := occurrences[hub.id]
			occurrences[hub.id]++
			matches := targets[hub.id]
			if index >= len(matches) {
				continue
			}
			sub := conform.CompareHeaders(conform.Response{Body: hub.body}, conform.Response{Body: matches[index]}, nil)
			for _, d := range sub.Differences {
				// Hub fields describe the row itself. Its catalogue items
				// are already compared by shape in the shared report.
				field := d.Path[strings.LastIndex(d.Path, "/")+1:]
				if d.Path != "/Hub/"+field && d.Path != "$/"+field {
					continue
				}
				d.Path = path + "/" + field
				if !conform.LoadBearing(d.Path) {
					continue
				}
				d.Path = path + "/#hubFields/" + field
				d.Reason = fmt.Sprintf("hub %q, occurrence %d", hub.id, index+1)
				out = append(out, d)
			}
		}
	}
	return out
}

func hubListDiff(path, reason string, ref, tgt []string) conform.Difference {
	return conform.Difference{
		Path: path, Kind: conform.KindValue, Reference: strings.Join(ref, ","),
		Target: strings.Join(tgt, ","), Count: len(ref), Reason: reason,
	}
}

func hubCounts(ids []string) map[string]int {
	counts := make(map[string]int, len(ids))
	for _, id := range ids {
		counts[id]++
	}
	return counts
}

func uniqueHubIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	return slices.DeleteFunc(ids, func(id string) bool {
		duplicate := seen[id]
		seen[id] = true
		return duplicate
	})
}

func hubIDs(hubs []hubOccurrence) []string {
	ids := make([]string, 0, len(hubs))
	for _, hub := range hubs {
		ids = append(ids, hub.id)
	}
	return ids
}

func extractHubs(body []byte) map[hubList][]hubOccurrence {
	t := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
	if len(t) == 0 {
		return nil
	}
	hubs := make(map[hubList][]hubOccurrence)
	parents := make(map[string]int)
	switch t[0] {
	case '{', '[':
		if root, err := conform.DecodeJSON(t); err == nil {
			walkJSONHubs(hubs, parents, "$", root)
		}
	case '<':
		type frame struct {
			path, id   string
			occurrence int
			start      int64
		}
		var stack []frame
		dec := xml.NewDecoder(bytes.NewReader(t))
		for {
			start := dec.InputOffset()
			tok, err := dec.Token()
			if err != nil {
				break
			}
			switch x := tok.(type) {
			case xml.StartElement:
				f := frame{path: "/" + x.Name.Local, start: start}
				if len(stack) > 0 {
					f.path = stack[len(stack)-1].path + f.path
				}
				f.occurrence = parents[f.path]
				parents[f.path]++
				if x.Name.Local == "Hub" {
					for _, attr := range x.Attr {
						if attr.Name.Local == "hubIdentifier" && attr.Name.Space == "" {
							f.id = attr.Value
							break
						}
					}
				}
				stack = append(stack, f)
			case xml.EndElement:
				f := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if f.id != "" {
					list := hubList{path: f.path}
					if len(stack) > 0 {
						list.parent = stack[len(stack)-1].occurrence
					}
					hubs[list] = append(hubs[list], hubOccurrence{f.id, t[f.start:dec.InputOffset()]})
				}
			}
		}
	}
	return hubs
}

func walkJSONHubs(hubs map[hubList][]hubOccurrence, parents map[string]int, path string, value any) {
	switch node := value.(type) {
	case map[string]any:
		parent := parents[path]
		parents[path]++
		for key, child := range node {
			childPath := path + "/" + key
			if key == "Hub" || key == "Hubs" {
				list := hubList{path: childPath + "[]", parent: parent}
				items, _ := child.([]any)
				for _, item := range items {
					fields, _ := item.(map[string]any)
					if id, _ := fields["hubIdentifier"].(string); id != "" {
						body, err := json.Marshal(fields)
						if err == nil {
							hubs[list] = append(hubs[list], hubOccurrence{id, body})
						}
					}
				}
			}
			walkJSONHubs(hubs, parents, childPath, child)
		}
	case []any:
		for _, item := range node {
			walkJSONHubs(hubs, parents, path+"[]", item)
		}
	}
}
