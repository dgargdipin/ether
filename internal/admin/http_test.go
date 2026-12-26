package admin

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCSRFChecksActualBody(t *testing.T) {
	const (
		browse    = "/api/catalog/browse"
		multipart = "multipart/form-data; boundary=example"
		same      = "https://console.example"
	)
	for _, tc := range []struct {
		name, path, body, contentType, origin, header string
		length                                        int64
		want                                          bool
	}{
		{"empty stream", browse, "", "", "", "1", -1, true},
		{"empty without header", browse, "", "", "", "", -1, false},
		{"unknown length without content type", browse, "x", "", "", "1", -1, false},
		{"unknown length with non-JSON content type", browse, "x", "text/plain", "", "1", -1, false},
		{"zero length with non-JSON body", browse, "x", "text/plain", "", "1", 0, false},
		{"positive length with non-JSON body", browse, "x", "text/plain", "", "1", 1, false},
		{"JSON stream", browse, "{}", "application/json; charset=utf-8", "", "1", -1, true},
		{"plugin install", "/api/plugins/install", "file", multipart, same, "1", -1, true},
		{"plugin update", "/api/plugins/example/update", "file", multipart, same, "1", -1, true},
		{"release upload", "/api/releases/nzb", "file", multipart, same, "1", -1, true},
		{"cross-origin upload", "/api/releases/nzb", "file", multipart, "https://other.example", "1", -1, false},
		{"upload without header", "/api/releases/nzb", "file", multipart, same, "", -1, false},
		{"multipart on JSON route", browse, "file", multipart, same, "1", -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, same+tc.path, strings.NewReader(tc.body))
			r.ContentLength = tc.length
			r.Header.Set("Content-Type", tc.contentType)
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("X-Ether-Request", tc.header)
			if got := csrfOK(r); got != tc.want {
				t.Fatalf("csrfOK = %t, want %t", got, tc.want)
			}
			got, err := io.ReadAll(r.Body)
			if err != nil || string(got) != tc.body {
				t.Fatalf("body after CSRF check = %q, %v, want %q", got, err, tc.body)
			}
		})
	}
}
