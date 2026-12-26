// Package nodecontrol transports a small owner-authorized allowlist through
// shared storage. Bus messages are hints; only the exact target writes receipts.
package nodecontrol

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
)

const Topic = "nodecontrol.changed"
const Freshness = 30 * time.Second

type Patch struct {
	Weight                 *int              `json:"weight,omitempty"`
	Draining               *bool             `json:"draining,omitempty"`
	AcceptRemoteTranscodes *bool             `json:"acceptRemoteTranscodes,omitempty"`
	Name                   *string           `json:"name,omitempty"`
	StepDown               *bool             `json:"stepDown,omitempty"`
	Roles                  *config.NodeRoles `json:"roles,omitempty"`
	TriggerUpdate          *bool             `json:"triggerUpdate,omitempty"`
}

func (p Patch) empty() bool {
	return p.Weight == nil &&
		p.Draining == nil &&
		p.AcceptRemoteTranscodes == nil &&
		p.Name == nil &&
		p.StepDown == nil &&
		p.Roles == nil &&
		p.TriggerUpdate == nil
}

// ValidNodeName reports whether raw is a valid node display name: valid UTF-8,
// trimmed non-empty, at most 64 characters, and free of control characters.
func ValidNodeName(raw string) bool {
	if !utf8.ValidString(raw) {
		return false
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return false
		}
	}
	trimmed := strings.TrimSpace(raw)
	return trimmed != "" && utf8.RuneCountInString(trimmed) <= 64
}

func (p Patch) validate() error {
	if p.empty() {
		return ErrInvalid
	}
	if p.Weight != nil && (*p.Weight < 1 || *p.Weight > 100) {
		return ErrInvalid
	}
	if p.Name != nil && !ValidNodeName(*p.Name) {
		return ErrInvalid
	}
	if p.StepDown != nil && !*p.StepDown {
		return ErrInvalid
	}
	if p.TriggerUpdate != nil && !*p.TriggerUpdate {
		return ErrInvalid
	}
	if p.Roles != nil && p.Roles.Validate() != nil {
		return ErrInvalid
	}
	return nil
}

type Request struct {
	RequestID       string `json:"requestId"`
	Boot            string `json:"boot"`
	ExpectedVersion int64  `json:"expectedVersion"`
	Patch           Patch  `json:"patch"`
}
type Capability struct {
	Key       string `json:"key"`
	Scope     string `json:"scope"`
	Supported bool   `json:"supported"`
	Reason    string `json:"reason"`
}
type Observed struct {
	Weight                 int              `json:"weight"`
	Draining               bool             `json:"draining"`
	AcceptRemoteTranscodes bool             `json:"acceptRemoteTranscodes,omitempty"`
	HardwareEncoderWorking bool             `json:"hardwareEncoderWorking,omitempty"`
	Name                   string           `json:"name,omitempty"`
	Roles                  config.NodeRoles `json:"roles,omitempty"`
	DrainingReason         string           `json:"drainingReason,omitempty"`
	RoleRestartPending     bool             `json:"roleRestartPending,omitempty"`
	SelfUpdateSupported    bool             `json:"selfUpdateSupported,omitempty"`
	UpdateState            string           `json:"updateState,omitempty"`
}
type Control struct {
	NodeID           string       `json:"nodeId"`
	Boot             string       `json:"boot"`
	RequestedVersion int64        `json:"requestedVersion"`
	AppliedVersion   int64        `json:"appliedVersion"`
	State            string       `json:"state"`
	RequestID        string       `json:"requestId,omitempty"`
	ErrorCode        string       `json:"errorCode,omitempty"`
	UpdatedAt        time.Time    `json:"updatedAt"`
	Observed         Observed     `json:"observed"`
	Capabilities     []Capability `json:"capabilities"`
}
type document struct {
	Control
	Patch Patch `json:"patch"`
}
type Target interface {
	Observe() (Observed, []Capability)
	Apply(context.Context, Patch) string
}
type Service struct {
	Store        *clusterconfig.NodeControls
	Bus          clusterbus.Bus
	NodeID, Boot string
	Target       Target
	receipt      pendingReceipt // owned by the target's Run loop for this boot
}

type pendingReceipt struct {
	requestID string
	version   int64
	errorCode string
}

var ErrUnsupported = errors.New("unsupported setting")
var ErrInvalid = errors.New("invalid request")

func (s *Service) load(ctx context.Context, node, boot string) (document, int64, time.Time, error) {
	r, err := s.Store.Load(ctx, node, boot)
	if err != nil {
		return document{}, 0, time.Time{}, err
	}
	var d document
	err = json.Unmarshal(r.Document, &d)
	return d, r.Version, r.SeenAt, err
}
func (s *Service) Get(ctx context.Context, node, boot string) (Control, error) {
	d, _, _, err := s.load(ctx, node, boot)
	return d.Control, err
}
func (s *Service) Submit(ctx context.Context, node string, r Request) (Control, error) {
	if node == "" || len(node) > 128 || r.Boot == "" || len(r.Boot) > 128 || r.RequestID == "" || len(r.RequestID) > 128 || r.ExpectedVersion < 0 || r.Patch.validate() != nil {
		return Control{}, ErrInvalid
	}
	payload, _ := json.Marshal(r)
	d, v, now, err := s.load(ctx, node, r.Boot)
	if err != nil {
		return Control{}, err
	}
	match, err := s.Store.RequestMatches(ctx, node, r.Boot, r.RequestID, payload)
	if err != nil {
		return Control{}, err
	}
	if match {
		if d.RequestID != r.RequestID {
			return Control{}, clusterconfig.ErrNodeControlConflict
		}
		return d.Control, nil
	}
	if d.State == "pending" || d.RequestedVersion != r.ExpectedVersion || now.Sub(d.UpdatedAt) > Freshness || d.UpdatedAt.Sub(now) > 5*time.Second {
		return Control{}, clusterconfig.ErrNodeControlConflict
	}
	for key, present := range map[string]bool{
		"weight":                 r.Patch.Weight != nil,
		"draining":               r.Patch.Draining != nil,
		"acceptRemoteTranscodes": r.Patch.AcceptRemoteTranscodes != nil,
		"name":                   r.Patch.Name != nil,
		"stepDown":               r.Patch.StepDown != nil,
		"roles":                  r.Patch.Roles != nil,
		"triggerUpdate":          r.Patch.TriggerUpdate != nil,
	} {
		if !present {
			continue
		}
		supported := false
		for _, c := range d.Capabilities {
			if c.Key == key && c.Supported {
				supported = true
			}
		}
		if !supported {
			return Control{}, ErrUnsupported
		}
	}
	d.RequestedVersion++
	d.RequestID = r.RequestID
	d.State = "pending"
	d.ErrorCode = ""
	d.Patch = r.Patch
	raw, _ := json.Marshal(d)
	_, err = s.Store.Submit(ctx, node, r.Boot, r.RequestID, payload, raw, v)
	if err != nil {
		return Control{}, err
	}
	// Publication is never an acknowledgement, even when delivery is synchronous.
	if s.Bus != nil {
		_ = s.Bus.Publish(ctx, Topic, nil)
	}
	return d.Control, nil
}

// Run owns no detached work: callbacks only signal, and shutdown unsubscribes.
// Periodic reconciliation catches missed bus notifications. A new boot never
// consumes the previous boot's pending requests.
func (s *Service) Run(ctx context.Context) {
	if s.NodeID == "" || s.Boot == "" || s.Target == nil {
		return
	}
	wake := make(chan struct{}, 1)
	if s.Bus != nil {
		defer s.Bus.Subscribe(Topic, func([]byte) {
			select {
			case wake <- struct{}{}:
			default:
			}
		})()
		defer s.Bus.Subscribe(clusterbus.TopicResync, func([]byte) {
			select {
			case wake <- struct{}{}:
			default:
			}
		})()
	}
	timer := time.NewTicker(5 * time.Second)
	defer timer.Stop()
	for {
		s.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-timer.C:
		}
	}
}
func (s *Service) reconcile(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	obs, caps := s.Target.Observe()
	// Read before write: the row exists after this boot's first pass.
	d, v, now, err := s.load(ctx, s.NodeID, s.Boot)
	if errors.Is(err, sql.ErrNoRows) {
		now, err = s.Store.Now(ctx)
		if err != nil {
			return
		}
		initial := document{Control: Control{NodeID: s.NodeID, Boot: s.Boot, State: "idle", UpdatedAt: now, Observed: obs, Capabilities: caps}}
		raw, _ := json.Marshal(initial)
		if s.Store.Initialize(ctx, s.NodeID, s.Boot, raw) != nil {
			return
		}
		d, v, now, err = s.load(ctx, s.NodeID, s.Boot)
	}
	if err != nil {
		return
	}
	before := d
	recordCtx := ctx
	if d.State == "pending" {
		if s.receipt.requestID != d.RequestID || s.receipt.version != d.RequestedVersion {
			s.receipt = pendingReceipt{requestID: d.RequestID, version: d.RequestedVersion, errorCode: s.Target.Apply(ctx, d.Patch)}
		}
		d.ErrorCode = s.receipt.errorCode
		if d.ErrorCode != "" {
			d.State = "failed"
		} else {
			d.State = "applied"
			d.AppliedVersion = d.RequestedVersion
		}
		// Applying may have consumed its own deadline. Keep the outcome for
		// this boot until it can be recorded, without applying it again.
		var cancelRecord context.CancelFunc
		recordCtx, cancelRecord = context.WithTimeout(parent, 3*time.Second)
		defer cancelRecord()
		now, err = s.Store.Now(recordCtx)
		if err != nil {
			return
		}
	} else {
		s.receipt = pendingReceipt{}
	}
	d.Observed, d.Capabilities = s.Target.Observe()
	// An unchanged document is rewritten only to keep UpdatedAt inside
	// Freshness, not on every 5 s pass.
	if sameControl(before, d) && now.Sub(before.UpdatedAt) < Freshness/3 && before.UpdatedAt.Sub(now) < time.Second {
		return
	}
	d.UpdatedAt = now
	raw, _ := json.Marshal(d)
	if s.Store.CompareAndSwap(recordCtx, s.NodeID, s.Boot, v, raw) == nil {
		s.receipt = pendingReceipt{}
	}
}

// sameControl reports whether a and b differ only in UpdatedAt.
func sameControl(a, b document) bool {
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ra, rb)
}
