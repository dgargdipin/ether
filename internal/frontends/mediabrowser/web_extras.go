package mediabrowser

import (
	"bytes"
	_ "embed"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// webExtrasJS sends the served Jellyfin Web's server-admin routes to the
// Ether console (see the file's header).
//
//go:embed web_extras.js
var webExtrasJS []byte

const webExtrasScriptTag = `<script src="ether-extras.js" defer></script>`

var jellyfinMainScript = regexp.MustCompile(`(?i)<script(?:\s+[^<>]*?)?\s+src="main\.jellyfin\.bundle\.js(?:\?[^"<>]*)?"[^<>]*>\s*</script>`)

// withWebExtras loads Ether's extras script in the served Jellyfin Web
// page. A page that does not look like the Jellyfin Web index Ether
// expects (the Jellyfin title and main bundle with an unambiguous head) is left as it is.
func withWebExtras(page []byte) []byte {
	if bytes.Contains(page, []byte("ether-extras.js")) || len(jellyfinMainScript.FindAllIndex(page, 2)) != 1 {
		return page
	}
	lower := bytes.ToLower(page)
	if bytes.Count(lower, []byte("<head>")) != 1 || bytes.Count(lower, []byte("</head>")) != 1 {
		return page
	}
	i := bytes.Index(lower, []byte("</head>"))
	head := bytes.Index(lower, []byte("<head>"))
	if head >= i || !bytes.Contains(lower[head:i], []byte("<title>jellyfin</title>")) || bytes.Contains(lower[head:i], []byte("<base")) {
		return page
	}
	out := make([]byte, 0, len(page)+len(webExtrasScriptTag))
	out = append(out, page[:i]...)
	out = append(out, webExtrasScriptTag...)
	return append(out, page[i:]...)
}

func serveWebExtrasJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "ether-extras.js", time.Time{}, bytes.NewReader(webExtrasJS))
}

// webExtras answers GET /Ether/WebExtras for the extras script. Only the
// owner gets the console address: the admin pages it opens are theirs.
func (i *instance) webExtras(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if !v.IsOwner || v.Delegated || frontend.IsAPIKeyCredential(token) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	out := map[string]string{}
	if i.host.ViewerPortalURL != nil {
		if portal, err := i.host.ViewerPortalURL(r.Context(), r); err == nil {
			if console := consoleBase(portal); console != "" {
				out["console"] = console
			}
		}
	}
	jsonReply(w, out)
}

// consoleBase turns the viewer page address (…/ether/me) into the owner
// console's (…/ether).
func consoleBase(portal string) string {
	u, err := url.Parse(strings.TrimSpace(portal))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(p, "/ether/me") {
		return ""
	}
	u.Path = strings.TrimSuffix(p, "/me")
	return u.String()
}
