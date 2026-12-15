package collections

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	nethtml "golang.org/x/net/html"
)

var (
	mdbIMDbLink  = regexp.MustCompile(`^https://www\.imdb\.com/title/(tt[0-9]+)(?:[/?#]|$)`)
	mdbTMDBLink  = regexp.MustCompile(`^https://www\.themoviedb\.org/(?:movie|tv)/([0-9]+)(?:[/?#-]|$)`)
	mdbCardTitle = regexp.MustCompile(`^(.+) \(([0-9]{4})\)$`)
)

// mdbListShareCards follows the public list frontend's card paging on the
// share URL. Require the displayed total before accepting the read as complete.
func (s *Service) mdbListShareCards(ctx context.Context, path string, body []byte, order url.Values, token string) ([]extRef, bool) {
	refs, total := readMDBListCards(body)
	limit := s.bases.MDBListMaxItems
	if limit <= 0 {
		limit = maxMembers
	}
	if total < 0 || total > limit || len(refs) > total {
		return nil, false
	}
	query := url.Values{"append": {"yes"}, "ether_refresh": {token}}
	for _, key := range []string{"sort", "sortorder"} {
		if order.Has(key) {
			query.Set(key, order.Get(key))
		}
	}
	seen := make(map[string]bool, total)
	for page := 1; ; page++ {
		for _, ref := range refs[len(seen):] {
			key := mdbListRefKey(ref)
			if seen[key] {
				return nil, false
			}
			seen[key] = true
		}
		if len(refs) == total {
			return refs, true
		}
		query.Set("q_current_page", strconv.Itoa(page))
		rawURL := s.bases.MDBList + path + "?" + query.Encode()
		body, _, err := s.web.do(ctx, http.MethodGet, rawURL, nil, map[string]string{"X-Requested-With": "XMLHttpRequest"}, nil, false)
		if err != nil {
			return nil, false
		}
		more, _ := readMDBListCards(body)
		if len(more) == 0 || len(refs)+len(more) > total {
			return nil, false
		}
		refs = append(refs, more...)
	}
}

func mdbHTMLAttr(node *nethtml.Node, key string) string {
	for _, attr := range node.Attr {
		if attr.Key == key {
			return attr.Val
		}
	}
	return ""
}

func readMDBListCards(body []byte) ([]extRef, int) {
	total := -1
	doc, err := nethtml.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, total
	}
	var refs []extRef
	for node := range doc.Descendants() {
		if mdbHTMLAttr(node, "id") == "list-items-count" {
			if count, err := strconv.Atoi(mdbHTMLAttr(node, "data-total")); err == nil {
				total = count
			}
		}
		if mdbHTMLAttr(node, "data-media-id") == "" || !slices.Contains(strings.Fields(mdbHTMLAttr(node, "class")), "card") {
			continue
		}
		ref := extRef{Type: mdbHTMLAttr(node, "data-mediatype")}
		for child := range node.Descendants() {
			href := mdbHTMLAttr(child, "href")
			if match := mdbIMDbLink.FindStringSubmatch(href); match != nil {
				ref.IMDB = match[1]
			}
			if match := mdbTMDBLink.FindStringSubmatch(href); match != nil {
				ref.TMDB, _ = strconv.ParseInt(match[1], 10, 64)
			}
			if slices.Contains(strings.Fields(mdbHTMLAttr(child, "class")), "movie-title") {
				ref.Title = mdbHTMLAttr(child, "title")
				if match := mdbCardTitle.FindStringSubmatch(ref.Title); match != nil {
					ref.Title = match[1]
					ref.Year, _ = strconv.Atoi(match[2])
				}
			}
		}
		if ref.TMDB > 0 || ref.IMDB != "" || ref.Title != "" {
			refs = append(refs, ref)
		}
	}
	return refs, total
}
