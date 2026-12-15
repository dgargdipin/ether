package mediabrowser

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

const jellyfinLoginFailure = `(function(){return e.UserId=null,e.AccessToken=null,Promise.resolve()})`

// A temporary outage is not an authentication rejection. Let the connection
// manager finish its callback-based connection flow with the saved token intact.
const etherLoginFailure = `(function(etherLoginError){if(etherLoginError&&401===etherLoginError.status)e.UserId=null,e.AccessToken=null;return Promise.resolve()})`

// Use the same ApiClient authentication header during reconnect as during
// sign-in and normal requests. The pinned web client's separate SDK header
// builder can send a different startup device claim on LG, triggering a 401
// and discarding a valid saved login. Reusing setRequestHeaders preserves both
// the device claim. Use the reconnect record for the token even when the
// cached ApiClient still holds an older record for the same server.
const jellyfinReconnectDeviceHeaders = `headers:(n={},r=p.ud,i=(0,m.XL)({name:s.appName(),version:s.appVersion()},{id:s.deviceId(),name:s.deviceName()},e.AccessToken),(r=C(r))in n?Object.defineProperty(n,r,{value:i,enumerable:!0,configurable:!0,writable:!0}):n[r]=i,n)`
const etherReconnectDeviceHeaders = `headers:(function(){var etherHeaders={},etherClient=Object.create(s._getOrAddApiClient(e,t));etherClient.serverInfo=function(){return e};etherClient.setRequestHeaders(etherHeaders);return etherHeaders})()`
const jellyfinLoginRevision = "ether-login-retry-v3"

func compatibleWebAsset(name string, body []byte) ([]byte, bool) {
	switch name {
	case "main.jellyfin.bundle.js":
		if bytes.Count(body, []byte(jellyfinLoginFailure)) != 1 ||
			bytes.Count(body, []byte(jellyfinReconnectDeviceHeaders)) != 1 {
			return body, false
		}
		body = bytes.Replace(body, []byte(jellyfinLoginFailure), []byte(etherLoginFailure), 1)
		return bytes.Replace(body, []byte(jellyfinReconnectDeviceHeaders), []byte(etherReconnectDeviceHeaders), 1), true
	case "node_modules.jellyfin-apiclient.bundle.js":
		if bytes.Count(body, []byte(jellyfinLoginFailure)) != 1 {
			return body, false
		}
		return bytes.Replace(body, []byte(jellyfinLoginFailure), []byte(etherLoginFailure), 1), true
	case "index.html":
		result := string(body)
		for _, bundle := range []string{"main.jellyfin.bundle.js", "node_modules.jellyfin-apiclient.bundle.js"} {
			result = strings.ReplaceAll(result, bundle+"?", bundle+"?"+jellyfinLoginRevision+"=1&")
		}
		return []byte(result), result != string(body)
	}
	return body, false
}

func serveCompatibleWebAsset(w http.ResponseWriter, r *http.Request, full, name string) bool {
	if name != "node_modules.jellyfin-apiclient.bundle.js" {
		return false
	}
	body, err := os.ReadFile(full)
	if err != nil {
		return false
	}
	patched, changed := compatibleWebAsset(name, body)
	if !changed {
		return false
	}
	serveReconnectedWebAsset(w, r, name, patched)
	return true
}

func serveReconnectedWebAsset(w http.ResponseWriter, r *http.Request, name string, body []byte) {
	sum := sha256.Sum256(body)
	w.Header().Set("ETag", fmt.Sprintf(`"ether-%x"`, sum))
	w.Header().Set("X-Ether-Web-Compat", jellyfinLoginRevision)
	w.Header().Set("Cache-Control", "no-cache")
	// The source artifact's timestamp does not describe transformed content.
	// ServeContent uses the content ETag, not its old Last-Modified value.
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
}
