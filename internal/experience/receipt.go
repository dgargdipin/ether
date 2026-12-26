package experience

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/handles"
	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

func init() {
	store.Register("experience_receipts", 1, `
CREATE TABLE experience_receipts (
 hash TEXT PRIMARY KEY, viewer_id INTEGER NOT NULL, device_id TEXT NOT NULL,
 protocol TEXT NOT NULL, expires INTEGER NOT NULL, kind TEXT NOT NULL,
 subject TEXT NOT NULL, purpose TEXT NOT NULL, rank INTEGER NOT NULL
);
CREATE INDEX experience_receipts_expiry ON experience_receipts(expires);
CREATE INDEX experience_receipts_viewer ON experience_receipts(viewer_id, device_id);
CREATE TABLE experience_receipt_actions (
 hash TEXT NOT NULL REFERENCES experience_receipts(hash) ON DELETE CASCADE,
 action TEXT NOT NULL, PRIMARY KEY(hash, action)
);`)
}

func init() {
	store.Register("experience_receipts", 2, `ALTER TABLE experience_receipts ADD COLUMN impression TEXT NOT NULL DEFAULT '';`)
}

func init() {
	store.Register("experience_receipts", 3, `ALTER TABLE experience_receipts ADD COLUMN generation INTEGER NOT NULL DEFAULT 0;`)
}

func init() {
	store.Register("experience_receipts", 4, `CREATE INDEX experience_receipts_scope_expiry ON experience_receipts(viewer_id,device_id,expires,hash);`)
}

// ReceiptSubject is server-owned neutral information, never supplied by a client report.
type ReceiptSubject struct {
	Kind, ID   string
	Purpose    core.RowPurpose
	Rank       int
	Impression *core.NeutralImpression
	delivered  bool // The server owns this delivery and never exposes its receipt.
}

type ReceiptOptions struct {
	VelaTokenKey []byte // Shared receipt key, retaining the original Vela key label.
	VelaRowKey   []byte
	DB           *sql.DB
	Active       func(context.Context, int64) (*core.User, error)
	Allowed      func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject) bool
	// Prefetch, when set, loads the titles a batch's subjects name in one
	// read before Allowed checks them one by one, so a row of cards costs
	// one catalogue read, not one per card.
	Prefetch func(context.Context, []core.RatingKey)
	// PrepareBatch batches policy reads across the subjects of each issuance
	// attempt or across the entries of a reported subject.
	PrepareBatch  func(context.Context, *core.User, []ReceiptSubject) context.Context
	AllowedAction func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) bool
	Record        func(context.Context, *core.User, core.Device, core.Protocol, ReceiptSubject, frontend.RowInteractionKind) error
	Now           func() time.Time
	TTL           time.Duration
	MaxPerDevice  int
	PolicyLease   func(context.Context) (func(), error)
	// Generation, when set, is stored on the authority row and rechecked on
	// report. Nil stores 0 and does not recheck, which is the mixed-version
	// behavior for callers that have no generation.
	Generation func(context.Context, *core.User, core.Device, core.Protocol) (int64, error)
	// Test seams. Nil uses capability.BindHeadersInTx and DropHeadersInTx.
	bindHeaders func(context.Context, *sql.Tx, []capability.Header) error
	beforeSweep func(*sql.Tx)
	dropHeaders func(context.Context, *sql.Tx, capability.HeaderScope, []string) error
}

type Receipts struct {
	opts          ReceiptOptions
	codec         *handles.Codec
	seal          cipher.AEAD
	issueMu       sync.Mutex
	issueSequence uint64
}

func NewReceipts(o ReceiptOptions) (*Receipts, error) {
	if o.DB == nil || o.Active == nil || o.Allowed == nil || o.AllowedAction == nil || o.Record == nil || o.TTL < time.Second || o.MaxPerDevice <= 0 {
		return nil, errors.New("experience: incomplete receipt dependencies")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	// HashRaw preserves the existing receipt digest: sha256 of the 32 token
	// bytes, not the wire encoding. The wire form stays unprefixed base64.
	codec, err := handles.NewCodec(rand.Reader, "", handles.HashRaw)
	if err != nil {
		return nil, err
	}
	s := &Receipts{opts: o, codec: codec}
	if len(o.VelaTokenKey) > 0 {
		s.seal, err = newReceiptSeal(o.VelaTokenKey)
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

var ErrReceipt = frontend.ErrInteractionReceipt

func snapshotMatches(subject ReceiptSubject, imp *core.NeutralImpression) bool {
	if imp == nil || imp.RowID == "" || imp.Purpose != subject.Purpose || imp.Rank != subject.Rank {
		return false
	}
	if subject.Kind == "row" {
		return imp.RowID == subject.ID
	}
	for _, entry := range imp.Entries {
		if entry.Kind == subject.Kind && entry.ID != "" && subject.ID == imp.RowID+"/"+entry.Kind+"/"+entry.ID {
			return true
		}
	}
	return false
}

// Issue creates an opaque, surface-scoped receipt. A device identifier is required.
func (s *Receipts) Issue(ctx context.Context, viewer *core.User, device core.Device, protocol core.Protocol, subject ReceiptSubject) (string, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	tokens, err := s.IssueBatch(ctx, viewer, device, protocol, []ReceiptSubject{subject})
	if err != nil {
		return "", err
	}
	return tokens[0], nil
}

// Report rechecks membership and authorization. Duplicate actions are ignored
// across nodes. Recording is at-most-once: a sink failure is not retried.
func (s *Receipts) Report(ctx context.Context, interaction frontend.RowInteraction) error {
	if interaction.Viewer == nil || interaction.Device.ID == "" || interaction.Protocol == "" {
		return ErrReceipt
	}
	switch interaction.Kind {
	case frontend.RowImpression, frontend.RowClick, frontend.RowPlay:
	default:
		return ErrReceipt
	}
	stateless := strings.HasPrefix(interaction.Handle, velaReceiptPrefix)
	var hash string
	var epoch int64
	if stateless {
		if s.opts.PolicyLease != nil {
			release, err := s.opts.PolicyLease(ctx)
			if err != nil {
				return err
			}
			defer release()
		}
		var err error
		epoch, err = viewerpolicy.Read(ctx, s.opts.DB)
		if err != nil {
			return err
		}
	} else {
		var ok bool
		hash, ok = s.codec.Hash(interaction.Handle)
		if !ok {
			return ErrReceipt
		}
	}
	var uid, expires, generation int64
	var device, protocol, kind, id, purpose, snapshot string
	var rank int
	var delivered bool
	scope := rowVisitScope{interaction.Viewer.ID, interaction.Device.ID, string(interaction.Protocol)}
	var pendingKey store.BookkeepingKey
	var queued bool
	if stateless {
		token, digest, ok := s.openReceipt(interaction.Handle, receiptBinding(scope.viewer, scope.device, core.Protocol(scope.protocol)))
		if !ok {
			return ErrReceipt
		}
		hash = digest
		uid, device, protocol = scope.viewer, scope.device, scope.protocol
		expires, generation = token.Expires, token.Generation
		kind, id, purpose, rank, snapshot = token.Kind, token.ID, token.Purpose, token.Rank, token.Snapshot
		delivered = token.Delivered
	} else if pending, key, found := s.pendingInteraction(hash, scope); found {
		pendingKey, queued = key, true
		uid, device, protocol = scope.viewer, scope.device, scope.protocol
		expires, generation = pending.expires, pending.generation
		kind, id, purpose, rank, snapshot = pending.kind, pending.id, pending.purpose, pending.rank, pending.snapshot
	} else {
		err := s.opts.DB.QueryRowContext(ctx, `SELECT viewer_id,device_id,protocol,expires,kind,subject,purpose,rank,impression,generation FROM experience_receipts WHERE hash=?`, hash).Scan(&uid, &device, &protocol, &expires, &kind, &id, &purpose, &rank, &snapshot, &generation)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReceipt
		}
		if err != nil {
			return err
		}
	}
	if uid != interaction.Viewer.ID || device != interaction.Device.ID || protocol != string(interaction.Protocol) || expires <= s.opts.Now().Unix() {
		return ErrReceipt
	}
	viewer, err := s.opts.Active(ctx, uid)
	subject := ReceiptSubject{Kind: kind, ID: id, Purpose: core.RowPurpose(purpose), Rank: rank}
	if snapshot != "" {
		if len(snapshot) > 32768 {
			return ErrReceipt
		}
		var imp core.NeutralImpression
		if json.Unmarshal([]byte(snapshot), &imp) != nil || !snapshotMatches(subject, &imp) || len(imp.Items) > 1000 || len(imp.Entries) > 1000 {
			return ErrReceipt
		}
		subject.Impression = &imp
	}
	if err != nil || viewer == nil || viewer.ID != uid {
		return ErrReceipt
	}
	if s.opts.PrepareBatch != nil && subject.Impression != nil {
		// A report reauthorizes the saved entries with fresh evidence, even
		// when the caller just issued or rendered the receipt.
		ctx = s.opts.PrepareBatch(reqmemo.With(ctx), viewer, []ReceiptSubject{subject})
	}
	if !s.opts.Allowed(ctx, viewer, interaction.Device, interaction.Protocol, subject) {
		return ErrReceipt
	}
	if !s.opts.AllowedAction(ctx, viewer, interaction.Device, interaction.Protocol, subject, interaction.Kind) {
		return ErrReceipt
	}
	if s.opts.Generation != nil {
		current, gerr := s.opts.Generation(ctx, viewer, interaction.Device, interaction.Protocol)
		if gerr != nil || current < 0 || current != generation {
			return ErrReceipt
		}
	}
	if stateless {
		if delivered && interaction.Kind == frontend.RowImpression {
			// The issuing surface already handled this exposure.
			current, err := viewerpolicy.Read(ctx, s.opts.DB)
			if err != nil {
				return err
			}
			if current != epoch || expires <= s.opts.Now().Unix() {
				return ErrReceipt
			}
			return nil
		}
		claimed, err := s.claimReceiptToken(ctx, hash, interaction.Kind, expires, epoch)
		if err != nil || !claimed {
			return err
		}
		return s.recordInteraction(ctx, viewer, interaction, subject)
	}
	if queued {
		// This command claims a receipt. Publish it before the durable
		// at-most-once claim, with the same policy fence as the writer.
		if err := store.FlushBookkeeping(ctx, s.opts.DB, []store.BookkeepingKey{pendingKey}); err != nil {
			return err
		}
	}
	// Policy callbacks may use this database; invoke them before opening the
	// transaction. Both the typed receipt and live header must authorize a claim.
	tx, err := s.opts.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = store.LockKey(ctx, store.DialectOf(s.opts.DB), tx, "experience:receipt:"+hash); err != nil {
		return err
	}
	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM experience_receipts WHERE hash=? AND viewer_id=? AND device_id=? AND protocol=? AND expires>? AND generation=?`, hash, uid, device, protocol, s.opts.Now().Unix(), generation).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReceipt
	}
	if err != nil {
		return err
	}
	claimed, err := capability.ClaimHeaderInTx(ctx, s.opts.DB, tx, capability.Header{HeaderScope: capability.HeaderScope{Namespace: ReceiptCapabilityNamespace, ViewerID: uid, Surface: protocol, DeviceID: device}, Digest: hash}, string(interaction.Kind), s.opts.Now().UnixMilli())
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReceipt
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if !claimed {
		return nil
	}
	return s.recordInteraction(ctx, viewer, interaction, subject)
}

func (s *Receipts) recordInteraction(ctx context.Context, viewer *core.User, interaction frontend.RowInteraction, subject ReceiptSubject) error {
	if interaction.Kind == frontend.RowImpression && subject.Impression != nil {
		imp := *subject.Impression
		imp.Surface = interaction.Protocol
		imp.ObservedAt = s.opts.Now()
		subject.Impression = &imp
	}
	return s.opts.Record(ctx, viewer, interaction.Device, interaction.Protocol, subject, interaction.Kind)
}

var _ frontend.RowInteractionReporter = (*Receipts)(nil)

func (s *Receipts) ReportRowInteraction(ctx context.Context, i frontend.RowInteraction) error {
	return s.Report(ctx, i)
}
