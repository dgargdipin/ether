# Vela library jump index

A client can draw an A–Z strip beside a title-sorted library and start the
listing at any letter. The server advertises this with
`features.libraryJump: {"available": true}` in the capabilities document
(including `bootstrap.capabilities`). `protocolVersion` does not change.
When the feature is absent, clients show no strip. Older servers answer
`/jump` with 404 and `from` with 400.

## Jump index (`GET /vela/v0/libraries/{id}/jump`)

The route uses the same authentication and grant checks as
`/libraries/{id}/items`. It accepts that route's `tab`, `sort` and
`direction` parameters, which resolve the same defaults, and the resolved
listing must be title ascending. Requests are refused in these cases:

| Request | Answer |
| --- | --- |
| Any other sort or direction | 400 `unsupported_library_query` |
| Any other parameter: `query`, `kind`, `genre`, `year`, `played`, `favorite`, `collectionId`, `facet.*`, `level`, `from`, `cursor` or `limit` | 400 `unsupported_library_query` |
| A repeated parameter | 400 `unsupported_library_query` |
| An unknown, unpublished or inaccessible library, or an unknown tab | 404 |

```json
{
  "buckets": [
    {"key": "#", "label": "#", "count": 12},
    {"key": "A", "label": "A", "count": 412},
    {"key": "B", "label": "B", "count": 380},
    {"key": "~", "label": "…", "count": 3}
  ],
  "total": 807
}
```

| Field | Meaning |
| --- | --- |
| `buckets` | Buckets in listing order: `#`, `A` to `Z`, then `~`. Empty buckets are left out. |
| `buckets[].key` | The value to send as `from` on `/items`. |
| `buckets[].label` | Text to show. `~` is labelled `…`. |
| `buckets[].count` | Titles in the bucket. |
| `total` | Sum of the counts. |

A bucket's first title is at the sum of the counts before it. Clients work
out start offsets by adding up counts.

### Buckets and collation

Buckets follow the listing's title order. That order uses the server's
stored sort title, compared byte-wise:

- **Explicit sort title.** If the metadata has one, it is used. It is
  lower-cased, with accents folded and digits encoded as described below.
  Its articles and punctuation are kept.
- **Otherwise, the display title.**
  - It is lower-cased, and invisible format characters are removed.
  - Leading characters that are not letters or digits are skipped (`#Alive`
    sorts as `alive`).
  - One leading English article (`the`, `a`, `an`) is dropped.
  - Latin accents and ligatures are folded to ASCII (`Élite` as `elite`,
    `Æon` as `aeon`, `Øresund` as `oresund`).
  - Runs of digits are encoded so that numbers sort by value (`2 Fast`
    before `10 Cloverfield`).

| Key | Sort titles |
| --- | --- |
| `#` | Before `a`: titles that start with a digit, any other character below `a`, and an empty sort title. |
| `A`–`Z` | Starting with that letter. |
| `~` | From `{` onwards: non-Latin scripts (for example Japanese, Greek or Cyrillic titles), titles made only of symbols or emoji (which keep them as their sort title), and anything else after `z`. |

Because `~` is kept, the counts add up to the whole listing.

### Cost, freshness and empty answers

The counts come from one read of the server's maintained title tally. The
same read checks a small, fixed window of pending changes and exceptions,
such as future releases. It never counts the library or starts a count in
the background.

A `200` with no buckets (`"buckets": [], "total": 0`) means "not ready or not
applicable". Clients then show no strip and may ask again later. This answer
is given when:

- the library is empty;
- the library is not a whole catalogue library. This covers plugin
  libraries, libraries filled from an integration or a list source,
  local-folder libraries, collection libraries, libraries with their own
  rules or a hide default, and built-in libraries with library-scoped hide
  rules;
- the tab has filters or lists at a `level`;
- the viewer's view is restricted. This covers a rating limit, sharing
  restrictions, household genre or keyword exclusions, and viewer rules;
- the tally cannot answer within its fixed budget, for example during a
  large import or when there are many future releases. Asking again later
  may give buckets.

A viewer with a rating limit gets no buckets for every library id, known or
not: the route does not look the library up for that viewer. `sort` and
`direction` are still checked, and anything other than title ascending
returns 400.

## Starting a listing at a bucket (`from` on `/libraries/{id}/items`)

`from=<key>` starts a title-ascending listing at a jump index bucket:

- `#` starts at the beginning of the list;
- a letter starts at the first sort title at or after that letter;
- `~` starts at the first sort title after `z`.

`from` is accepted only on an unfiltered, title-ascending listing, and only
where the jump index can count: for a library and viewer that get no
buckets for the reasons above (other than an empty library or a tally that
cannot answer yet), `from` is refused. It is refused with HTTP 400
`unsupported_library_query` in these cases:

- any of `query`, `kind`, `genre`, `year`, `played`, `favorite`, `facet.*`,
  `collectionId` or `level`, or a tab with filters;
- a plugin, owned, collection, list-sourced or rule-restricted library, or a
  restricted viewer, as listed above;
- another sort or direction;
- a key other than `#`, `A` to `Z` or `~` (keys are upper case);
- a repeated `from`;
- a listing the server cannot read within a fixed window of its indexes.
  The server refuses rather than walking the library. As with `/jump`, a
  rating-limited viewer's `from` request does not look up the library id.

The start is a position in the sort order, not an offset. Titles added or
removed before the bucket do not move it.

- **Paging:** send the same parameters, including `from`, with each
  `nextCursor`. A cursor is bound to its `from`, `#` included. Replaying it
  without `from`, or with a different one, returns 409 `cursor_expired`.
- **The 10,000-title limit:** the listing's limit counts from the bucket. A
  `from` listing ends (no `nextCursor`) once the next page would start past
  10,000 titles from the bucket. Jump to a later bucket to go further.
- **`total`:** on a `from` read, `total` (when present) is the number of
  titles from the bucket's start to the end of the listing, not the whole
  library. To keep a whole-library position, add the bucket's start offset
  from the jump index.
