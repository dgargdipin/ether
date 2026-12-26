package sessions

import (
	"context"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	downloadDeciding   = "deciding"
	downloadWaiting    = "waiting"
	downloadProcessing = "processing"
	downloadAvailable  = "available"
	downloadError      = "error"
	downloadExpired    = "expired"
	downloadDone       = "done" // queue-level only
)

const maxEmptyDownloadQueues = 512

type DownloadQueueStore struct {
	Mu        sync.Mutex
	Queues    map[int64]*DownloadQueue
	ByClient  map[string]int64 // "UserID\x00clientID" -> queue ID
	NextQueue int64
	NextItem  int64
	NextRun   int64
	Wake      chan struct{}
	// Workers retain their slot through cancellation until remux cleanup is done.
	workers    map[*DownloadItem]struct{}
	restarting map[*DownloadItem]struct{}
	empty      *lru.Cache[int64, *DownloadQueue]
	// stored is the snapshot the database holds, as last read or written
	// (storedKnown); the writer skips a snapshot equal to it.
	storeMu     sync.Mutex
	stored      []byte
	storedKnown bool
}

func NewDownloadQueueStore() *DownloadQueueStore {
	st := &DownloadQueueStore{Wake: make(chan struct{}, 1), Queues: map[int64]*DownloadQueue{}, ByClient: map[string]int64{}, workers: make(map[*DownloadItem]struct{}), restarting: make(map[*DownloadItem]struct{})}
	st.empty = lru.New(lru.Options[int64, *DownloadQueue]{
		MaxEntries: maxEmptyDownloadQueues,
		OnEvict:    func(_ int64, q *DownloadQueue) { st.deleteQueueLocked(q) },
	})
	return st
}

func downloadClientKey(userID int64, clientID string) string {
	return strconv.FormatInt(userID, 10) + "\x00" + clientID
}

func (st *DownloadQueueStore) deleteQueueLocked(q *DownloadQueue) {
	delete(st.Queues, q.ID)
	delete(st.ByClient, downloadClientKey(q.UserID, q.ClientID))
}

func (st *DownloadQueueStore) QueueFor(UserID int64, ClientID string, create bool) *DownloadQueue {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	k := downloadClientKey(UserID, ClientID)
	if ID, ok := st.ByClient[k]; ok {
		st.empty.Get(ID)
		return st.Queues[ID]
	}
	if !create {
		return nil
	}
	st.NextQueue++
	q := &DownloadQueue{ID: st.NextQueue, UserID: UserID, ClientID: ClientID}
	st.Queues[q.ID] = q
	st.ByClient[k] = q.ID
	st.empty.Add(q.ID, q)
	return q
}

// QueueByID returns the queue when it belongs to this User and client.
func (st *DownloadQueueStore) QueueByID(ID, UserID int64, ClientID string) *DownloadQueue {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	q := st.Queues[ID]
	if q == nil || q.UserID != UserID || q.ClientID != ClientID {
		return nil
	}
	st.empty.Get(ID)
	return q
}

// Download decisions depend on profile restrictions and ordered encoder
// preferences as well as the requested quality. Ignore transport and display
// fields that can change while the same device polls its queue.
func sameDownloadRequest(it *DownloadItem, key core.RatingKey, caps core.ClientCaps, burn bool) bool {
	if it.Key != key || it.Burn != burn {
		return false
	}
	previous := it.Caps
	previous.ClientIP, caps.ClientIP = "", ""
	previous.DeviceName, caps.DeviceName = "", ""
	return reflect.DeepEqual(previous, caps)
}

// Add checks for duplicates and admits a new item before publishing it to
// the queue. The queue admission lock keeps duplicates from reserving quota twice.
func (st *DownloadQueueStore) Add(q *DownloadQueue, u *core.User, t core.Title, caps core.ClientCaps, burn bool, admit func() (booking core.DownloadBooking, refusal string)) *DownloadItem {
	q.Admission.Lock()
	defer q.Admission.Unlock()
	st.Mu.Lock()
	if st.Queues[q.ID] != q {
		st.Mu.Unlock()
		return nil
	}
	// Keep this queue indexed while quota admission runs without st.Mu.
	st.empty.Remove(q.ID)
	for _, it := range q.Items {
		if sameDownloadRequest(it, t.Key, caps, burn) &&
			it.Status != downloadError && it.Status != downloadExpired {
			st.Mu.Unlock()
			return it
		}
	}
	st.NextItem++
	it := &DownloadItem{
		ID: st.NextItem, QueueID: q.ID, Key: t.Key, Title: t.Title,
		Caps: caps, User: u, Status: downloadDeciding, Bandwidth: caps.MaxBitrateKbps,
		Burn: burn,
	}
	st.Mu.Unlock()
	it.Booking, it.Error = admit()
	if it.Error != "" {
		it.Status = downloadError
	}
	st.Mu.Lock()
	q.Items = append(q.Items, it)
	st.Mu.Unlock()
	return it
}

// StartReady atomically reserves each eligible run before any worker starts.
func (st *DownloadQueueStore) StartReady(ctx context.Context, perUser int, allowed func(*core.User) bool) []DownloadStart {
	if ctx.Err() != nil {
		return nil
	}
	if perUser <= 0 {
		perUser = 1
	}
	var jobs []DownloadStart
	st.Mu.Lock()
	active := map[int64]int{}
	for it := range st.workers {
		active[it.User.ID]++
	}
	for _, q := range st.Queues {
		for _, it := range q.Items {
			_, running := st.workers[it]
			_, restarting := st.restarting[it]
			if running || restarting || it.Started || !allowed(it.User) || (it.Status != downloadDeciding && it.Status != downloadWaiting) {
				continue
			}
			if active[it.User.ID] >= perUser {
				it.Status = downloadWaiting
				continue
			}
			ctx, cancel := context.WithCancel(ctx)
			st.NextRun++
			it.Cancel = cancel
			it.Started = true
			it.Status = downloadDeciding
			it.Run = st.NextRun
			st.workers[it] = struct{}{}
			active[it.User.ID]++
			jobs = append(jobs, DownloadStart{Item: it, Context: ctx, Run: it.Run})
		}
	}
	st.Mu.Unlock()
	return jobs
}

// FinishRun releases a worker's slot after its processing and cleanup return.
func (st *DownloadQueueStore) FinishRun(it *DownloadItem) {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	delete(st.workers, it)
	if it.Cancel != nil {
		it.Cancel()
		it.Cancel = nil
	}
}

// Expire clears retained artifacts under the queue lock; callers release files
// after unlocking, keeping I/O outside the queue's state transition.
func (st *DownloadQueueStore) Expire(now time.Time, expiry time.Duration) []string {
	if expiry <= 0 {
		expiry = 24 * time.Hour
	}
	var paths []string
	st.Mu.Lock()
	for _, q := range st.Queues {
		for _, it := range q.Items {
			if it.Status == downloadAvailable && it.Path != "" && now.After(it.ReadyAt.Add(expiry)) {
				paths = append(paths, it.Path)
				it.Path, it.Size = "", 0
				it.Status = downloadExpired
			}
		}
	}
	st.Mu.Unlock()
	return paths
}

// StopForRestart cancels the active runs and makes them eligible for a
// fresh reservation when the frontend resumes scheduling.
func (st *DownloadQueueStore) StopForRestart() {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	for _, q := range st.Queues {
		for _, it := range q.Items {
			if it.Cancel != nil {
				it.Cancel()
				it.Cancel = nil
			}
			if it.Started && (it.Status == downloadDeciding || it.Status == downloadWaiting || it.Status == downloadProcessing) {
				it.Status, it.Started, it.Progress = downloadWaiting, false, 0
			}
		}
	}
}

func (st *DownloadQueueStore) Remove(q *DownloadQueue, ids []int64) []*DownloadItem {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	keep := q.Items[:0]
	var removed []*DownloadItem
	for _, it := range q.Items {
		drop := false
		for _, id := range ids {
			if it.ID == id {
				drop = true
			}
		}
		if drop {
			if it.Cancel != nil {
				it.Cancel()
				it.Cancel = nil
			}
			removed = append(removed, it)
		} else {
			keep = append(keep, it)
		}
	}
	clear(q.Items[len(keep):])
	q.Items = keep
	if len(removed) > 0 && len(keep) == 0 {
		// Clients may poll or refill the same queue after deleting its last
		// item. Keep that ID in the bounded idle pool.
		st.empty.Add(q.ID, q)
	}
	return removed
}

// BeginRestart cancels current runs and keeps the items out of scheduling until
// the caller finishes checking quota. The caller holds q.Admission.
func (st *DownloadQueueStore) BeginRestart(q *DownloadQueue, ids []int64) (items []*DownloadItem, paths []string, conflict bool) {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	selected := make(map[*DownloadItem]struct{}, len(ids))
	for _, id := range ids {
		it := q.Item(id)
		if it == nil {
			continue
		}
		for _, other := range q.Items {
			if other == it || !sameDownloadRequest(other, it.Key, it.Caps, it.Burn) {
				continue
			}
			_, running := st.workers[other]
			_, restarting := selected[other]
			if running || restarting || (other.Status != downloadError && other.Status != downloadExpired) {
				return nil, nil, true
			}
		}
		selected[it] = struct{}{}
	}
	for _, id := range ids {
		it := q.Item(id)
		if it == nil {
			continue
		}
		if _, pending := st.restarting[it]; pending {
			continue
		}
		st.restarting[it] = struct{}{}
		items = append(items, it)
		if it.Cancel != nil {
			it.Cancel()
			it.Cancel = nil
		}
		if it.Path != "" {
			paths = append(paths, it.Path)
		}
		it.Path, it.Size, it.ReadyAt = "", 0, time.Time{}
		it.VideoCodec, it.AudioCodec, it.Duration = "", "", 0
		it.Error, it.Progress, it.Started = "", 0, false
		it.Status = downloadDeciding
	}
	return items, paths, false
}

func (st *DownloadQueueStore) FinishRestart(it *DownloadItem, booking core.DownloadBooking, refusal string) {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	it.Booking, it.Error = booking, refusal
	if refusal != "" {
		it.Status = downloadError
	}
	delete(st.restarting, it)
}

func (st *DownloadQueueStore) CancelItem(it *DownloadItem) string {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	if it.Cancel != nil {
		it.Cancel()
		it.Cancel = nil
	}
	path := it.Path
	it.Path = ""
	return path
}

func (st *DownloadQueueStore) Fail(ctx context.Context, it *DownloadItem, message string) {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	if ctx.Err() == nil {
		it.Status, it.Error = downloadError, message
	}
}

func (st *DownloadQueueStore) Prepared(ctx context.Context, it *DownloadItem, info core.MediaInfo) bool {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	it.Status, it.Duration = downloadWaiting, info.Duration
	if v := info.Video(); v != nil {
		it.VideoCodec = v.Codec
	}
	for _, stream := range info.Streams {
		if stream.Type == "audio" {
			it.AudioCodec = stream.Codec
			break
		}
	}
	return true
}

func (st *DownloadQueueStore) Progress(ctx context.Context, it *DownloadItem, fraction float64) {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	it.Progress = fraction
	if it.Status == downloadWaiting {
		it.Status = downloadProcessing
	}
}

func (st *DownloadQueueStore) Complete(ctx context.Context, it *DownloadItem, path string, size int64, now time.Time) bool {
	st.Mu.Lock()
	defer st.Mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	it.Path, it.Size, it.ReadyAt = path, size, now
	it.Progress, it.Status = 1, downloadAvailable
	return true
}

// Download value types live in internal/frontend
// (host_sessions_experience.go).
type DownloadItem = frontend.DownloadItem
type DownloadQueue = frontend.DownloadQueue
type DownloadStart = frontend.DownloadStart

// Lock locks the store mutex (frontend.DownloadQueueStore contract).
func (s *DownloadQueueStore) Lock() { s.Mu.Lock() }

// Unlock unlocks the store mutex.
func (s *DownloadQueueStore) Unlock() { s.Mu.Unlock() }

// WakeDownloads nudges the persistence writer without blocking.
func (s *DownloadQueueStore) WakeDownloads() {
	select {
	case s.Wake <- struct{}{}:
	default:
	}
}

// AllItems snapshots every queued item under the store lock.
func (s *DownloadQueueStore) AllItems() []*DownloadItem {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var items []*DownloadItem
	for _, q := range s.Queues {
		items = append(items, q.Items...)
	}
	return items
}
