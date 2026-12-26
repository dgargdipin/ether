package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"

	protocol "github.com/braedonsaunders/ether/internal/conform/plex"
)

// These exact full-response pairs were independently observed in self-runs
// of main 6079a1d9 and Prism e59a29a5. The only changes swap fixture movies
// 027 and 031 between the two named Because You Watched shelves. Full-body
// signatures ensure unrelated changes on the same route are never hidden.
//
//go:embed baseline_nondeterminism.json
var baselineNondeterminism []byte

type baselineNoise struct {
	Viewer string            `json:"viewer"`
	Client string            `json:"client"`
	JSON   bool              `json:"json"`
	Path   string            `json:"path"`
	Rows   []string          `json:"rows"`
	First  responseSignature `json:"first"`
	Second responseSignature `json:"second"`
}

func baselineNondeterministic(a, b capture) (bool, error) {
	if a.viewer != "owner" {
		return false, nil
	}
	var entries []baselineNoise
	if err := json.Unmarshal(baselineNondeterminism, &entries); err != nil {
		return false, fmt.Errorf("invalid baseline nondeterminism: %w", err)
	}
	for _, e := range entries {
		if e.Viewer != a.viewer || e.Client != a.client || e.JSON != a.json || e.Path != a.path {
			continue
		}
		x, y := signature(a.response), signature(b.response)
		if ((x == e.First && y == e.Second) || (x == e.Second && y == e.First)) && sameHeadersButLength(a, b) {
			return true, nil
		}
	}
	return false, nil
}

type responseSignature struct {
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	SHA256      string `json:"sha256"`
}

func signature(r protocol.Response) responseSignature {
	sum := sha256.Sum256(r.Body)
	return responseSignature{r.Status, r.Headers.Get("Content-Type"), hex.EncodeToString(sum[:])}
}

// A swapped body can also change Content-Length. All other normalized headers
// must match, and both lengths must describe their body.
func sameHeadersButLength(a, b capture) bool {
	x, y := normalizeHeaders(a.response.Headers), normalizeHeaders(b.response.Headers)
	for _, item := range []struct {
		h    map[string][]string
		size int
	}{{x, len(a.response.Body)}, {y, len(b.response.Body)}} {
		for _, key := range []string{"Content-Length", "X-Plex-Content-Original-Length"} {
			if values, ok := item.h[key]; ok {
				if len(values) != 1 || values[0] != strconv.Itoa(item.size) {
					return false
				}
				delete(item.h, key)
			}
		}
	}
	return reflect.DeepEqual(x, y)
}
