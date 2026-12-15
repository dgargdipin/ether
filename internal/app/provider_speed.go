package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/speedtest"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	store.Register("provider_speed", 1, `
CREATE TABLE provider_speed_results (
    kind TEXT NOT NULL,
    provider_id TEXT NOT NULL,
    completed_at BIGINT NOT NULL,
    result TEXT NOT NULL,
    PRIMARY KEY(kind,provider_id)
);
`)
	store.Register("provider_speed", 2, `
ALTER TABLE provider_speed_results ADD COLUMN revision TEXT NOT NULL DEFAULT '';
ALTER TABLE provider_speed_results ADD COLUMN measurement_at BIGINT;
ALTER TABLE provider_speed_results ADD COLUMN measurement TEXT;
`)
}

func (a *App) testProviderSpeed(ctx context.Context, kind, id string) speedtest.Result {
	r := speedtest.Result{Status: "unavailable"}
	settings := providerSpeedSettingsFor(a.cfg.Get(), kind, id)
	if settings == (providerSpeedSettings{}) {
		return r
	}
	revision := a.speedRevision(settings)
	key := [2]string{kind, id}
	if _, loaded := a.providerSpeedRuns.LoadOrStore(key, struct{}{}); loaded {
		r.Status = "already_running"
		return r
	}
	defer a.providerSpeedRuns.Delete(key)
	ctx, cancel := context.WithTimeout(ctx, 16*time.Second)
	defer cancel()
	playing, active := a.providerSpeedPlayback()
	switch kind {
	case "usenet":
		r = a.testUsenetSpeed(ctx, id, active, settings.usenet)
	case "debrid":
		if a.media != nil {
			r = a.media.SpeedTest(ctx, id, active, settings.debrid)
		}
	}
	r.At = time.Now().UTC()
	r.StreamsPlaying = playing
	if r.Status == "ok" {
		r.TypicalMbps, _ = a.playback.ProviderSpeedEvidence()
	}
	if revision != a.speedRevision(providerSpeedSettingsFor(a.cfg.Get(), kind, id)) {
		return speedtest.Result{Status: "unavailable"}
	}
	if ctx.Err() == nil {
		a.saveSpeedResult(ctx, kind, id, revision, r)
	}
	return r
}

// providerSpeedPlayback samples current playback before provider I/O begins.
func (a *App) providerSpeedPlayback() (playing int, active bool) {
	if a.playback == nil {
		return 0, false
	}
	for _, s := range a.playback.Sessions() {
		if s.PreparedOnly {
			continue
		}
		switch core.PlaySessionLiveness(s) {
		case core.SessionLivenessPlaying:
			playing++
			active = true
		case core.SessionLivenessStarting:
			active = true
		}
	}
	return playing, active
}

func (a *App) testUsenetSpeed(ctx context.Context, id string, active bool, expected config.UsenetProvider) speedtest.Result {
	r := speedtest.Result{Status: "unavailable"}
	sampler, ok := a.vault.(interface {
		SpeedSampleKeys(context.Context) ([]vault.Key, error)
	})
	if !ok || a.fetcher == nil {
		return r
	}
	prep, cancel := context.WithTimeout(ctx, 5*time.Second)
	keys, err := sampler.SpeedSampleKeys(prep)
	if err != nil {
		cancel()
		return r
	}
	if len(keys) == 0 {
		cancel()
		r.Status = "empty_vault"
		return r
	}
	type sample struct {
		doc    *nzb.NZB
		posted time.Time
	}
	var samples []sample
	for _, key := range keys {
		if prep.Err() != nil {
			break
		}
		record, err := a.vault.Get(prep, key)
		if err != nil || record.NZB == nil {
			continue
		}
		var posted time.Time
		for _, file := range record.NZB.Files {
			if file != nil && file.Date.After(posted) {
				posted = file.Date
			}
		}
		samples = append(samples, sample{record.NZB, posted})
	}
	cancel()
	if len(samples) == 0 {
		r.Status = "no_readable_nzb"
		return r
	}
	// Prefer older posts within the bounded vault sample, with undated
	// releases last. Availability is always checked against this provider.
	slices.SortStableFunc(samples, func(left, right sample) int {
		switch {
		case left.posted.IsZero() && !right.posted.IsZero():
			return 1
		case right.posted.IsZero() && !left.posted.IsZero():
			return -1
		default:
			return left.posted.Compare(right.posted)
		}
	})
	docs := make([]*nzb.NZB, 0, len(samples))
	for _, sample := range samples {
		docs = append(docs, sample.doc)
	}
	return a.fetcher.SpeedTest(ctx, id, docs, active, expected)
}

type providerSpeedSettings struct {
	usenet config.UsenetProvider
	debrid config.DebridProvider
}

func providerSpeedSettingsFor(cfg *config.Config, kind, id string) providerSpeedSettings {
	if id != "" {
		switch kind {
		case "usenet":
			for _, p := range cfg.Usenet.Providers {
				if p.ID == id && p.Enabled {
					return providerSpeedSettings{usenet: p}
				}
			}
		case "debrid":
			for _, p := range cfg.Debrid.Providers {
				if p.ID == id && p.Enabled {
					return providerSpeedSettings{debrid: p.WithEffectiveBaseURL()}
				}
			}
		}
	}
	return providerSpeedSettings{}
}

func (a *App) speedRevision(settings providerSpeedSettings) string {
	if settings == (providerSpeedSettings{}) {
		return ""
	}
	// Labels and source order do not change a provider's connection.
	settings.usenet.Name, settings.usenet.Priority = "", 0
	settings.debrid.Name, settings.debrid.Priority = "", 0
	settings.debrid.ThroughputMbps = 0
	mac := hmac.New(sha256.New, a.cfg.DerivedKey("provider-speed-revision/v1"))
	// These provider structs contain scalar settings only.
	_ = json.NewEncoder(mac).Encode(struct {
		Usenet config.UsenetProvider
		Debrid config.DebridProvider
	}{settings.usenet, settings.debrid})
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *App) saveSpeedResult(ctx context.Context, kind, id, revision string, r speedtest.Result) {
	if a.db == nil || revision == "" || r.At.IsZero() {
		return
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return
	}
	at := r.At.UnixNano()
	var measurementAt, measurement any
	if r.Status == "ok" {
		measurementAt, measurement = at, string(raw)
	}

	// Compare the two timestamps independently. A delayed success may
	// improve the measurement even after a newer failed attempt was saved.
	_, err = a.db.ExecContext(ctx, `INSERT INTO provider_speed_results
(kind,provider_id,revision,completed_at,result,measurement_at,measurement) VALUES (?,?,?,?,?,?,?)
ON CONFLICT(kind,provider_id) DO UPDATE SET
    revision=excluded.revision,
    completed_at=CASE WHEN provider_speed_results.revision<>excluded.revision
        OR excluded.completed_at>provider_speed_results.completed_at THEN excluded.completed_at ELSE provider_speed_results.completed_at END,
    result=CASE WHEN provider_speed_results.revision<>excluded.revision
        OR excluded.completed_at>provider_speed_results.completed_at THEN excluded.result ELSE provider_speed_results.result END,
    measurement_at=CASE WHEN provider_speed_results.revision<>excluded.revision
        OR provider_speed_results.measurement_at IS NULL
        OR excluded.measurement_at>provider_speed_results.measurement_at THEN excluded.measurement_at ELSE provider_speed_results.measurement_at END,
    measurement=CASE WHEN provider_speed_results.revision<>excluded.revision
        OR provider_speed_results.measurement_at IS NULL
        OR excluded.measurement_at>provider_speed_results.measurement_at THEN excluded.measurement ELSE provider_speed_results.measurement END
WHERE provider_speed_results.revision='' OR provider_speed_results.revision=excluded.revision
    OR excluded.completed_at>provider_speed_results.completed_at`, kind, id, revision, at, string(raw), measurementAt, measurement)
	if err != nil {
		a.log.Log(ctx, slog.LevelWarn, "could not save provider speed test result")
	}
}

// enrichSpeedResult attaches the console node's playback evidence only to
// the result the source node already wrote. It never advances either slot.
func (a *App) enrichSpeedResult(ctx context.Context, kind, id, revision string, original, enriched speedtest.Result) {
	if a.db == nil || revision == "" || original == enriched {
		return
	}
	before, err := json.Marshal(original)
	if err != nil {
		return
	}
	after, err := json.Marshal(enriched)
	if err != nil {
		return
	}
	at := original.At.UnixNano()
	_, err = a.db.ExecContext(ctx, `UPDATE provider_speed_results SET
    result=CASE WHEN completed_at=? AND result=? THEN ? ELSE result END,
    measurement=?
WHERE kind=? AND provider_id=? AND revision=? AND measurement_at=? AND measurement=?`,
		at, string(before), string(after), string(after), kind, id, revision, at, string(before))
	if err != nil {
		a.log.Log(ctx, slog.LevelWarn, "could not enrich provider speed test result")
	}
}

func (a *App) supportProviderSpeed(kind string) map[string]speedtest.Result {
	cfg := a.cfg.Get()
	var ids []string
	if kind == "usenet" {
		for _, p := range cfg.Usenet.Providers {
			ids = append(ids, p.ID)
		}
	} else {
		for _, p := range cfg.Debrid.Providers {
			ids = append(ids, p.ID)
		}
	}
	results := make(map[string]speedtest.Result)
	if a.db == nil {
		return results
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		revision := a.speedRevision(providerSpeedSettingsFor(cfg, kind, id))
		if revision == "" {
			continue
		}
		var raw string
		var result speedtest.Result
		if err := a.db.QueryRowContext(ctx, `SELECT COALESCE(measurement,result) FROM provider_speed_results WHERE kind=? AND provider_id=? AND revision=?`, kind, id, revision).Scan(&raw); err == nil &&
			json.Unmarshal([]byte(raw), &result) == nil {
			results[id] = result
		}
	}
	return results
}

func (a *App) supportUsenetSpeed() (map[string]speedtest.Result, []speedtest.Observation) {
	_, observed := a.playback.ProviderSpeedEvidence()
	return a.supportProviderSpeed("usenet"), observed
}
