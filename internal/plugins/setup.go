package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// v5: guided-setup step results (spec §8), one row per step the
	// owner has tested or skipped.
	store.Register("plugins", 5, `CREATE TABLE plugins_setup(plugin TEXT NOT NULL,step TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'pending',detail TEXT NOT NULL DEFAULT '',at INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(plugin,step));`)
}

// Setup step statuses stored in plugins_setup.
const (
	SetupPending = "pending"
	SetupOK      = "ok"
	SetupFailed  = "failed"
	SetupSkipped = "skipped"
)

// SetupStepState is the stored result of one setup step.
type SetupStepState struct {
	Step   string    `json:"step"`
	Status string    `json:"status"` // pending|ok|failed|skipped
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

// SetupTestResult is the plugin's answer to a setup test call.
type SetupTestResult struct {
	OK     bool              `json:"ok"`
	Detail string            `json:"detail,omitempty"`
	Fields map[string]string `json:"fields,omitempty"` // settings key -> problem
}

func validateSetup(e *EtherBlock, add func(string, string), label func(string, string, int)) {
	setup := e.Contributes.Setup
	if setup == nil {
		return
	}
	if setup.Intro != "" {
		label("ether.contributes.setup.intro", setup.Intro, 300)
	}
	if setup.Closing != "" {
		label("ether.contributes.setup.closing", setup.Closing, 300)
	}
	steps := setup.Steps
	if len(steps) == 0 {
		add("ether.contributes.setup.steps", "must list at least one step")
	}
	schemaFields := settingsFieldKeys(e.Settings)
	seen := map[string]bool{}
	for i, s := range steps {
		base := fmt.Sprintf("ether.contributes.setup.steps[%d]", i)
		if !keyRe.MatchString(s.Key) || seen[s.Key] {
			add(base+".key", "must be a unique simple key")
		}
		seen[s.Key] = true
		if s.Title != "" {
			label(base+".title", s.Title, 60)
		}
		if s.Title == "" || s.Label != "" {
			label(base+".label", s.Label, 60)
		}
		if s.Body != "" {
			label(base+".body", s.Body, 300)
			if strings.ContainsAny(s.Body, "\r\n") {
				add(base+".body", "must be one short paragraph")
			}
		}
		for _, copy := range []struct{ field, value string }{
			{"testLabel", s.TestLabel}, {"continueLabel", s.ContinueLabel}, {"skipLabel", s.SkipLabel},
			{"actionLabel", s.ActionLabel}, {"linkLabel", s.LinkLabel},
		} {
			if copy.value != "" {
				label(base+"."+copy.field, copy.value, 40)
			}
		}
		for key, help := range s.FieldHelp {
			if !slices.Contains(s.Fields, key) {
				add(base+".fieldHelp."+key, "must name a field collected by this step")
			}
			label(base+".fieldHelp."+key, help, 120)
		}
		if s.Hint != "" && !strings.HasPrefix(s.Hint, "$t:") {
			if msg := LintCopy(s.Hint, 120); msg != "" {
				add(base+".hint", msg)
			}
			if strings.Count(strings.TrimRight(s.Hint, "."), ".") > 0 {
				add(base+".hint", "must be one sentence")
			}
		}
		for j, f := range s.Fields {
			if !keyRe.MatchString(f) {
				add(fmt.Sprintf("%s.fields[%d]", base, j), "must be a settings field key")
			} else if schemaFields != nil && !schemaFields[f] {
				add(fmt.Sprintf("%s.fields[%d]", base, j), "is not a field in the settings schema")
			}
		}
		if s.Test != "" && !strings.HasPrefix(s.Test, "/") {
			add(base+".test", "must be a plugin route starting with /")
		}
		if s.Action != "" {
			if id, ok := strings.CutPrefix(s.Action, "/ether/action/"); !ok || !keyRe.MatchString(id) {
				add(base+".action", "must be /ether/action/ followed by an action key")
			}
		}
		if (s.WaitFor || s.Link != "") && s.Test == "" {
			add(base+".test", "a waiting or linked step needs a test route")
		}
		if s.Link != "" {
			target, err := url.Parse(s.Link)
			if err != nil || !strings.HasPrefix(s.Link, "/") || strings.HasPrefix(s.Link, "//") ||
				target.IsAbs() || target.Host != "" || strings.HasPrefix(target.Path, "//") ||
				strings.ContainsAny(target.Path, "\\\r\n") || strings.Contains(target.Path, "..") ||
				target.Path == "/ether" || strings.HasPrefix(target.Path, "/ether/") {
				add(base+".link", "must be a console route such as /sources")
			}
		}
		if s.Grant != "" && (s.Grant != "folders" || e.Permissions.Folders != "read") {
			add(base+".grant", "folders requires the folders read permission")
		}
		if s.AppToken != "" && !slices.ContainsFunc(e.Contributes.FrontendAdapters, func(adapter FrontendAdapterMeta) bool {
			return adapter.Key == s.AppToken && adapter.Auth != "none_lan"
		}) {
			add(base+".appToken", "must name a frontend adapter that uses an app sign-in")
		}
		if s.Pairing != nil {
			if s.Pairing.Adapter != "" {
				if s.Pairing.Start != "" || s.Pairing.Poll != "" {
					add(base+".pairing", "choose an adapter or plugin pairing routes")
				}
				if !slices.ContainsFunc(e.Contributes.FrontendAdapters, func(adapter FrontendAdapterMeta) bool {
					return adapter.Key == s.Pairing.Adapter && adapter.SupportsPairing()
				}) {
					add(base+".pairing.adapter", "must name this plugin's frontend adapter with pairingPaths")
				}
			} else {
				if !validSetupPairingRoute(s.Key, s.Pairing.Start) {
					add(base+".pairing.start", "must be a route under /ether/v1/setup/<step>/")
				}
				if !validSetupPairingRoute(s.Key, s.Pairing.Poll) || s.Pairing.Poll == s.Pairing.Start {
					add(base+".pairing.poll", "must be a different route under /ether/v1/setup/<step>/")
				}
			}
			if s.Test != "" || s.WaitFor || s.Action != "" || s.Grant != "" || s.AppToken != "" || s.Link != "" {
				add(base+".pairing", "cannot be combined with a test, waitFor, action, grant, appToken, or link")
			}
			if e.Runtime.Kind == "data" {
				add(base+".pairing", "requires a plugin runtime that handles requests")
			}
		}
	}
}

// settingsFieldKeys extracts every "key" string from an inline settings
// schema. A "$ref" schema is resolved at install, so it returns nil
// and field membership is not checked here.
func settingsFieldKeys(raw json.RawMessage) map[string]bool {
	if len(raw) == 0 {
		return map[string]bool{}
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	if obj, ok := doc.(map[string]any); ok {
		if _, isRef := obj["$ref"]; isRef {
			return nil
		}
	}
	out := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch n := v.(type) {
		case map[string]any:
			if k, ok := n["key"].(string); ok {
				out[k] = true
			}
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, child := range n {
				walk(child)
			}
		}
	}
	walk(doc)
	return out
}

func (s *storage) setupState(ctx context.Context, plugin string) ([]SetupStepState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT step,status,detail,at FROM plugins_setup WHERE plugin=? ORDER BY step`, plugin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SetupStepState
	for rows.Next() {
		var st SetupStepState
		var at int64
		if err := rows.Scan(&st.Step, &st.Status, &st.Detail, &at); err != nil {
			return nil, err
		}
		st.At = time.Unix(at, 0).UTC()
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *storage) putSetupState(ctx context.Context, plugin, step, status, detail string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO plugins_setup(plugin,step,status,detail,at) VALUES(?,?,?,?,?)
ON CONFLICT(plugin,step) DO UPDATE SET status=excluded.status,detail=excluded.detail,at=excluded.at`,
		plugin, step, status, detail, s.now().Unix())
	return err
}

// SetupState returns every recorded setup step result for a plugin,
// with unrecorded steps reported as pending, in manifest order.
func (m *Manager) SetupState(ctx context.Context, pluginID string) ([]SetupStepState, error) {
	r, err := m.Get(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	stored, err := m.store.setupState(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	byStep := map[string]SetupStepState{}
	for _, st := range stored {
		byStep[st.Step] = st
	}
	var out []SetupStepState
	if e := r.Manifest.EffectiveEther(); e != nil && e.Contributes.Setup != nil {
		for _, step := range e.Contributes.Setup.Steps {
			if st, ok := byStep[step.Key]; ok {
				out = append(out, st)
			} else {
				out = append(out, SetupStepState{Step: step.Key, Status: SetupPending})
			}
		}
	}
	return out, nil
}

// SetupBlockers lists the required setup steps still holding a plugin
// back: steps that have neither passed nor been skipped by the owner
// (spec §8). Content adapters keep libraries hidden and sync stopped
// while this is non-empty.
func (m *Manager) SetupBlockers(ctx context.Context, pluginID string) ([]string, error) {
	r, err := m.Get(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	e := r.Manifest.EffectiveEther()
	if e == nil || e.Contributes.Setup == nil {
		return nil, nil
	}
	byStep, err := m.store.setupStatuses(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	var blocked []string
	for _, step := range e.Contributes.Setup.Steps {
		if !step.Required || step.Optional {
			continue
		}
		if status := byStep[step.Key]; status != SetupOK && status != SetupSkipped {
			blocked = append(blocked, step.Key)
		}
	}
	return blocked, nil
}

// A publication read may check several kinds and plugins. Share their
// small setup state in one statement and keep mutation callers on a point read.
func (s *storage) setupStatuses(ctx context.Context, plugin string) (map[string]string, error) {
	if !reqmemo.Active(ctx) {
		states, err := s.setupState(ctx, plugin)
		if err != nil {
			return nil, err
		}
		out := make(map[string]string, len(states))
		for _, state := range states {
			out[state.Step] = state.Status
		}
		return out, nil
	}
	statuses, err := reqmemo.Snapshot(ctx, fmt.Sprintf("plugin-setup-statuses:%p", s), func() (map[string]map[string]string, error) {
		rows, err := s.db.QueryContext(ctx, `SELECT plugin,step,status FROM plugins_setup`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := make(map[string]map[string]string)
		for rows.Next() {
			var plugin, step, status string
			if err := rows.Scan(&plugin, &step, &status); err != nil {
				return nil, err
			}
			if out[plugin] == nil {
				out[plugin] = make(map[string]string)
			}
			out[plugin][step] = status
		}
		return out, rows.Err()
	})
	return statuses[plugin], err
}

func setupStepOf(r Record, key string) (SetupStep, bool) {
	if e := r.Manifest.EffectiveEther(); e != nil && e.Contributes.Setup != nil {
		for _, s := range e.Contributes.Setup.Steps {
			if s.Key == key {
				return s, true
			}
		}
	}
	return SetupStep{}, false
}

// ConfigureSetupStep saves settings through Configure's normal validation and
// sealing, with access to integration fields declared by this setup step.
func (m *Manager) ConfigureSetupStep(ctx context.Context, pluginID, step string, values map[string]any) (map[string]string, error) {
	return m.configure(ctx, pluginID, values, false, step)
}

type SetupActionResult struct {
	Detail string `json:"detail,omitempty"`
	Job    string `json:"job,omitempty"`
}

func (m *Manager) RunSetupAction(ctx context.Context, pluginID, stepKey, locale string) (SetupActionResult, error) {
	var result SetupActionResult
	record, err := m.Get(ctx, pluginID)
	if err != nil {
		return result, err
	}
	step, ok := setupStepOf(record, stepKey)
	if !ok || step.Action == "" {
		return result, fmt.Errorf("%w: this step has no action", ErrUnavailable)
	}
	response, err := m.Call(ctx, pluginID, Request{Method: "POST", Path: step.Action, Body: json.RawMessage(`{}`), Locale: locale})
	if err != nil {
		return result, err
	}
	var reply struct {
		OK     *bool  `json:"ok"`
		Detail string `json:"detail"`
		Toast  string `json:"toast"`
		Job    string `json:"job"`
	}
	if len(response.Body) > 0 && json.Unmarshal(response.Body, &reply) != nil {
		return result, fmt.Errorf("the plugin returned an invalid action reply")
	}
	detail := reply.Detail
	if detail == "" {
		detail = reply.Toast
	}
	result.Detail = m.store.redactKnown(ctx, pluginID, detail)
	if response.Status < 200 || response.Status >= 300 || (reply.OK != nil && !*reply.OK) {
		if result.Detail == "" {
			result.Detail = "The action did not work"
		}
		return result, fmt.Errorf("%s", result.Detail)
	}
	job, err := m.startJob(pluginID, response.Body, nil, "", true, false)
	if err != nil {
		return result, err
	}
	if job != nil {
		result.Job = job.snapshot().Path
	} else if reply.Job != "" {
		return result, fmt.Errorf("the plugin returned an invalid job")
	}
	if step.Test == "" && step.Grant == "" && step.AppToken == "" && step.Pairing == nil {
		if err := m.recordSetupResult(ctx, record, stepKey, SetupOK, result.Detail); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (m *Manager) recordSetupResult(ctx context.Context, record Record, stepKey, status, detail string) error {
	if err := m.store.putSetupState(ctx, record.ID, stepKey, status, detail); err != nil {
		return err
	}
	m.broadcast(ctx, record.ID)
	return nil
}

// SetupSettingLocks identifies integration settings managed by the environment.
func (m Manifest) SetupSettingLocks() map[string]string {
	locks := map[string]string{}
	for key := range integrationFields(m) {
		if name, value := contentEnvironment(m, key); value != "" {
			locks[key] = name
		}
	}
	return locks
}

// TestSetupStep runs one setup step's test against the saved settings
// and records the result. Only the step's non-secret field values are
// sent; secrets reach the plugin through SecretGet, never in the test
// body (spec §8). A step with no test route passes once it is run.
func (m *Manager) TestSetupStep(ctx context.Context, pluginID, stepKey string) (SetupTestResult, error) {
	r, err := m.Get(ctx, pluginID)
	if err != nil {
		return SetupTestResult{}, err
	}
	step, ok := setupStepOf(r, stepKey)
	if !ok {
		return SetupTestResult{}, fmt.Errorf("%w: plugin has no setup step %q", ErrUnavailable, stepKey)
	}
	if step.Pairing != nil {
		return SetupTestResult{}, fmt.Errorf("%w: this step completes when the device pairs", ErrUnavailable)
	}
	if step.Test == "" {
		res := SetupTestResult{OK: true}
		return res, m.recordSetupResult(ctx, r, stepKey, SetupOK, "")
	}
	settings, err := m.HostFor(pluginID).Settings(ctx)
	if err != nil {
		return SetupTestResult{}, err
	}
	values := map[string]any{}
	for _, f := range step.Fields {
		if v, present := settings[f]; present {
			values[f] = v
		}
	}
	body, err := json.Marshal(map[string]any{"step": stepKey, "fields": values})
	if err != nil {
		return SetupTestResult{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := m.Call(callCtx, pluginID, Request{Method: "POST", Path: step.Test, Body: body})
	if err != nil {
		res := SetupTestResult{OK: false, Detail: "The plugin did not answer"}
		return res, m.saveSetupTestResult(ctx, r, step, res)
	}
	var res SetupTestResult
	if len(resp.Body) > 0 {
		_ = json.Unmarshal(resp.Body, &res)
	}
	if resp.Status >= 300 {
		res.OK = false
		if res.Detail == "" {
			res.Detail = fmt.Sprintf("The plugin answered with status %d", resp.Status)
		}
	}
	res.Detail = m.store.redactKnown(ctx, pluginID, res.Detail)
	return res, m.saveSetupTestResult(ctx, r, step, res)
}

func (m *Manager) saveSetupTestResult(ctx context.Context, record Record, step SetupStep, result SetupTestResult) error {
	status := SetupFailed
	if result.OK {
		status = SetupOK
	}
	if step.WaitFor {
		previous, err := m.store.setupState(ctx, record.ID)
		if err != nil {
			return err
		}
		for _, state := range previous {
			if state.Step == step.Key && state.Status == status && state.Detail == result.Detail {
				return nil
			}
		}
	}
	return m.recordSetupResult(ctx, record, step.Key, status, result.Detail)
}

// SkipSetupStep records the owner's "skip for now" on one step, which
// unblocks the plugin while leaving the step visibly unfinished.
func (m *Manager) SkipSetupStep(ctx context.Context, pluginID, stepKey string) error {
	r, err := m.Get(ctx, pluginID)
	if err != nil {
		return err
	}
	if _, ok := setupStepOf(r, stepKey); !ok {
		return fmt.Errorf("%w: plugin has no setup step %q", ErrUnavailable, stepKey)
	}
	if err := m.store.putSetupState(ctx, pluginID, stepKey, SetupSkipped, ""); err != nil {
		return err
	}
	m.broadcast(ctx, pluginID)
	return nil
}
