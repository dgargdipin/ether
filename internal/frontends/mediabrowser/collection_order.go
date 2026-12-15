package mediabrowser

import (
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func boxSetOrder(r *http.Request) frontend.CollectionOrderRequest {
	query := r.URL.Query()
	var sort, direction string
	for key := range query {
		switch strings.ToLower(key) {
		case "sortby":
			sort = query.Get(key)
		case "sortorder":
			direction = query.Get(key)
		}
	}
	field, _, _ := strings.Cut(sort, ",")
	firstDirection, _, _ := strings.Cut(direction, ",")
	desc := strings.EqualFold(firstDirection, "descending")
	switch strings.ToLower(field) {
	case "sortname", "name":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderAlphabetical, Reverse: desc}
	case "datecreated", "premieredate":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderNewest, Reverse: !desc}
	case "datemodified", "dateupdated":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderUpdated, Reverse: !desc}
	case "childcount":
		return frontend.CollectionOrderRequest{Mode: frontend.CollectionOrderSize, Reverse: !desc}
	}
	return frontend.CollectionOrderRequest{}
}
