package vela

import (
	"net/http"
	"net/url"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func (i *instance) openCollectionCard(w http.ResponseWriter, r *http.Request) {
	viewer, token, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	source, ok := i.host.Experience.(frontend.CollectionCardReader)
	k, err := key(r)
	if !ok || err != nil || k.Kind() != frontend.KindSmart {
		fail(w, frontend.ErrNotFound, r)
		return
	}
	scope, err := i.livePageScope(r, viewer, token)
	if err != nil {
		fail(w, err, r)
		return
	}
	size := limit(r)
	cursor, err := i.readLiveCursor(r, scope, hashJSON([]any{"collection", k, size, i.bootstrapFreshness()}))
	if err != nil {
		fail(w, err, r)
		return
	}
	after := int64(-1)
	if cursor.Offset > 0 {
		after = cursor.MemberAfter
	}
	page, err := source.OpenCollectionCard(r.Context(), viewer, k, after, cursor.Offset, size)
	if err != nil {
		fail(w, err, r)
		return
	}
	revision := hashJSON(page.Revision)
	if cursor.Offset > 0 && cursor.Snapshot != revision {
		fail(w, frontend.ErrRowViewStale, r)
		return
	}
	artRequest := r.WithContext(frontend.WithCollectionCardArtwork(r.Context()))
	collections, err := i.collectionsWire(artRequest, viewer, token, []frontend.Collection{page.Collection})
	if err != nil {
		fail(w, err, r)
		return
	}
	collection := collections[0]
	collection["kind"] = "collection"
	titles, err := i.titles(r, viewer, token, page.Titles)
	if err != nil {
		fail(w, err, r)
		return
	}
	items := make([]object, 0, len(titles))
	for _, title := range titles {
		items = append(items, object{"id": title["id"], "kind": "title", "title": title, "receiptToken": ""})
	}
	out := object{"collection": collection, "items": items, "continuation": "exhausted"}
	if page.More {
		cursor.MemberAfter = page.Next
		next, err := i.nextLiveCursor(cursor, cursor.Offset+page.Consumed, revision)
		if err != nil {
			fail(w, err, r)
			return
		}
		out["nextCursor"], out["continuation"] = next, "more"
	}
	varyLanguage(w)
	cache(w, r, out)
}

func (i *instance) openCollectionLayout(w http.ResponseWriter, r *http.Request) {
	viewer, token, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	source, ok := i.host.Experience.(frontend.CollectionLayoutReader)
	k, err := key(r)
	if !ok || err != nil || k.Kind() != frontend.KindSmart || r.URL.Query().Get("row") == "" {
		fail(w, frontend.ErrNotFound, r)
		return
	}
	page, err := source.OpenCollectionLayout(r.Context(), viewer, requestDevice(r), k, r.URL.Query().Get("row"))
	if err != nil {
		fail(w, err, r)
		return
	}
	rows := make([]object, 0, len(page.Rows))
	var titles []frontend.Title
	index := map[frontend.RatingKey]int{}
	for _, row := range page.Rows {
		if row.Hidden {
			continue
		}
		for _, t := range row.Items {
			if _, ok := index[t.Key]; !ok {
				index[t.Key] = len(titles)
				titles = append(titles, t)
			}
		}
	}
	wire, err := i.titles(r, viewer, token, titles)
	if err != nil {
		fail(w, err, r)
		return
	}
	for _, row := range page.Rows {
		if row.Hidden || len(row.Items) == 0 {
			continue
		}
		items := make([]object, 0, len(row.Items))
		for _, t := range row.Items {
			title := wire[index[t.Key]]
			items = append(items, object{"id": title["id"], "kind": "title", "title": title, "receiptToken": ""})
		}
		rows = append(rows, layoutRowWire(row, items))
	}
	id := ids.RatingKeyGUID(k)
	varyLanguage(w)
	cache(w, r, object{
		"collection": object{"id": id, "kind": "collection", "name": page.Collection.Title, "summary": page.Collection.Summary},
		"rows":       rows,
		"seeAll":     object{"href": "/vela/v0/collections/" + url.PathEscape(id)},
	})
}

// layoutRowWire is a collection page row in the same Row shape as Home rows:
// flat presentation fields, a receipt token and a finished continuation (a
// page row carries every item it shows).
func layoutRowWire(row frontend.HomeRow, items []object) object {
	p := row.Present
	wire := object{"id": row.RowID, "name": row.Title, "receiptToken": "", "items": items, "continuation": "exhausted"}
	if p.Numbered {
		wire["presentation"] = "ranked"
	}
	if p.Layout != "" {
		wire["layout"] = p.Layout
	}
	if p.Card != "" {
		wire["card"] = p.Card
	}
	if p.Role != "" {
		wire["role"] = p.Role
	} else if len(row.Items) > 0 {
		wire["role"] = titleRole(row.Items[0])
	}
	if p.Personal {
		wire["personal"] = true
	}
	if p.Experience != "" {
		wire["experience"] = p.Experience
	}
	return wire
}
