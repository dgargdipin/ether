package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

var errInvalidStoredSettings = errors.New("invalid stored settings document")

const settingsQuarantineReason = "settings_quarantined"

const (
	settingsRetryLimit       = 7
	settingsRetryInitial     = 15 * time.Second
	settingsRetryMaxDelay    = 5 * time.Minute
	settingsRetryPassTimeout = 200 * time.Millisecond
)

type settingsRetryState struct {
	attempts  int
	nextRetry time.Time
	retryable bool
}

func (s settingsRetryState) due(now time.Time) bool {
	return s.retryable && s.attempts < settingsRetryLimit && !now.Before(s.nextRetry)
}

func (m *Manager) settingsQuarantined(id string) bool {
	_, blocked := m.settingsQuarantine.Load(id)
	return blocked
}

func (m *Manager) requireRuntimeAllowed(man Manifest) error {
	if man.RunsCode() {
		return m.deps.OperatorPolicy.Require(operatorpolicy.PluginCode)
	}
	return nil
}

func (m *Manager) effectiveRecord(r Record) Record {
	if m.requireRuntimeAllowed(r.Manifest) != nil || m.settingsQuarantined(r.ID) {
		r.Enabled = false
	}
	return r
}

// PrepareSettings migrates saved credentials before any runtime or adapter
// can use them. Applications that wire adapters before Start call it first.
func (m *Manager) PrepareSettings(ctx context.Context) error {
	m.settingsPrepareOnce.Do(func() {
		if err := m.store.migrateSourceURLs(ctx); err != nil {
			m.settingsPrepareErr = err
			return
		}
		recs, err := m.store.list(ctx)
		if err != nil {
			m.settingsPrepareErr = err
			return
		}
		for _, r := range recs {
			if err := m.store.migrateSettingsSecrets(ctx, r); err != nil {
				m.settingsQuarantine.Store(r.ID, settingsRetryState{
					nextRetry: m.now().Add(settingsRetryInitial),
					retryable: !errors.Is(err, errInvalidStoredSettings),
				})
				m.store.invalidateHostAccess()
				m.log.Error("plugins: saved settings could not be prepared", "plugin", r.ID, "err", err)
			}
		}
		_, m.settingsPrepareErr = m.store.settingsSnapshot(ctx)
	})
	return m.settingsPrepareErr
}

// retryPluginSettings runs only for quarantined plugins. A cluster invalidation
// can also indicate that the owner repaired a damaged document on another node.
func (m *Manager) retryPluginSettings(ctx context.Context, id string, automatic bool) (Record, bool) {
	return m.retryPluginSettingsWithLock(ctx, id, automatic, automatic)
}

func (m *Manager) retryPluginSettingsWithLock(ctx context.Context, id string, automatic, tryLock bool) (Record, bool) {
	value, blocked := m.settingsQuarantine.Load(id)
	if !blocked || (automatic && !value.(settingsRetryState).due(m.now())) {
		return Record{}, false
	}
	lock := m.notificationLock(id)
	if tryLock {
		// Configure and notification delivery may hold this lock across a plugin call.
		if !lock.TryLock() {
			return Record{}, false
		}
	} else {
		lock.Lock()
	}
	defer lock.Unlock()
	value, blocked = m.settingsQuarantine.Load(id)
	if !blocked || ctx.Err() != nil {
		return Record{}, false
	}
	retry := value.(settingsRetryState)
	if automatic && !retry.due(m.now()) {
		return Record{}, false
	}

	r, err := m.store.record(ctx, id)
	if errors.Is(err, ErrNotFound) {
		m.settingsQuarantine.CompareAndDelete(id, retry)
		return Record{}, false
	}
	if err == nil {
		err = m.store.migrateSettingsSecrets(ctx, r)
	}
	if err == nil {
		return r, m.settingsQuarantine.CompareAndDelete(id, retry)
	}
	next := retry
	switch {
	case errors.Is(err, errInvalidStoredSettings):
		next.retryable = false
		if retry.retryable && m.settingsQuarantine.CompareAndSwap(id, retry, next) {
			m.log.Error("plugins: saved settings are damaged", "plugin", id)
		}
	case automatic && !errors.Is(ctx.Err(), context.Canceled):
		next.attempts++
		if next.attempts < settingsRetryLimit {
			delay := min(settingsRetryInitial<<next.attempts, settingsRetryMaxDelay)
			next.nextRetry = m.now().Add(delay)
		} else {
			next.nextRetry = time.Time{}
		}
		if m.settingsQuarantine.CompareAndSwap(id, retry, next) && next.attempts == settingsRetryLimit {
			m.log.Warn("plugins: automatic settings migration retries exhausted", "plugin", id, "attempts", next.attempts)
		}
	}
	return Record{}, false
}

// ownerSettings reads the committed document for an edit.
func (m *Manager) ownerSettings(ctx context.Context, rec Record) (settingsRow, error) {
	doc, err := m.store.readSettings(ctx, rec.ID)
	if err != nil {
		return settingsRow{}, err
	}
	return m.decodeOwnerSettings(ctx, rec, doc)
}

func (m *Manager) requestOwnerSettings(ctx context.Context, rec Record) (settingsRow, error) {
	docs, err := m.store.settingsSnapshot(ctx)
	if err != nil {
		return settingsRow{}, err
	}
	doc, ok := docs[rec.ID]
	if !ok {
		doc = emptySettingsDocument()
	}
	return m.decodeOwnerSettings(ctx, rec, doc)
}

// A quarantined row still provides its readable portions to the settings form
// so the owner can repair damaged data without seeing raw values.
func (m *Manager) decodeOwnerSettings(ctx context.Context, rec Record, doc settingsDocument) (settingsRow, error) {
	if !m.settingsQuarantined(rec.ID) {
		return doc.decode()
	}
	var row settingsRow
	if json.Unmarshal([]byte(doc.settings), &row.Settings) != nil {
		row.Settings = nil
	}
	if json.Unmarshal([]byte(doc.secrets), &row.Secrets) != nil || row.Secrets == nil {
		row.Secrets = map[string]string{}
	}
	if json.Unmarshal([]byte(doc.strings), &row.Strings) != nil {
		row.Strings = nil
	}
	if json.Valid([]byte(doc.schema)) {
		row.Schema = json.RawMessage(doc.schema)
	} else if rec.Manifest.Ether != nil {
		row.Schema = rec.Manifest.Ether.Settings
		if ref := settingsRef(row.Schema); ref != "" {
			schema, ok := m.store.file(ctx, rec.ID, rec.Version, ref)
			if !ok {
				return settingsRow{}, errInvalidStoredSettings
			}
			row.Schema = schema
		}
		if err := LintSettingsSchema(row.Schema); err != nil {
			return settingsRow{}, errInvalidStoredSettings
		}
	}
	return row, nil
}
