package newznab

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type searchArrivalKey struct{}

// SearchWith delivers complete items while the HTTP body is still arriving.
// Cache/backend answers use the same callback; each ID is emitted once even
// when fallback queries overlap. The cache only receives complete responses.
func (c *Client) SearchWith(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if arrived == nil {
		return c.Search(ctx, req)
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	emit := func(rs []core.Release) {
		rs = c.bindReleases(rs)
		mu.Lock()
		defer mu.Unlock()
		var batch []core.Release
		for _, r := range rs {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			// Feed results of a torrent indexer are torrents even with only
			// a .torrent link; backends (built-in sites, Stremio addons)
			// label each result themselves, Usenet and HTTP streams included.
			if cfg := c.Config(); cfg.IsTorrent() && !cfg.UsesBackend() {
				r.Protocol = core.ProtocolTorrent
			}
			batch = append(batch, r)
		}
		if len(batch) > 0 {
			arrived(batch)
		}
	}
	results, err := c.Search(context.WithValue(ctx, searchArrivalKey{}, emit), req)
	if err == nil {
		emit(results)
	}
	return results, err
}

func (c *Client) getSearchStream(ctx context.Context, rawURL string, emit func([]core.Release), id config.Identity) ([]core.Release, error) {
	ctx = c.withQuotaEndpoint(ctx)
	forward := emit
	firstOrigins := make(map[string]string)
	emit = func(rs []core.Release) {
		// Each parsed batch counts before it is filtered or forwarded,
		// also when the response then fails.
		core.NotePrivate(ctx, rs)
		forward(c.bindFeedBatch(rs, firstOrigins))
	}
	hctx, releaseHost, err := c.acquireHost(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	defer releaseHost()
	// Same SSRF guard as Client.get: the streamed search goes to the
	// owner-configured indexer, but redirects away from it must be public.
	req, err := http.NewRequestWithContext(c.trustedCtx(hctx, rawURL), http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, redactURLError(err)
	}
	c.applyIdentity(req, id)
	began := c.now()
	resp, _, err := c.send(c.searchClient(hctx), req, id, "hit")
	if err != nil {
		return nil, redactURLError(err)
	}
	defer resp.Body.Close()
	recordHTTPStatus(hctx, resp.StatusCode)
	retryAfter, applyHint := c.responseRateHeaders(hctx, resp)
	if rateLimitedHTTP(resp, c.now()) {
		return nil, c.throttleResponse(hctx, resp, retryAfter)
	}
	const limit = 20 << 20
	decoded, derr := decodeBody(resp)
	if derr != nil {
		return nil, derr
	}
	lr := &io.LimitedReader{R: decoded, N: limit + 1}
	head := &headCapture{r: lr, max: limitObservationBytes}
	if resp.StatusCode != http.StatusOK {
		body, rerr := io.ReadAll(head)
		if rerr != nil {
			return nil, rerr
		}
		if lr.N <= 0 {
			return nil, fmt.Errorf("newznab: response exceeds %d bytes", limit)
		}
		c.noteResponseLimits(hctx, req, resp, head.buf)
		_, parseErr := parseFeed(body, c.Name())
		return nil, c.responseRefusal(hctx, resp, retryAfter, parseErr)
	}
	br := bufio.NewReader(head)
	// Sniff without waiting for EOF (XML is the usual Newznab format).
	for {
		ch, e := br.Peek(1)
		if e != nil {
			return nil, e
		}
		if ch[0] != ' ' && ch[0] != '\n' && ch[0] != '\r' && ch[0] != '\t' {
			break
		}
		_, _ = br.ReadByte()
	}
	first, _ := br.Peek(1)
	var rs []core.Release
	if first[0] == '<' {
		rs, err = parseXMLStream(br, c.Name(), emit)
	} else if first[0] == '{' || first[0] == '[' {
		rs, err = parseJSONStream(br, c.Name(), emit)
	} else {
		var body []byte
		body, err = io.ReadAll(br)
		if err == nil {
			rs, err = parseFeed(body, c.Name())
		}
	}
	if lr.N <= 0 {
		return nil, fmt.Errorf("newznab: response exceeds %d bytes", limit)
	}
	c.noteResponseLimits(hctx, req, resp, head.buf)
	if err != nil {
		return nil, c.responseRefusal(hctx, resp, retryAfter, err)
	}
	applyHint()
	c.throttleRecovered(hctx, began)
	return rs, nil
}

// headCapture records up to max bytes of a streamed body so quota learning can
// inspect <newznab:apilimits> without buffering the whole response.
type headCapture struct {
	r   io.Reader
	max int
	buf []byte
}

func (h *headCapture) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if n > 0 && len(h.buf) < h.max {
		take := min(n, h.max-len(h.buf))
		h.buf = append(h.buf, p[:take]...)
	}
	return n, err
}

// The same decoder builds the final slice and publishes each recognized
// item. The RSS envelope can stream while the body is still arriving.
func parseJSONStream(r io.Reader, indexer string, emit func([]core.Release)) ([]core.Release, error) {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	type position uint8
	const (
		root position = iota
		rss
		channel
		items
		item
		arrayEntry
		list
		wrapper
	)
	var out []core.Release
	published := 0
	publish := func() {
		if emit != nil && published < len(out) {
			// Callers may stamp categories or filter the batch in place.
			emit(append([]core.Release(nil), out[published:]...))
			published = len(out)
		}
	}
	skipValue := func() error {
		var ignored json.RawMessage
		return dec.Decode(&ignored)
	}
	// An envelope object takes precedence over sibling result lists when
	// deciding whether the response explicitly represents an empty feed.
	type shape uint8
	const (
		other shape = iota
		object
		emptyFeed
		emptyObject
	)
	var walk func(position, int, bool) (shape, error)
	walk = func(pos position, depth int, early bool) (shape, error) {
		if depth > 64 {
			return other, fmt.Errorf("JSON nesting exceeds limit")
		}
		tok, err := dec.Token()
		if err != nil {
			return other, err
		}
		switch tok {
		case json.Delim('['):
			child := arrayEntry
			if pos == items || pos == item {
				child = item
			}
			empty := true
			for dec.More() {
				if pos == rss || pos == channel {
					if err := skipValue(); err != nil {
						return other, err
					}
					continue
				}
				childShape, err := walk(child, depth+1, early || pos == root)
				if err != nil {
					return other, err
				}
				empty = empty && (pos == root || pos == arrayEntry) && (childShape == emptyFeed || childShape == emptyObject)
			}
			_, err := dec.Token()
			if empty && (pos == root || pos == arrayEntry || pos == items || pos == list) {
				return emptyFeed, err
			}
			return other, err
		case json.Delim('{'):
			var fields map[string]any
			if pos == items || pos == item || pos == arrayEntry {
				fields = make(map[string]any)
			}
			var hasKeys, hasItems, emptyList bool
			var itemShape, channelShape, rssShape shape
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return other, err
				}
				hasKeys = true
				key := k.(string)
				if pos != items && pos != item {
					switch key {
					case "error":
						var value any
						if err := dec.Decode(&value); err != nil {
							return other, err
						}
						return other, jsonFeedError(value)
					case "rss":
						if pos == root || pos == arrayEntry {
							rssShape, err = walk(rss, depth+1, true)
							if err != nil {
								return other, err
							}
							continue
						}
					case "channel":
						if pos == root || pos == rss || pos == arrayEntry || pos == wrapper || pos == list {
							channelShape, err = walk(channel, depth+1, early)
							if err != nil {
								return other, err
							}
							continue
						}
					case "item":
						hasItems = true
						itemShape, err = walk(items, depth+1, early)
						if err != nil {
							return other, err
						}
						continue
					case "items", "releases", "results", "data":
						if pos != channel {
							child := list
							if key == "data" {
								child = wrapper
							}
							childShape, err := walk(child, depth+1, early)
							if err != nil {
								return other, err
							}
							emptyList = emptyList || childShape == emptyFeed
							continue
						}
					}
				}
				if fields == nil {
					if err := skipValue(); err != nil {
						return other, err
					}
					continue
				}
				var value any
				if err := dec.Decode(&value); err != nil {
					return other, err
				}
				fields[key] = value
			}
			if _, err := dec.Token(); err != nil {
				return other, err
			}
			if _, hasTitle := fields["title"]; pos == items || hasTitle {
				out = append(out, decodeJSONItem(fields, indexer))
				if early {
					publish()
				}
				return object, nil
			}
			switch {
			case hasItems:
				if pos != wrapper && pos != list && itemShape == emptyFeed {
					return emptyObject, nil
				}
			case pos == channel:
				// XML-to-JSON converters may omit item on an empty channel.
				return emptyObject, nil
			case pos == rss && !hasKeys:
				return emptyObject, nil
			case pos == root || pos == rss || pos == arrayEntry:
				if channelShape != other {
					return channelShape, nil
				}
				if rssShape != other {
					return rssShape, nil
				}
				if emptyList {
					return emptyObject, nil
				}
			}
			return object, nil
		case nil:
			if pos == items {
				return emptyFeed, nil
			}
		}
		return other, nil
	}

	// Flat JSON objects can mix item arrays and a top-level error. Hold their
	// callbacks until that object is complete.
	rootShape, err := walk(root, 0, false)
	if err != nil {
		if apiErr, ok := err.(*APIError); ok {
			return nil, apiErr
		}
		return nil, fmt.Errorf("newznab: parse JSON response: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("newznab: unexpected data after JSON response")
	}
	if len(out) == 0 && rootShape != emptyFeed && rootShape != emptyObject {
		return nil, fmt.Errorf("newznab: invalid search response")
	}
	publish()
	return out, nil
}

func jsonFeedError(value any) error {
	switch v := value.(type) {
	case map[string]any:
		if attrs, ok := v["@attributes"].(map[string]any); ok {
			v = attrs
		}
		code, _ := strconv.Atoi(asString(v["code"]))
		return documentError(code, asString(v["description"]))
	default:
		return documentError(0, "indexer returned an error")
	}
}
