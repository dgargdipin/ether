// Package httprange classifies requests for progressive and seekable media.
package httprange

import "net/http"

var preconditions = [...]string{
	"If-Match", "If-Unmodified-Since", "If-None-Match", "If-Modified-Since", "If-Range",
}

type Request struct {
	Range      string
	validators http.Header
}

func Classify(h http.Header) Request {
	r := Request{Range: h.Get("Range")}
	for _, name := range preconditions {
		if values := h.Values(name); h.Get(name) != "" {
			if r.validators == nil {
				r.validators = make(http.Header)
			}
			r.validators[name] = values
		}
	}
	return r
}

func (r Request) FromStart() bool {
	return r.Range == "" || r.Range == "bytes=0-"
}

func (r Request) CanStream(method string) bool {
	return method == http.MethodGet && r.FromStart() && len(r.validators) == 0
}

func (r Request) Apply(h http.Header) {
	h.Del("Range")
	if r.Range != "" {
		h.Set("Range", r.Range)
	}
	for _, name := range preconditions {
		h.Del(name)
		for _, value := range r.validators[name] {
			h.Add(name, value)
		}
	}
}
