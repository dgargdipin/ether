package plugins

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/identity"
	qrcode "github.com/skip2/go-qrcode"
)

// SetupPairingChallenge is the plugin's reply to POST pairing.start.
type SetupPairingChallenge struct {
	Code            string    `json:"code"`
	VerificationURL string    `json:"verificationUrl"`
	ExpiresAt       time.Time `json:"expiresAt"`
	Handle          string    `json:"handle"` // Plugin-only value returned to pairing.poll.
	IntervalSeconds int       `json:"intervalSeconds,omitempty"`
}

// SetupPairingResult is the plugin's reply to POST pairing.poll.
type SetupPairingResult struct {
	Status            string `json:"status"` // pending|paired|expired|failed
	Detail            string `json:"detail,omitempty"`
	RetryAfterSeconds int    `json:"retryAfterSeconds,omitempty"`
}

// SetupPairingSession is the public challenge plus Ether's sealed poll ticket.
type SetupPairingSession struct {
	Code            string    `json:"code"`
	VerificationURL string    `json:"verificationUrl"`
	ExpiresAt       time.Time `json:"expiresAt"`
	ExpiresInMs     int64     `json:"expiresInMs"`
	IntervalSeconds int       `json:"intervalSeconds,omitempty"`
	QR              string    `json:"qr"`
	Ticket          string    `json:"ticket"`
}

type setupPairingTicket struct {
	Handle    string    `json:"handle"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type setupPairingCallKey struct{}

func validSetupPairingRoute(step, route string) bool {
	tail, ok := strings.CutPrefix(route, "/ether/v1/setup/"+step+"/")
	return ok && keyRe.MatchString(tail) && tail != "test"
}

func setupPairingContext(record Record, step SetupStep) []string {
	return []string{"plugins_setup", "pairing", record.ID, record.Version,
		record.InstalledAt.Format(time.RFC3339Nano), step.Key, step.Pairing.Start, step.Pairing.Poll}
}

func (m *Manager) setupPairingStep(ctx context.Context, plugin, key string) (Record, SetupStep, error) {
	record, err := m.Get(ctx, plugin)
	if err != nil {
		return Record{}, SetupStep{}, err
	}
	step, ok := setupStepOf(record, key)
	if !ok || step.Pairing == nil || step.Pairing.Adapter != "" || !record.Enabled || m.store.sealer == nil {
		return Record{}, SetupStep{}, fmt.Errorf("%w: device pairing is unavailable", ErrUnavailable)
	}
	return record, step, nil
}

func (m *Manager) StartSetupPairing(ctx context.Context, plugin, key, locale string) (SetupPairingSession, error) {
	var session SetupPairingSession
	record, step, err := m.setupPairingStep(ctx, plugin, key)
	if err != nil {
		return session, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var challenge SetupPairingChallenge
	if err := m.callSetupPairing(callCtx, plugin, locale, step.Pairing.Start, map[string]string{"step": key}, &challenge); err != nil {
		return session, err
	}
	target, err := url.Parse(challenge.VerificationURL)
	if err != nil || len(challenge.VerificationURL) > 1024 ||
		strings.ContainsAny(challenge.VerificationURL, "\\") || strings.ContainsFunc(challenge.VerificationURL, unicode.IsSpace) ||
		(target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" || target.User != nil {
		return session, fmt.Errorf("invalid pairing verification URL")
	}
	code := strings.TrimSpace(challenge.Code)
	remaining := challenge.ExpiresAt.Sub(m.store.now())
	if len(code) == 0 || len(code) > 128 || strings.ContainsFunc(code, unicode.IsControl) ||
		strings.TrimSpace(challenge.Handle) == "" || len(challenge.Handle) > 4096 ||
		remaining <= 0 || remaining > 24*time.Hour ||
		challenge.IntervalSeconds < 0 || challenge.IntervalSeconds > 3600 {
		return session, fmt.Errorf("invalid pairing challenge")
	}
	png, err := qrcode.Encode(target.String(), qrcode.Medium, 256)
	if err != nil {
		return session, err
	}
	payload, err := json.Marshal(setupPairingTicket{Handle: challenge.Handle, ExpiresAt: challenge.ExpiresAt})
	if err != nil {
		return session, err
	}
	ticket, err := m.store.sealer.SealField(string(payload), setupPairingContext(record, step)...)
	if err != nil {
		return session, err
	}
	return SetupPairingSession{
		Code:            code,
		VerificationURL: target.String(),
		ExpiresAt:       challenge.ExpiresAt,
		ExpiresInMs:     challenge.ExpiresAt.Sub(m.store.now()).Milliseconds(),
		IntervalSeconds: challenge.IntervalSeconds,
		QR:              "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
		Ticket:          ticket,
	}, nil
}

func (m *Manager) PollSetupPairing(ctx context.Context, plugin, key, locale, ticket string) (SetupPairingResult, error) {
	var result SetupPairingResult
	record, step, err := m.setupPairingStep(ctx, plugin, key)
	if err != nil {
		return result, err
	}
	expired := SetupPairingResult{Status: "expired"}
	if len(ticket) > 32768 || !config.IsSealed(ticket) {
		return expired, nil
	}
	plain, legacy, err := m.store.sealer.OpenField(ticket, setupPairingContext(record, step)...)
	var payload setupPairingTicket
	if err != nil || legacy || json.Unmarshal([]byte(plain), &payload) != nil || !payload.ExpiresAt.After(m.store.now()) {
		return expired, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, min(20*time.Second, payload.ExpiresAt.Sub(m.store.now())))
	defer cancel()
	err = m.callSetupPairing(callCtx, plugin, locale, step.Pairing.Poll, map[string]string{
		"step": key, "handle": payload.Handle,
	}, &result)
	if !payload.ExpiresAt.After(m.store.now()) {
		return expired, nil
	}
	if err != nil {
		return result, err
	}
	switch result.Status {
	case "pending", "paired", "expired", "failed":
	default:
		return result, fmt.Errorf("invalid pairing status")
	}
	if result.RetryAfterSeconds < 0 || result.RetryAfterSeconds > 3600 || len(result.Detail) > 1024 {
		return result, fmt.Errorf("invalid pairing status detail or delay")
	}
	result.Detail = m.store.redactKnown(ctx, plugin, strings.ReplaceAll(result.Detail, payload.Handle, "[redacted]"))
	if result.Status == "paired" {
		err = m.recordSetupResult(ctx, record, key, SetupOK, result.Detail)
	}
	return result, err
}

func (m *Manager) callSetupPairing(ctx context.Context, plugin, locale, path string, fields map[string]string, result any) error {
	body, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, setupPairingCallKey{}, true)
	response, err := m.Call(ctx, plugin, Request{Method: "POST", Path: path, Locale: locale, Body: body})
	if err != nil {
		return err
	}
	if response.Status < 200 || response.Status >= 300 || json.Unmarshal(response.Body, result) != nil {
		return fmt.Errorf("invalid pairing reply")
	}
	return nil
}

// CompleteAdapterSetupPairing records success only for a live pairing grant
// on the surface declared by the installed step.
func (m *Manager) CompleteAdapterSetupPairing(ctx context.Context, plugin, key string, viewerID int64) (bool, error) {
	record, err := m.Get(ctx, plugin)
	if err != nil {
		return false, err
	}
	step, ok := setupStepOf(record, key)
	if !ok || step.Pairing == nil || step.Pairing.Adapter == "" || !record.Enabled {
		return false, ErrUnavailable
	}
	surface := "plugin:" + record.ID + ":" + step.Pairing.Adapter
	paired, err := identity.HasAdapterPairing(ctx, m.store.db, surface, viewerID, m.store.now())
	if err != nil || !paired {
		return false, err
	}
	if err := m.recordSetupResult(ctx, record, key, SetupOK, ""); err != nil {
		return false, err
	}
	return true, nil
}
