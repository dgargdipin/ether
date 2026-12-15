package vela

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const searchOffsetMax = 1000

// searchCursor is an auto search's continuation: the offset of the next
// page, bound to the query and its filters so a cursor never pages another
// search.
type searchCursor struct {
	Mode   string `json:"m"`
	Scope  string `json:"s"`
	Offset int    `json:"o"`
}

// searchCursorScope binds a cursor to everything that shapes the results.
func searchCursorScope(b searchRequest) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{strings.ToLower(strings.Join(strings.Fields(b.Query), " ")), b.Kind, b.Library, b.Sort, b.Direction}, "\x00")))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

func encodeSearchCursor(b searchRequest, offset int) string {
	raw, _ := json.Marshal(searchCursor{Mode: "auto", Scope: searchCursorScope(b), Offset: offset})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeSearchCursor(cursor string, b searchRequest) (int, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, false
	}
	var c searchCursor
	if json.Unmarshal(raw, &c) != nil || c.Mode != "auto" || c.Scope != searchCursorScope(b) {
		return 0, false
	}
	return boundedNextOffset(0, c.Offset, searchOffsetMax)
}

// autoSearch answers mode "auto" (features.unifiedSearch): one ranked list.
// Title, franchise, person and fuzzy matches first; for a described query
// (AI configured) the Collections Describe titles lead. It never waits on
// a model, a provider or a plugin's remote catalogue: state "pending" with
// retry asks the client to repeat the same search, whose answer replaces
// the list.
func (i *instance) autoSearch(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, token string, unified frontend.UnifiedSearcher, b searchRequest, req frontend.SearchRequest, targetView *frontend.View, incompatible bool) {
	ctx := i.host.Experience.NoProviderWait(r.Context())
	req.Options.Limit = min(req.Options.Limit, searchOffsetMax-req.Options.Offset)
	iq := req.Options
	_, canLookAhead := boundedNextOffset(iq.Offset, iq.Limit, searchOffsetMax)
	var page frontend.UnifiedSearchPage
	var err error
	switch {
	case incompatible:
		page.Continuation = frontend.ContinuationExhausted
		page.Match = frontend.SearchMatchNone
	case iq.SearchView != "":
		page.SearchPage, err = req.Read(ctx, i.host.Experience, v, requestDevice(r))
		page.Match = frontend.SearchMatchNone
		if len(page.Page.Items) > 0 {
			page.Match = frontend.SearchMatchTitle
		}
		if targetView != nil {
			markLandscapeTitles(page.Page.Items, *targetView)
		}
	default:
		page, err = req.ReadUnified(ctx, unified, v, requestDevice(r))
	}
	if err != nil {
		fail(w, err, r)
		return
	}
	page.Page.Items = page.Page.Items[:min(len(page.Page.Items), iq.Limit)]
	next, canContinue := boundedNextOffset(iq.Offset, len(page.Page.Items), searchOffsetMax)
	if page.Continuation == frontend.ContinuationUnknown && !page.Pending {
		page.Continuation = frontend.ContinuationExhausted
		if len(page.Page.Items) == iq.Limit {
			page.Continuation = frontend.ContinuationMore
		}
	}
	if !canContinue && (!canLookAhead || page.Continuation == frontend.ContinuationMore) {
		page.Continuation = frontend.ContinuationExhausted
	}
	ts, err := i.titles(r, v, token, page.Page.Items)
	if err != nil {
		fail(w, err, r)
		return
	}
	for idx := range ts {
		if idx < len(page.Page.Items) && page.Described[page.Page.Items[idx].Key] {
			ts[idx]["match"] = string(frontend.SearchMatchDescription)
		} else {
			ts[idx]["match"] = string(frontend.SearchMatchTitle)
		}
	}
	state := "complete"
	retry := object{"allowed": false}
	if page.Pending {
		state = "pending"
		retry = object{"allowed": true, "afterSeconds": max(page.RetryAfterSeconds, 1)}
	}
	out := object{"query": b.Query, "generation": b.Generation, "items": ts, "continuation": page.Continuation, "match": string(page.Match), "state": state, "retry": retry}
	if page.Continuation == frontend.ContinuationMore {
		out["nextCursor"] = encodeSearchCursor(b, next)
	}
	if page.Descriptive != nil {
		out["descriptive"] = descriptiveWire(page.Descriptive)
	}
	send(w, 200, out)
}

func containsType(types []frontend.MediaType, t frontend.MediaType) bool {
	for _, x := range types {
		if x == t {
			return true
		}
	}
	return false
}
