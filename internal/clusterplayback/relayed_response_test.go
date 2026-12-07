package clusterplayback

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestPeerMuxKeepsOriginalRequest(t *testing.T) {
	r := &Runtime{mux: http.NewServeMux()}
	q := httptest.NewRequest("GET", DeliveryPath, nil)
	r.mux.HandleFunc(DeliveryPath, func(_ http.ResponseWriter, got *http.Request) {
		if got != q {
			t.Fatal("peer mux wrapped its request")
		}
	})
	r.Handler().ServeHTTP(httptest.NewRecorder(), q)
}

func TestRestoredDeliveryRetainsHopHeader(t *testing.T) {
	q := httptest.NewRequest("GET", DeliveryPath, nil)
	q.Header.Set(deliveryOrigin, `{"RemoteAddr":"192.0.2.1:1234","Host":"ether.test","Scheme":"http"}`)
	q.Header.Set(deliveryHop, "1")
	u := &url.URL{Path: "/media"}
	restored, err := restoreOrigin(q, u, u.Path)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Header.Get(deliveryHop) != "1" {
		t.Fatal("restored delivery lost the marker that suppresses provisional reads")
	}
}
