package vela

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type liveCursor struct {
	Scope, Query, Snapshot string
	Offset                 int
	GuideStart             string             `json:",omitempty"`
	GuideChannel           string             `json:",omitempty"`
	After                  frontend.RatingKey `json:",omitempty"`
	PersonalAfter          frontend.RatingKey `json:",omitempty"`
	CollectionRevision     string             `json:",omitempty"`
	CollectionAfter        frontend.RatingKey `json:",omitempty"`
	MemberAfter            int64              `json:",omitempty"`
	Expires                int64
}

func (i *instance) livePageScope(r *http.Request, v *frontend.Viewer, token string) (string, error) {
	family, err := i.grantScope(r.Context(), token, requestDevice(r))
	if err != nil {
		return "", err
	}
	return hashJSON([]any{i.cursorScope(r, v), family}), nil
}

func (i *instance) readLiveCursor(r *http.Request, scope, query string) (liveCursor, error) {
	c := liveCursor{Scope: scope, Query: query, Expires: cursorExpiry(time.Now())}
	token := r.URL.Query().Get("cursor")
	if token == "" {
		return c, nil
	}
	if len(token) > 4096 {
		return c, frontend.ErrLiveGuideStale
	}
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(b) < i.seal.NonceSize() {
		return c, frontend.ErrLiveGuideStale
	}
	b, err = i.seal.Open(nil, b[:i.seal.NonceSize()], b[i.seal.NonceSize():], []byte("vela-live"))
	if err != nil || json.Unmarshal(b, &c) != nil || c.Scope != scope || c.Query != query || c.Expires <= time.Now().Unix() || c.Offset <= 0 || c.Snapshot == "" {
		return c, frontend.ErrLiveGuideStale
	}
	return c, nil
}

// boundedNextOffset advances by the number of consumed results. The maximum
// is exclusive, matching the first offset the endpoint cannot serve.
func boundedNextOffset(offset, consumed, maximum int) (int, bool) {
	if offset < 0 || offset >= maximum || consumed <= 0 || consumed >= maximum-offset {
		return 0, false
	}
	return offset + consumed, true
}

func (i *instance) nextLiveCursor(c liveCursor, offset int, snapshot string) (string, error) {
	c.Offset, c.Snapshot = offset, snapshot
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	nonce, err := i.cursorNonce("vela-live", b)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(i.seal.Seal(nonce, nonce, b, []byte("vela-live"))), nil
}
