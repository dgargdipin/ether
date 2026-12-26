// Package vault keeps resolved releases for reuse without another indexer grab.
//
// Payload: zstd-compressed binary records in append-only pack files under
// <cacheDir>/vault (on the NAS when the cache is shared). Index: small rows
// in the server database (store.Register("vault", n, ...)); no NZB XML or
// segment lists in the database.
//
// This file is the contract the rest of the package builds against. Change it
// only additively.
package vault

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/nzb"
)

// IndexerID marks releases served from the vault (core.Release.IndexerID).
const IndexerID = "vault"

// Key identifies a vault record. Indexer NZBs and torrents use content
// identities, while plugin documents also include their source and release.
type Key string

// ContentKey is the release's content identity (nzb.ContentID).
func ContentKey(doc *nzb.NZB) Key { return Key(doc.ContentID()) }

const pluginNZBKeyPrefix = "plugin:"

// PluginNZBKey scopes an NZB to its originating plugin and document identity.
func PluginNZBKey(indexerID, documentID string, content Key) Key {
	digest := sha256.Sum256([]byte(indexerID + "\x00" + documentID))
	return Key(pluginNZBKeyPrefix + hex.EncodeToString(digest[:]) + ":" + string(content))
}

// nzbContentKey extracts the article identity from an indexer or plugin key.
func nzbContentKey(key Key) Key {
	content := string(key)
	if scoped, ok := strings.CutPrefix(content, pluginNZBKeyPrefix); ok {
		digest, tail, found := strings.Cut(scoped, ":")
		if !found || len(digest) != sha256.Size*2 {
			return ""
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return ""
		}
		content = tail
	}
	if !strings.HasPrefix(content, nzb.ContentIDPrefix) {
		return ""
	}
	return Key(content)
}

// TorrentKey is the key of a torrent record.
func TorrentKey(infoHash string) Key { return Key("bt:" + infoHash) }

// Kind of record.
type Kind string

const (
	KindUsenet  Kind = "usenet"
	KindTorrent Kind = "torrent"
)

var (
	// ErrNotFound: no index row.
	ErrNotFound    = errors.New("vault: not found")
	ErrNZBRetained = errors.New("vault: saved NZBs cannot be manually purged")
	// ErrPayloadMissing: the index row exists but this node cannot read the
	// payload (pack lost, restored without packs, or held only by an
	// unreachable peer). Callers re-grab as if the vault had nothing.
	ErrPayloadMissing = errors.New("vault: payload missing")
	// ErrDead: a kept background write found the release marked dead. Only
	// an explicit playback write may restore a dead release.
	ErrDead = errors.New("vault: release is dead")
)

// Health of a stored release's articles.
type Health int

const (
	HealthUnknown Health = iota
	HealthOK
	HealthDead
	HealthIncomplete
	HealthFailed
)

// Extent is a contiguous byte range of one posted file (index into
// Record.NZB.Files) that belongs to an archive member.
type Extent struct {
	File   int   `json:"file"`
	Offset int64 `json:"offset"`
	Size   int64 `json:"size"`
}

// Member is one playable file inside the release.
type Member struct {
	// PrefixHash identifies the first 256 member bytes (or the whole member if shorter).
	PrefixHash string   `json:"prefixHash,omitempty"`
	Name       string   `json:"name"`
	Size       int64    `json:"size"`
	Stored     bool     `json:"stored"`
	Extents    []Extent `json:"extents"`
	Season     int      `json:"season,omitempty"` // 0 when not an episode
	Episode    int      `json:"episode,omitempty"`
}

// Layout is learned by the stream engine on the first successful open so
// later opens skip archive discovery entirely.
type Layout struct {
	Container string         `json:"container"` // raw | rar | 7z | split
	Members   []Member       `json:"members"`
	Volumes   []VolumeLayout `json:"volumes,omitempty"`
	// FirstArticles are decoded first articles of archive volumes, keyed by
	// file index, capped by the vault (archive headers only).
	FirstArticles map[int][]byte `json:"-"`
}

// VolumeLayout is one archive volume as the engine verified it, so a
// reopen keeps lazy verification and never trusts a truncated cached head.
type VolumeLayout struct {
	File     int   `json:"file"`
	Size     int64 `json:"size"`
	Verified bool  `json:"verified"`
	HeadSize int   `json:"headSize"`
}

// TorrentFile is one file of a torrent record.
type TorrentFile struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Season  int    `json:"season,omitempty"`
	Episode int    `json:"episode,omitempty"`
}

// Torrent is the payload of a torrent (debrid) record. Never store add-on
// stream URLs: they expire and can embed the viewer's debrid key.
type Torrent struct {
	InfoHash string        `json:"infoHash"`
	Magnet   string        `json:"magnet,omitempty"` // trackers only, no secrets
	Files    []TorrentFile `json:"files,omitempty"`
	Info     []byte        `json:"-"` // raw info dictionary when known
}

// Record is a decoded vault payload.
type Record struct {
	Key     Key
	Kind    Kind
	Name    string
	NZB     *nzb.NZB // KindUsenet
	XML     []byte   // canonical NZB XML regenerated on demand (Usenet)
	Torrent *Torrent // KindTorrent
	Layout  *Layout
	Par2    []byte // retained PAR2 summary (opaque to the vault)
	// Password is the archive password from the NZB head, unsealed for the
	// caller; stored sealed. Never logged, never returned by any API.
	Password string
}

// Entry is one index row (no payload).
type Entry struct {
	CacheID      string // original playable release ID (the parent release ID for a pack)
	Key          Key
	Kind         Kind
	Name         string
	TitleKey     string // normalized title tokens
	LibraryTitle string
	LibraryName  string
	OwnerMatch   bool // title binding explicitly corrected by the owner
	Binding      TitleBinding
	Year         int
	Season       int
	Episode      int
	Size         int64
	Segments     int
	Source       string // indexer id, "import:sabnzbd", "rosetta", ...
	Private      bool   // from a private indexer: DB-equivalent handling
	Added        time.Time
	LastUsed     time.Time
	Uses         int
	Health       Health
	HealthAt     time.Time
	ProfileFP    string // profile fingerprint when it was chosen
	Info         core.ReleaseInfo

	// Scope is the provider scope a Dead health was seen on, read by Entry
	// and the stale listing (not by list pages); a conditional health write
	// compares it. It is never shown.
	Scope string
}

// PutRequest stores a release.
type PutRequest struct {
	Release core.Release // the resolved release (indexer id, guid, name, title ids)
	NZB     []byte       // Usenet
	// PluginNZBID identifies a plugin document in its source’s vault namespace.
	PluginNZBID string
	Aliases     []string // additional identities scoped to Release.IndexerID
	Torrent     *Torrent // torrent (debrid)
	Source      string
	Private     bool
	// ProfileFP fingerprints the quality profile plus the viewer's audio
	// and language rules at choice time (library-first rule).
	ProfileFP string
	// OwnerMatch binds this record explicitly to a title or episode chosen by
	// the owner (manual NZB upload), even when the NZB filename is obfuscated.
	OwnerMatch bool
	Binding    TitleBinding
	TitleKey   string
	Year       int
	Season     int
	Episode    int
	// KeepRejected retains an NZB that cannot be played because it lists
	// an executable payload or only too-sparse files, as a rejected record
	// no reader serves. Put still returns the parse error, as a
	// *RejectedError when the record was kept.
	KeepRejected bool
}

// Reasons a release was rejected (Outcome.Reason).
const (
	RejectExecutable = "executable"
	RejectSparse     = "sparse"
)

// RejectedKeyPrefix namespaces rejected records, so they never share a row or
// an alias with a playable record of the same articles.
const RejectedKeyPrefix = "rejected:"

// RejectedError is a Put error whose NZB was kept as rejected record Key.
// It reads and matches exactly like the parse error it wraps.
type RejectedError struct {
	Key    Key
	Reason string
	Err    error
}

func (e *RejectedError) Error() string { return e.Err.Error() }
func (e *RejectedError) Unwrap() error { return e.Err }

// OutcomeState says whether a record's payload is kept.
type OutcomeState int

const (
	OutcomeLive            OutcomeState = iota // playable payload kept
	OutcomeRemoved                             // purged, or an older NZB tombstone
	OutcomeEvicted                             // payload dropped by the size cap
	OutcomeRejected                            // payload kept, never served
	OutcomeRejectedEvicted                     // rejected; payload dropped by the rejected cap
)

// Outcome is what the vault knows about a record in any state. Rows and
// aliases outlive eviction, so the outcome of an evicted record remains.
type Outcome struct {
	Key    Key
	State  OutcomeState
	Health Health
	Reason string // why it was rejected; "" otherwise
	Scope  string // the providers a failure was observed on; "" when intrinsic
	Added  time.Time
}

// OutcomeReader reads outcomes and rejected payloads. Nothing on the
// playback path uses it.
type OutcomeReader interface {
	Outcome(ctx context.Context, key Key) (Outcome, error)
	OutcomeByAlias(ctx context.Context, indexerID, releaseID string) (Outcome, bool, error)
	RejectedRecord(ctx context.Context, key Key) (*Record, error)
}

// Alias is one identity a release is stored under.
type Alias struct{ Indexer, ID string }

// Known is what the vault holds under any of a release's identities.
type Known struct {
	Key     Key
	State   OutcomeState
	Reason  string  // why it was rejected
	Matched []Alias // the asked aliases that name Key
	// DeadHere: an article check proved Key dead on the current Usenet
	// providers (not a missing article seen mid-play).
	DeadHere bool
}

// AliasOutcomes finds, in one statement, the record any of a release's
// identities names, in any state: a playable record first, then one the
// size cap evicted (a good record outranks a rejection), then a rejected
// one, and last a removed one.
type AliasOutcomes interface {
	ByAliases(ctx context.Context, aliases []Alias) (Known, bool, error)
	RejectedRecord(ctx context.Context, key Key) (*Record, error)
	// AddAliases names key under aliases that are still free; an alias
	// that already names a record is never moved. The key keeps the newest
	// 64 aliases added this way.
	AddAliases(ctx context.Context, key Key, aliases []Alias) error
}

// NZBIdentityLookup finds an unambiguous exact release name and size.
type NZBIdentityLookup interface {
	ByNZBName(ctx context.Context, name string, size int64) (Key, bool, error)
}

// Stats for the console.
type Stats struct {
	Titles          int
	Releases        int
	Bytes           int64
	CapBytes        int64
	GrabsAvoided    int64
	SearchesAvoided int64
}

// Store is the vault.
type Store interface {
	Put(ctx context.Context, r PutRequest) (Key, error)
	Get(ctx context.Context, key Key) (*Record, error)
	ByAlias(ctx context.Context, indexerID, releaseID string) (Key, bool, error)
	Search(ctx context.Context, req core.SearchRequest) ([]Entry, error)
	Entry(ctx context.Context, key Key) (Entry, error)
	SetLayout(ctx context.Context, key Key, l Layout) error
	MarkHealth(ctx context.Context, key Key, h Health) error
	Touch(ctx context.Context, key Key, avoided bool) error // a use; avoided = a grab/search was saved
	Purge(ctx context.Context, key Key) error
	Stats(ctx context.Context) (Stats, error)
}

// VersionSourcePage is a request's stored, healthy Usenet descriptors.
// The boolean distinguishes a known empty result from an uncovered lookup.
type VersionSourcePage func(core.SearchRequest) ([]Entry, bool)

// VersionSourcePageReader batches descriptor lookups for display menus.
type VersionSourcePageReader interface {
	ReadVersionSourcePage(context.Context, []core.SearchRequest) (VersionSourcePage, error)
}

// ObservedHealthWriter updates health only if it still matches the entry
// read before verification. A superseded observation is a successful no-op.
type ObservedHealthWriter interface {
	MarkHealthIfUnchanged(ctx context.Context, observed Entry, health Health) (bool, error)
}

// ReleaseFor turns an index row into a resolver candidate.
func ReleaseFor(e Entry) core.Release {
	r := core.Release{
		ID: "vault-" + string(e.Key), GUID: "vault:" + string(e.Key), Indexer: "Library", IndexerID: IndexerID,
		Name: e.Name, Size: e.Size, PubDate: e.Added, Info: e.Info,
	}
	if e.Kind == KindUsenet && e.CacheID != "" {
		r.ID = e.CacheID
	}
	r.Protocol = core.ProtocolUsenet
	if e.Kind == KindUsenet {
		r.ContentID = string(nzbContentKey(e.Key))
	}
	if e.Kind == KindTorrent {
		r.Protocol = core.ProtocolTorrent
		if len(e.Key) > 3 {
			r.InfoHash = string(e.Key[3:])
		}
	}
	return r
}

// KeyOf returns the vault key of a vault release, or "".
// Pack targets rewrite release IDs (core.TargetReleaseID); the untargeted
// pack ID is used when set.
func KeyOf(r core.Release) Key {
	if r.IndexerID != IndexerID {
		return ""
	}
	if k, ok := strings.CutPrefix(r.GUID, "vault:"); ok && k != "" {
		return Key(k)
	}
	id := r.ID
	if r.Target != nil && r.Target.PackID != "" {
		id = r.Target.PackID
	}
	if len(id) <= len("vault-") || id[:len("vault-")] != "vault-" {
		return ""
	}
	return Key(id[len("vault-"):])
}

// Sealer seals secrets at rest (the config sealer).
type Sealer interface {
	Seal(name string, plain []byte) (string, error)
	Unseal(name, sealed string) ([]byte, error)
}

// Verifier proves a release's articles are still retrievable. Bound to
// W119's (*usenet.Fetcher).VerifyArticles, which distrusts lying STAT.
type Verifier interface {
	VerifyArticles(ctx context.Context, ids []string, groups []string) (bool, error)
}

// Options open a vault.
type Options struct {
	Dir      string  // <cacheDir>/vault, or the NAS cache dir's vault/ when shared
	DB       *sql.DB // server database (index only)
	Sealer   Sealer
	NodeID   string // this node (holders); "" on a standalone server
	Shared   bool   // Dir is on the shared NAS (one copy for the cluster)
	CapBytes int64  // payload cap; 0 = no limit (config Cache.LibraryBudgetBytes)
	Logger   *slog.Logger
	Now      func() time.Time
	Events   *events.Bus
	// PinnedReleases reads the owner and playback pins for quota eviction.
	PinnedReleases func(context.Context, *sql.Tx) ([]core.Release, error)
}

// Capper changes the payload cap at run time (0 = no limit).
type Capper interface {
	SetCapBytes(n int64)
}

// ErrNotImplemented is returned by placeholders during the build.
var ErrNotImplemented = errors.New("vault: not implemented yet")

// Migrator imports a directory of NZBs (Ether's pre-vault NZB cache or an
// export). Crash-safe and idempotent: import, verify count and bytes, then
// delete; never delete after a partial import. Files of the old cache are
// named <hex>.nzb, where hex is newznab's old disk key; each import records
// the alias (LegacyAliasIndexer, hex) so a release cached before the vault
// is found without a grab.
type Migrator interface {
	MigrateDir(ctx context.Context, dir string) error
}

// LegacyAliasIndexer is the alias namespace of migrated pre-vault NZBs.
const LegacyAliasIndexer = "legacy:nzb"

// PluginNZBAliasIndexer is the legacy lookup namespace for plugin documents.
const PluginNZBAliasIndexer = "plugin:nzb"

// ReplicaStore is what the cluster layer needs from a node-local vault.
type ReplicaStore interface {
	Store
	SpeedSampleKeys(context.Context) ([]Key, error)
	NZBIdentityLookup
	// ReadFrame returns the record's stored compressed frame.
	ReadFrame(ctx context.Context, key Key) ([]byte, error)
	// InstallFrame verifies the frame's CRC and content key, appends it to
	// this node's pack and records this node as a holder, atomically.
	InstallFrame(ctx context.Context, key Key, frame []byte) error
	Holders(ctx context.Context, key Key) ([]string, error)
	DropCache()
	Compact(ctx context.Context) error
}

// Chooser records that a stored release won resolution for a profile
// (winner-only fingerprint update; called after newznab's Put and on alias
// hits).
type Chooser interface {
	MarkChosen(ctx context.Context, key Key, profileFP string) error
}

// Membership answers, in one batched query, which releases the vault holds,
// in input order. A vault release matches by key, others by the
// (IndexerID, ID) alias, and rows without an indexer id by the legacy alias.
type Membership interface {
	Kept(ctx context.Context, releases []core.Release) ([]bool, error)
}

// SearchCounter counts indexer searches the library made unnecessary (the
// resolver's fast path), separately from grabs avoided (Touch).
type SearchCounter interface {
	SearchAvoided(ctx context.Context, key Key) error
}

// TrackStore persists and reads probed container tracks for vaulted releases.
type TrackStore interface {
	Tracks(ctx context.Context, key Key, season, episode int) (core.MediaInfo, bool, error)
	SetTracks(ctx context.Context, key Key, season, episode int, info core.MediaInfo) error
}

// TrackTarget identifies the same file or episode record as TrackStore.Tracks.
type TrackTarget struct {
	Key             Key
	Season, Episode int
}

type BatchTrackStore interface {
	TracksMany(context.Context, []TrackTarget) (map[TrackTarget]core.MediaInfo, error)
}

// AliasResolver maps candidate releases to their vault keys in one batched
// query without grabbing NZBs or touching pack files.
type AliasResolver interface {
	KeysFor(ctx context.Context, releases []core.Release) (map[string]Key, error)
}

// Holder temporarily protects in-flight releases or vault keys from quota
// eviction while a request is resolving, inspecting, or opening them. The
// returned function releases the hold and is safe to call more than once.
type Holder interface {
	Hold(ids ...string) func()
}

// Hold protects ids from quota eviction until the returned function is called.
// It returns a no-op when s is nil or does not implement Holder.
func Hold(s Store, ids ...string) func() {
	if h, ok := s.(Holder); ok {
		return h.Hold(ids...)
	}
	return func() {}
}

// HoldRelease protects r's vault key and release aliases from quota eviction
// until the returned function is called.
func HoldRelease(s Store, r core.Release) func() {
	return Hold(s, releaseHoldIDs(r)...)
}

func releaseHoldIDs(r core.Release) []string {
	ids := make([]string, 0, 5)
	if r.ID != "" {
		ids = append(ids, r.ID)
	}
	if r.Target != nil && r.Target.PackID != "" {
		ids = append(ids, r.Target.PackID)
	}
	if key := KeyOf(r); key != "" {
		ids = append(ids, string(key))
	}
	if r.ContentID != "" {
		ids = append(ids, r.ContentID)
	}
	if r.InfoHash != "" {
		ids = append(ids, string(TorrentKey(strings.ToLower(r.InfoHash))))
	}
	return ids
}
