package vela

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// DefaultRowItemLimit is the number of cards in a Vela row on the first visit.
const DefaultRowItemLimit = 20

// Some row sources apply recommendation exclusions when selecting candidates.
// Apply the viewer's current state to every rendered Vela row.
func rowTitleExcluded(title object) bool {
	watch, _ := title["watch"].(object)
	excluded, _ := watch["notInterested"].(bool)
	return excluded
}

// The collection's limit counts rows; only a single-row request uses it as
// an item limit. Keep bootstrap independent of the number of shelves requested.
func rowItemLimit(r *http.Request) int {
	n := DefaultRowItemLimit
	if r.PathValue("id") != "" {
		if requested, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && requested > 0 {
			n = min(requested, 50)
		}
	}
	return n
}

type rowCursor struct {
	Row, Scope  string
	Key, Resume string
	Exclude     []string
	Offset      int
	Expires     int64
}

func (i *instance) cursorScope(r *http.Request, v *frontend.Viewer) string {
	return hashJSON([]any{v, requestDevice(r).ID})
}
func (i *instance) resolveRowPage(r *http.Request, q frontend.RowViewPageRequest) (frontend.RowViewPage, error) {
	if batch, ok := i.host.Experience.(frontend.RowViewPages); ok {
		pages, err := batch.ResolveRowViews(r.Context(), []frontend.RowViewPageRequest{q})
		if err != nil {
			return frontend.RowViewPage{}, err
		}
		if len(pages) != 1 {
			return frontend.RowViewPage{}, frontend.ErrRowViewStale
		}
		return pages[0], nil
	}
	if source, ok := i.host.Experience.(frontend.RowViews); ok {
		return source.ResolveRowView(r.Context(), q)
	}
	return frontend.RowViewPage{}, frontend.ErrNotAvailable
}

func (i *instance) rowPage(r *http.Request, v *frontend.Viewer, id string, offset, n int) (frontend.Row, error) {
	page, err := i.resolveRowPage(r, frontend.RowViewPageRequest{Viewer: v, Device: requestDevice(r), Protocol: "vela", ID: id, Offset: offset, Limit: n})
	if err != nil {
		return frontend.Row{}, err
	}
	noteBootstrapDeadline(r, page.ExpiresAt)
	return rowFromPage(frontend.RowView{ID: id}, page), nil
}

func rowFromPage(view frontend.RowView, page frontend.RowViewPage) frontend.Row {
	var collection frontend.RatingKey
	if description := page.Description; description != nil {
		view, collection = description.RowView, description.Collection
	}
	return frontend.Row{
		ID: view.ID, Key: view.Key, Title: view.Title, Kind: view.Kind, Purpose: view.Purpose, Rank: view.Rank,
		Layout: view.Layout, Style: view.Layout.Style, PreviewOnFocus: view.Layout.PreviewOnFocus,
		RankedTop10: page.RankedTop10 || view.Layout.RankedTop10, Collection: collection,
		Entries: page.Entries, Handle: page.ImpressionHandle, More: page.More, ScanTruncated: page.Truncated,
	}
}
func (i *instance) rowToken(r *http.Request, v *frontend.Viewer, id string, offset int, exclude []string) string {
	return i.sealRowCursor(rowCursor{Row: id, Scope: i.cursorScope(r, v), Offset: offset, Exclude: exclude, Expires: cursorExpiry(time.Now())})
}

func (i *instance) sealRowCursor(c rowCursor) string {
	b, _ := json.Marshal(c)
	nonce, e := i.cursorNonce("vela-row", b)
	if e != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(i.seal.Seal(nonce, nonce, b, []byte("vela-row")))
}
func (i *instance) readRowToken(r *http.Request, v *frontend.Viewer, token string) (rowCursor, error) {
	var c rowCursor
	if len(token) > 4096 {
		return c, frontend.ErrRowViewStale
	}
	b, e := base64.RawURLEncoding.DecodeString(token)
	if e != nil || len(b) < i.seal.NonceSize() {
		return c, frontend.ErrRowViewStale
	}
	b, e = i.seal.Open(nil, b[:i.seal.NonceSize()], b[i.seal.NonceSize():], []byte("vela-row"))
	if e != nil || json.Unmarshal(b, &c) != nil || c.Expires < time.Now().Unix() || c.Scope != i.cursorScope(r, v) || c.Offset < 0 || c.Offset > 10000 || len(c.Exclude) > 6 {
		return c, frontend.ErrRowViewStale
	}
	for _, id := range c.Exclude {
		if len(id) > 256 {
			return rowCursor{}, frontend.ErrRowViewStale
		}
	}
	return c, nil
}

// backfillShelves consumes only the missing slots from the same immutable
// visit. Each round batches independent shelves so they can share one
// authorization check and receipt transaction.
func (i *instance) backfillShelves(r *http.Request, v *frontend.Viewer, token string, shelves []object, wanted int, view *frontend.View) []error {
	errs := make([]error, len(shelves))
	done := make([]bool, len(shelves))
	for attempt := 0; attempt < 6; attempt++ {
		resumeAdvanced := false
		var indexes []int
		var cursors []rowCursor
		var reqs []frontend.RowViewPageRequest
		for n, shelf := range shelves {
			if done[n] || errs[n] != nil || shelf["continuation"] != "more" {
				continue
			}
			pageSize := wanted
			if shelf["presentation"] == "ranked" {
				pageSize = min(pageSize, 10)
			}
			missing := pageSize - len(shelf["items"].([]object))
			if missing <= 0 {
				continue
			}
			next, _ := shelf["nextCursor"].(string)
			if next == "" {
				continue
			}
			cursor, err := i.readRowToken(r, v, next)
			if err != nil {
				errs[n] = err
				continue
			}
			if cursor.Row == clientResumeRow {
				page, err := i.renderResumePage(r, v, token, cursor, missing)
				if err != nil {
					errs[n] = err
					continue
				}
				appendRowPage(shelf, page)
				resumeAdvanced = true
				continue
			}
			indexes = append(indexes, n)
			cursors = append(cursors, cursor)
			reqs = append(reqs, frontend.RowViewPageRequest{Viewer: v, Device: requestDevice(r), Protocol: "vela", ID: cursor.Row, Offset: cursor.Offset, Limit: missing})
		}
		if len(reqs) == 0 {
			if resumeAdvanced {
				continue
			}
			break
		}
		var pages []frontend.RowViewPage
		if batch, ok := i.host.Experience.(frontend.RowViewPages); ok && len(reqs) > 1 {
			for chunk := range slices.Chunk(reqs, 100) {
				resolved, err := batch.ResolveRowViews(r.Context(), chunk)
				if retryBootstrap(err) || r.Context().Err() != nil {
					errs[indexes[0]] = errors.Join(err, r.Context().Err())
					return errs
				}
				if err != nil || len(resolved) != len(chunk) {
					pages = nil
					break
				}
				pages = append(pages, resolved...)
			}
		}
		round := make([]frontend.Row, len(indexes))
		for k, n := range indexes {
			q, cursor := reqs[k], cursors[k]
			var row frontend.Row
			if pages != nil {
				noteBootstrapDeadline(r, pages[k].ExpiresAt)
				row = rowFromPage(frontend.RowView{ID: q.ID}, pages[k])
			} else {
				var err error
				row, err = i.rowPage(r, v, q.ID, q.Offset, q.Limit)
				if err != nil {
					errs[n] = err
					continue
				}
			}
			row.Key = cursor.Key
			if view != nil {
				markLandscapeRows([]frontend.Row{row}, *view)
			}
			round[k] = row
		}
		render, err := i.prepareRowCards(r, v, token, round)
		if retryBootstrap(err) || r.Context().Err() != nil {
			errs[indexes[0]] = errors.Join(err, r.Context().Err())
			return errs
		}
		for k, n := range indexes {
			if errs[n] != nil {
				continue
			}
			row, cursor, shelf := round[k], cursors[k], shelves[n]
			page, err := i.rowWire(render, v, token, row, cursor.Offset, cursor.Exclude, true)
			if err != nil {
				errs[n] = err
				continue
			}
			appendRowPage(shelf, page)
			if len(row.Entries) > 0 {
				noteBootstrapRow(r, reqs[k])
			}
			done[n] = len(row.Entries) == 0
		}
	}
	return errs
}

func appendRowPage(shelf, page object) {
	shelf["items"] = append(shelf["items"].([]object), page["items"].([]object)...)
	shelf["continuation"] = page["continuation"]
	delete(shelf, "nextCursor")
	if next, ok := page["nextCursor"]; ok {
		shelf["nextCursor"] = next
	}
}
