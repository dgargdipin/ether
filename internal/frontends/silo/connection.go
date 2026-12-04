package silo

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

const (
	playbackProbePath = "/api/v2/playback/bandwidth-probe"
	probePreference   = "silo.playback.probe"
	probeMaxBytes     = 1_000_000_000
	probeWindow       = 10 * time.Minute
	probeMaxAge       = 7 * 24 * time.Hour
	siloProblemPrefix = "https://siloserver.org/docs/api/v2/problems/"
)

type probeReading struct {
	Kbps       int       `json:"kbps"`
	LowerBound bool      `json:"lower_bound"`
	MeasuredAt time.Time `json:"measured_at"`
	Transport  string    `json:"transport"`
}

type storedProbe struct {
	probeReading
	Path string `json:"path"`
}

func (i *instance) probePath(r *http.Request) (label, key string) {
	ctx := i.identityContext(r)
	ip, ok := frontend.ClientIP(ctx)
	if !ok || ip.IsUnspecified() {
		return "remote", ""
	}
	var home []string
	if i.host.HostConfig != nil {
		home = i.host.HostConfig().Server.HomeNetworks
	}
	label = "remote"
	ip = ip.Unmap().WithZone("")
	if clientnet.PlaybackLAN(ip, home) {
		label = "local"
	}
	if ip.Is6() {
		ip = netip.PrefixFrom(ip, 64).Masked().Addr()
	}
	if len(i.host.ConnectionKey) == 0 {
		return label, ""
	}
	mac := hmac.New(sha256.New, i.host.ConnectionKey)
	mac.Write(ip.AsSlice())
	return label, hex.EncodeToString(mac.Sum(nil))
}

func (i *instance) playbackConnection(w http.ResponseWriter, r *http.Request) {
	resolve := i.deviceViewer
	if device(r).ID == "" {
		resolve = i.viewer
	}
	v, _, err := resolve(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	label, key := i.probePath(r)
	body := map[string]any{"connection": label, "learned_limit": nil}
	if i.host.Preferences != nil && key != "" && device(r).ID != "" {
		raw, err := i.host.Preferences.Get(r.Context(), v, probeDeviceKey(r), probePreference)
		var probe storedProbe
		switch {
		case errors.Is(err, frontend.ErrPreferencesNotFound):
		case err != nil || json.Unmarshal(raw, &probe) != nil:
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		case probe.Path == key && time.Since(probe.MeasuredAt) < probeMaxAge:
			body["probe"] = probe.probeReading
			body["auto_budget_kbps"] = probeBudget(probe.Kbps)
		}
	}
	reply(w, http.StatusOK, body)
}

func probeDeviceKey(r *http.Request) string {
	sum := sha256.Sum256([]byte(device(r).ID))
	return "probe:" + hex.EncodeToString(sum[:])
}

func probeBudget(kbps int) int { return kbps * 4 / 5 }

func (i *instance) reportProbe(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.deviceViewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if i.host.Preferences == nil {
		unsupported(w, "Playback speed observations are unavailable.")
		return
	}
	var body struct {
		probeReading
		Bytes      int64 `json:"bytes"`
		DurationMS int   `json:"duration_ms"`
	}
	if decode(r, &body) != nil || body.Kbps < 100 || body.Kbps > 1_000_000 ||
		body.Bytes < 1 || body.Bytes > probeMaxBytes || body.DurationMS < 1 || body.DurationMS > 60_000 ||
		!validProbeTransport(body.Transport) {
		invalidProbe(w, "Invalid bandwidth measurement.")
		return
	}
	_, key := i.probePath(r)
	if key == "" {
		problem(w, http.StatusServiceUnavailable, siloProblemPrefix+"dependency_unavailable", "Unavailable", "The request's network path could not be determined.")
		return
	}
	body.MeasuredAt = time.Now().UTC()
	encoded, err := json.Marshal(storedProbe{probeReading: body.probeReading, Path: key})
	if err != nil || i.host.Preferences.Put(r.Context(), v, probeDeviceKey(r), probePreference, encoded) != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func validProbeTransport(s string) bool {
	switch s {
	case "wifi", "ethernet", "cellular", "other":
		return true
	default:
		return false
	}
}

func invalidProbe(w http.ResponseWriter, detail string) {
	problem(w, http.StatusUnprocessableEntity, siloProblemPrefix+"validation_failed", "Validation failed", detail)
}

func (i *instance) bandwidthProbe(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	query := r.URL.Query()
	size := 1_000_000
	if raw := query.Get("size"); raw != "" {
		size, err = strconv.Atoi(raw)
		if err != nil || size < 1 || size > probeMaxBytes {
			invalidProbe(w, "Size must be between 1 and 1000000000 bytes.")
			return
		}
	}
	if raw := query.Get("media_path"); raw != "" {
		if _, err := strconv.ParseBool(raw); err != nil {
			invalidProbe(w, "media_path must be a boolean.")
			return
		}
	}
	switch query.Get("media_transport") {
	case "", "regular":
	case "direct":
		unsupported(w, "Silo direct transport is unavailable on Ether.")
		return
	default:
		invalidProbe(w, "media_transport must be regular or direct.")
		return
	}
	now := time.Now()
	window, retry := i.acquireProbe(v.ID, size, now)
	if retry != 0 {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retry.Round(time.Second)/time.Second))))
		problem(w, http.StatusTooManyRequests, siloProblemPrefix+"rate_limited", "Too many requests", "This connection has reached the bandwidth probe limit.")
		return
	}
	defer func() { i.releaseProbe(v.ID, size, window) }()

	control := http.NewResponseController(w)
	if control.SetWriteDeadline(time.Now().Add(time.Minute)) == nil {
		defer control.SetWriteDeadline(time.Time{})
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(size))
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.WriteHeader(http.StatusOK)
	// Stream fresh, incompressible bytes with constant memory, including for
	// the large client requests that stop reading as soon as they have a sample.
	chunk := make([]byte, 64*1024)
	for size > 0 && r.Context().Err() == nil {
		buf := chunk[:min(len(chunk), size)]
		if _, err := io.ReadFull(rand.Reader, buf); err != nil {
			return
		}
		n, err := w.Write(buf)
		size -= n
		if err != nil || n != len(buf) {
			return
		}
	}
}

type probeQuota struct {
	active int
	bytes  int64
	window time.Time
}

func (i *instance) acquireProbe(viewer int64, size int, now time.Time) (time.Time, time.Duration) {
	i.probeMu.Lock()
	defer i.probeMu.Unlock()
	if i.activeProbes >= 4 || i.viewerProbes[viewer].active >= 2 {
		return time.Time{}, 5 * time.Second
	}
	if i.viewerProbes == nil {
		i.viewerProbes = make(map[int64]probeQuota)
	}
	if now.After(i.nextProbeSweep) {
		for id, quota := range i.viewerProbes {
			if quota.active == 0 && !now.Before(quota.window) {
				delete(i.viewerProbes, id)
			}
		}
		i.nextProbeSweep = now.Add(time.Minute)
	}
	quota, exists := i.viewerProbes[viewer]
	if !exists && len(i.viewerProbes) >= 4096 {
		return time.Time{}, time.Minute
	}
	if !now.Before(quota.window) {
		quota.window, quota.bytes = now.Add(probeWindow), 0
	}
	if quota.bytes+int64(size) > 2*int64(probeMaxBytes) {
		return time.Time{}, quota.window.Sub(now)
	}
	quota.active++
	quota.bytes += int64(size)
	i.viewerProbes[viewer] = quota
	i.activeProbes++
	return quota.window, 0
}

func (i *instance) releaseProbe(viewer int64, unsent int, window time.Time) {
	i.probeMu.Lock()
	defer i.probeMu.Unlock()
	quota := i.viewerProbes[viewer]
	quota.active--
	if quota.window.Equal(window) {
		quota.bytes -= int64(unsent)
	}
	i.viewerProbes[viewer] = quota
	i.activeProbes--
}

func (i *instance) connectionRoutes() error {
	for _, e := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{"GET", "/api/v2/playback/connection", i.playbackConnection},
		{"GET", playbackProbePath, i.bandwidthProbe},
		{"POST", playbackProbePath + "/results", i.reportProbe},
	} {
		if err := i.router.Handle(e.method, e.path, e.handler); err != nil {
			return err
		}
	}
	return nil
}
