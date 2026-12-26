# Vela collection item sorting

`GET /vela/v0/collections/{id}` accepts `sort` and `direction`, using the
same sort IDs as `GET /vela/v0/libraries/{id}/items`. The first response
page has a top-level `browse` object alongside `collection` and `items`.
It supplies the library browse options shape for choosing a sort.

```json
{
  "browse": {
    "sorts": [
      {"id": "server", "directions": ["asc", "desc"]},
      {"id": "title", "directions": ["asc", "desc"]},
      {"id": "lastViewed", "directions": ["asc", "desc"]}
    ],
    "defaultSort": "server",
    "defaultDirection": "asc"
  }
}
```

Read the complete list from the response. It includes `server`, `title`,
`added`, `released`, `year`, `rating`, `duration`, `popularity`, and
`lastViewed`. The default `server` order follows the collection. Sending
`direction=desc` alone reverses that order. `lastViewed` uses the signed-in
viewer's viewing history and places entries with no viewing date last.

Restart from the first page when changing the sort or direction. Send the
same sort and direction with each `nextCursor`. The separate
`/vela/v0/collections/{id}/page` layout route keeps its authored rows. Its
`seeAll.href` opens the sortable collection item list.
