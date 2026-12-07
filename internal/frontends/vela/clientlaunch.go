package vela

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func (i *instance) launchClient(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	viewer, _, err := i.viewer(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	k, err := key(r)
	if err != nil {
		problem(w, 404, "not-found", "not_found")
		return
	}
	if i.host.ClientLaunch == nil {
		problem(w, 409, "conflict", "not_launchable")
		return
	}
	var body frontend.ClientLaunchRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	err = decoder.Decode(&body)
	if err == nil {
		var trailing any
		if decoder.Decode(&trailing) != io.EOF {
			err = errors.New("trailing launch data")
		}
	}
	if (err != nil && !errors.Is(err, io.EOF)) ||
		!clientnet.ValidClientLaunchParent(body.ParentOrigin) ||
		(body.ParentOrigin != "" && r.Header.Get("Origin") != body.ParentOrigin) {
		problem(w, 400, "request", "invalid_parent_origin")
		return
	}
	if body.Intent == "" {
		body.Intent = frontend.LaunchPlay
	}
	if body.Intent != frontend.LaunchPlay && body.Intent != frontend.LaunchPrefetch {
		problem(w, 400, "request", "invalid_launch_intent")
		return
	}
	if body.Retry != nil && body.Intent != frontend.LaunchPlay {
		problem(w, 400, "request", "invalid_launch_retry")
		return
	}
	device := requestDevice(r)
	body.DeviceID = device.ID
	origin, ok := i.host.Origin(r)
	if !ok {
		problem(w, 400, "request", "invalid_origin")
		return
	}
	detail, err := i.host.Experience.Item(r.Context(), frontend.ItemRequest{Viewer: viewer, Device: device, Key: k})
	if err != nil {
		fail(w, err, r)
		return
	}
	if detail.Unavailable != nil {
		problem(w, 409, "conflict", "not_launchable")
		return
	}
	desc, status, code, message := i.host.ClientLaunch.Launch(r.Context(), viewer, k, ids.RatingKeyGUID(k), origin, body)
	if status != 200 {
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "3")
		}
		if message == "" {
			problem(w, status, "launch", code)
		} else {
			problemMessage(w, status, "launch", code, message)
		}
		return
	}
	send(w, 200, desc)
}
