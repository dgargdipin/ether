package tmdb

import (
	"fmt"
	"testing"
)

func TestInvalidPageResponse(t *testing.T) {
	for _, tc := range []struct {
		http int
		body string
		want bool
	}{
		{400, `{"status_code":22,"status_message":"Invalid page"}`, true},
		{400, `{"status_message":"Invalid page: Pages start at 1 and max at 500."}`, true},
		{400, `{"status_code":23,"status_message":"Invalid date"}`, false},
		{400, `{"status_message":"Invalid page size"}`, false},
		{503, `{"status_code":22}`, false},
	} {
		err := fmt.Errorf("read page: %w", parseHTTPError(tc.http, []byte(tc.body)))
		if IsInvalidPage(err) != tc.want {
			t.Errorf("%v: want invalid page %v", err, tc.want)
		}
	}
}
