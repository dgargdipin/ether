package cluster

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5"
)

func TestRemoteCompatibleRange(t *testing.T) {
	tests := []struct {
		name            string
		protocolVersion uint32
		minVersion      uint32
		maxVersion      uint32
		want            bool
	}{
		{name: "zero bounds and zero protocol", protocolVersion: 0, minVersion: 0, maxVersion: 0, want: false},
		{name: "zero bounds with nonzero protocol", protocolVersion: 1, minVersion: 0, maxVersion: 0, want: false},
		{name: "zero min bound", protocolVersion: 1, minVersion: 0, maxVersion: 2, want: false},
		{name: "zero max bound", protocolVersion: 1, minVersion: 1, maxVersion: 0, want: false},
		{name: "inverted bounds matching min", protocolVersion: 3, minVersion: 3, maxVersion: 2, want: false},
		{name: "inverted bounds matching max", protocolVersion: 2, minVersion: 3, maxVersion: 2, want: false},
		{name: "zero protocol with valid range", protocolVersion: 0, minVersion: 1, maxVersion: 2, want: false},
		{name: "below min", protocolVersion: 1, minVersion: 2, maxVersion: 3, want: false},
		{name: "at min (N-1 boundary)", protocolVersion: 2, minVersion: 2, maxVersion: 3, want: true},
		{name: "inside range", protocolVersion: 3, minVersion: 2, maxVersion: 4, want: true},
		{name: "at max (N boundary)", protocolVersion: 3, minVersion: 2, maxVersion: 3, want: true},
		{name: "above max", protocolVersion: 4, minVersion: 2, maxVersion: 3, want: false},
		{name: "single version match", protocolVersion: 2, minVersion: 2, maxVersion: 2, want: true},
		{name: "single version mismatch", protocolVersion: 1, minVersion: 2, maxVersion: 2, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n := Node{ProtocolVersion: tc.protocolVersion}
			if got := n.RemoteCompatibleRange(tc.minVersion, tc.maxVersion); got != tc.want {
				t.Fatalf("Node{ProtocolVersion: %d}.RemoteCompatibleRange(%d, %d) = %v, want %v",
					tc.protocolVersion, tc.minVersion, tc.maxVersion, got, tc.want)
			}
		})
	}

	// RemoteCompatible(v) must agree with RemoteCompatibleRange(v, v) for all versions.
	for pv := uint32(0); pv <= 3; pv++ {
		n := Node{ProtocolVersion: pv}
		for v := uint32(0); v <= 3; v++ {
			if got, want := n.RemoteCompatible(v), n.RemoteCompatibleRange(v, v); got != want {
				t.Fatalf("Node{ProtocolVersion: %d}: RemoteCompatible(%d)=%v != RemoteCompatibleRange(%d,%d)=%v",
					pv, v, got, v, v, want)
			}
		}
	}
}

func TestStepDownGraceDefault(t *testing.T) {
	p, err := NewPostgres(Options{
		DB:     store.OpenTest(t),
		Local:  Local{Identity: Identity{NodeID: "node-a", Name: "node-a"}},
		Logger: discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.o.StepDownGrace != 5*time.Second {
		t.Fatalf("default StepDownGrace = %v, want 5s", p.o.StepDownGrace)
	}
}

func TestStepDownWaitsForLeaderWorkersBeforeLockRelease(t *testing.T) {
	db := store.OpenTest(t)
	p, err := NewPostgres(Options{
		DB:            db,
		Local:         Local{Identity: Identity{NodeID: "node-a", Name: "node-a"}},
		StepDownGrace: 2 * time.Second,
		Logger:        discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cluster_leader(id, epoch, node_id, acquired_at) VALUES(1, 1, 'node-a', ?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	p.lead.set(true, 1)

	runCtx, cancelRun := context.WithCancel(context.Background())
	workerStarted := make(chan struct{})
	workerCancelled := make(chan struct{})
	allowWorkerExit := make(chan struct{})
	var releaseOnce sync.Once
	releaseWorker := func() { releaseOnce.Do(func() { close(allowWorkerExit) }) }
	workerExited := make(chan struct{})
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		p.RunAsLeader(runCtx, "singleton-job", func(jctx context.Context) {
			close(workerStarted)
			<-jctx.Done()
			close(workerCancelled)
			<-allowWorkerExit
			close(workerExited)
		})
	}()
	defer func() {
		releaseWorker()
		cancelRun()
		<-runDone
	}()

	select {
	case <-workerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("leader worker did not start")
	}

	stepDone := make(chan struct{})
	go func() {
		defer close(stepDone)
		p.stepDown(context.Background(), nil, "rolling handoff", nil)
	}()

	select {
	case <-workerCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("stepDown did not revoke leadership and cancel worker context first")
	}
	if p.IsLeader() {
		t.Fatal("local leadership still true while waiting for workers")
	}

	// While the worker has not yet returned, stepDown must still be waiting
	// and must not have cleared cluster_leader yet.
	time.Sleep(50 * time.Millisecond)
	select {
	case <-stepDone:
		t.Fatal("stepDown completed before RunAsLeader worker returned")
	default:
	}
	var leaderID string
	if err := db.QueryRow(`SELECT node_id FROM cluster_leader WHERE id=1`).Scan(&leaderID); err != nil {
		t.Fatal(err)
	}
	if leaderID != "node-a" {
		t.Fatalf("cluster_leader cleared before worker exited: node_id=%q", leaderID)
	}

	// Let the worker return; stepDown must now finish and clear cluster_leader.
	releaseWorker()
	select {
	case <-workerExited:
	case <-time.After(2 * time.Second):
		t.Fatal("leader worker did not exit")
	}
	select {
	case <-stepDone:
	case <-time.After(2 * time.Second):
		t.Fatal("stepDown did not finish after leader worker exited")
	}
	if err := db.QueryRow(`SELECT node_id FROM cluster_leader WHERE id=1`).Scan(&leaderID); err != nil {
		t.Fatal(err)
	}
	if leaderID != "" {
		t.Fatalf("cluster_leader not cleared after worker exited: node_id=%q", leaderID)
	}
}

func TestStepDownGraceBoundsStuckWorker(t *testing.T) {
	db := store.OpenTest(t)
	grace := 80 * time.Millisecond
	p, err := NewPostgres(Options{
		DB:            db,
		Local:         Local{Identity: Identity{NodeID: "node-a", Name: "node-a"}},
		StepDownGrace: grace,
		Logger:        discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cluster_leader(id, epoch, node_id, acquired_at) VALUES(1, 1, 'node-a', ?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	p.lead.set(true, 1)

	runCtx, cancelRun := context.WithCancel(context.Background())
	workerStarted := make(chan struct{})
	unblockStuck := make(chan struct{})
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		p.RunAsLeader(runCtx, "stuck-job", func(context.Context) {
			close(workerStarted)
			<-unblockStuck
		})
	}()
	defer func() {
		close(unblockStuck)
		cancelRun()
		<-runDone
	}()

	select {
	case <-workerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("stuck leader worker did not start")
	}

	start := time.Now()
	p.stepDown(context.Background(), nil, "bounded handoff", nil)
	elapsed := time.Since(start)

	if p.IsLeader() {
		t.Fatal("local leadership not revoked")
	}
	if elapsed < grace/2 {
		t.Fatalf("stepDown returned too early (%v < %v)", elapsed, grace/2)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("stepDown exceeded grace bound (%v)", elapsed)
	}
	var leaderID string
	if err := db.QueryRow(`SELECT node_id FROM cluster_leader WHERE id=1`).Scan(&leaderID); err != nil {
		t.Fatal(err)
	}
	if leaderID != "" {
		t.Fatalf("cluster_leader not cleared after grace elapsed: node_id=%q", leaderID)
	}
}

func newClosedConnConfig(t *testing.T) *pgx.ConnConfig {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	cfg, err := pgx.ParseConfig("postgres://ether@" + ln.Addr().String() + "/ether?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestStepDownMethodWaitsForCompletion(t *testing.T) {
	db := store.OpenTest(t)
	p, err := NewPostgres(Options{
		DB:               db,
		Local:            Local{Identity: Identity{NodeID: "node-a", Name: "node-a"}},
		ElectionInterval: time.Hour,
		StepDownGrace:    2 * time.Second,
		Logger:           discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p.connCfg = newClosedConnConfig(t)
	if _, err := db.Exec(`INSERT INTO cluster_leader(id, epoch, node_id, acquired_at) VALUES(1, 1, 'node-a', ?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	p.lead.set(true, 1)

	runCtx, cancelRun := context.WithCancel(context.Background())
	workerStarted := make(chan struct{})
	workerCancelled := make(chan struct{})
	allowWorkerExit := make(chan struct{})
	var releaseOnce sync.Once
	releaseWorker := func() { releaseOnce.Do(func() { close(allowWorkerExit) }) }
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		p.RunAsLeader(runCtx, "singleton-job", func(jctx context.Context) {
			close(workerStarted)
			<-jctx.Done()
			close(workerCancelled)
			<-allowWorkerExit
		})
	}()

	loopCtx, cancelLoop := context.WithCancel(context.Background())
	electionDone := make(chan struct{})
	p.runMu.Lock()
	p.started = true
	p.cancel = cancelLoop
	p.electionDone = electionDone
	p.runMu.Unlock()
	p.wg.Add(1)
	go p.electionLoop(loopCtx, electionDone)
	defer func() {
		releaseWorker()
		cancelLoop()
		p.wg.Wait()
		cancelRun()
		<-runDone
	}()

	select {
	case <-workerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("leader worker did not start")
	}

	stepReturned := make(chan struct{})
	go func() {
		defer close(stepReturned)
		p.StepDown(context.Background())
	}()

	select {
	case <-workerCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("StepDown did not cancel leader worker")
	}

	// StepDown must not return just because p.lead.set(false, 0) flipped.
	time.Sleep(50 * time.Millisecond)
	select {
	case <-stepReturned:
		t.Fatal("StepDown returned before worker exited and cluster_leader was cleared")
	default:
	}

	var leaderID string
	if err := db.QueryRow(`SELECT node_id FROM cluster_leader WHERE id=1`).Scan(&leaderID); err != nil {
		t.Fatal(err)
	}
	if leaderID != "node-a" {
		t.Fatalf("cluster_leader cleared before worker exited: node_id=%q", leaderID)
	}

	releaseWorker()
	select {
	case <-stepReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("StepDown did not return after worker exited")
	}
	if p.IsLeader() {
		t.Fatal("still leading after StepDown returned")
	}
	if err := db.QueryRow(`SELECT node_id FROM cluster_leader WHERE id=1`).Scan(&leaderID); err != nil {
		t.Fatal(err)
	}
	if leaderID != "" {
		t.Fatalf("cluster_leader not cleared when StepDown returned: node_id=%q", leaderID)
	}
}

func TestStepDownMethodHonorsContextTimeout(t *testing.T) {
	db := store.OpenTest(t)
	p, err := NewPostgres(Options{
		DB:               db,
		Local:            Local{Identity: Identity{NodeID: "node-a", Name: "node-a"}},
		ElectionInterval: time.Hour,
		StepDownGrace:    5 * time.Second,
		Logger:           discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p.connCfg = newClosedConnConfig(t)
	if _, err := db.Exec(`INSERT INTO cluster_leader(id, epoch, node_id, acquired_at) VALUES(1, 1, 'node-a', ?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	p.lead.set(true, 1)

	runCtx, cancelRun := context.WithCancel(context.Background())
	workerStarted := make(chan struct{})
	unblockStuck := make(chan struct{})
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		p.RunAsLeader(runCtx, "stuck-job", func(context.Context) {
			close(workerStarted)
			<-unblockStuck
		})
	}()

	loopCtx, cancelLoop := context.WithCancel(context.Background())
	electionDone := make(chan struct{})
	p.runMu.Lock()
	p.started = true
	p.cancel = cancelLoop
	p.electionDone = electionDone
	p.runMu.Unlock()
	p.wg.Add(1)
	go p.electionLoop(loopCtx, electionDone)
	defer func() {
		close(unblockStuck)
		cancelLoop()
		p.wg.Wait()
		cancelRun()
		<-runDone
	}()

	select {
	case <-workerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("stuck leader worker did not start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	p.StepDown(ctx)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("StepDown did not honor ctx timeout (elapsed=%v)", elapsed)
	}
}

func TestBeatSync(t *testing.T) {
	db := store.OpenTest(t)
	var (
		draining    atomic.Bool
		proto       atomic.Uint32
		blockBeat   atomic.Bool
		beatEntered = make(chan struct{})
		releaseBeat = make(chan struct{})
		enterOnce   sync.Once
		releaseOnce sync.Once
	)
	unblockBeat := func() {
		blockBeat.Store(false)
		releaseOnce.Do(func() { close(releaseBeat) })
	}
	proto.Store(1)

	p, err := NewPostgres(Options{
		DB: db,
		Local: Local{
			Identity: Identity{NodeID: "node-a", Name: "node-a"},
			Version:  "0.4.2-test",
			Draining: draining.Load,
			Protocol: proto.Load,
			Caps: func() Caps {
				if blockBeat.Load() {
					enterOnce.Do(func() { close(beatEntered) })
					<-releaseBeat
				}
				return Caps{}
			},
		},
		HeartbeatInterval: time.Hour,
		Logger:            discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Before Start, BeatSync must return an error promptly without hanging.
	if err := p.BeatSync(context.Background()); err == nil {
		t.Fatal("BeatSync before Start succeeded; want error")
	}

	// Start heartbeatLoop with a long interval so only BeatSync triggers writes.
	loopCtx, cancelLoop := context.WithCancel(context.Background())
	beatDone := make(chan struct{})
	p.runMu.Lock()
	p.started = true
	p.cancel = cancelLoop
	p.beatLoopDone = beatDone
	p.runMu.Unlock()
	p.wg.Add(1)
	go p.heartbeatLoop(loopCtx, beatDone)
	defer func() {
		unblockBeat()
		_ = p.Close()
	}()

	// 1. Initial synchronous flush persists current state.
	if err := p.BeatSync(context.Background()); err != nil {
		t.Fatalf("initial BeatSync: %v", err)
	}
	nodes, err := p.AllNodes(context.Background())
	if err != nil || len(nodes) != 1 {
		t.Fatalf("AllNodes after initial BeatSync: nodes=%+v err=%v", nodes, err)
	}
	if nodes[0].Draining || nodes[0].ProtocolVersion != 1 {
		t.Fatalf("unexpected initial state: %+v", nodes[0])
	}

	// 2. State update is visible immediately once BeatSync returns.
	draining.Store(true)
	proto.Store(2)
	if err := p.BeatSync(context.Background()); err != nil {
		t.Fatalf("second BeatSync: %v", err)
	}
	nodes, err = p.AllNodes(context.Background())
	if err != nil || len(nodes) != 1 {
		t.Fatalf("AllNodes after second BeatSync: nodes=%+v err=%v", nodes, err)
	}
	if !nodes[0].Draining || nodes[0].ProtocolVersion != 2 {
		t.Fatalf("BeatSync did not flush updated state: %+v", nodes[0])
	}

	// 3. Pre-cancelled context returns immediately.
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := p.BeatSync(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("BeatSync with cancelled ctx = %v, want context.Canceled", err)
	}

	// 4. Context timeout while heartbeat write is in flight (and while another
	// caller queues behind it) returns context.DeadlineExceeded without
	// deadlocking heartbeatLoop.
	blockBeat.Store(true)
	shortCtx1, cancelShort1 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	err = p.BeatSync(shortCtx1)
	cancelShort1()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first blocked BeatSync = %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-beatEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeatLoop did not enter beat")
	}

	shortCtx2, cancelShort2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	err = p.BeatSync(shortCtx2)
	cancelShort2()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second blocked BeatSync = %v, want context.DeadlineExceeded", err)
	}

	unblockBeat()
	if err := p.BeatSync(context.Background()); err != nil {
		t.Fatalf("BeatSync after unblocking: %v", err)
	}

	// 5. After Close, BeatSync returns an error promptly without hanging.
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.BeatSync(context.Background()); err == nil {
		t.Fatal("BeatSync after Close succeeded; want error")
	}
}

func TestPostgresStepDownHandsOffAfterWorkerExits(t *testing.T) {
	node := pgCluster(t)
	a := node("node-a", func(o *Options) {
		o.StepDownHold = 3 * time.Second
		o.StepDownGrace = 3 * time.Second
	})
	waitFor(t, "node-a leads", 5*time.Second, a.IsLeader)

	runCtx, cancelRun := context.WithCancel(context.Background())
	workerStarted := make(chan struct{})
	workerCancelled := make(chan struct{})
	allowExit := make(chan struct{})
	var releaseOnce sync.Once
	releaseWorker := func() { releaseOnce.Do(func() { close(allowExit) }) }
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		a.RunAsLeader(runCtx, "singleton-job", func(jctx context.Context) {
			close(workerStarted)
			<-jctx.Done()
			close(workerCancelled)
			<-allowExit
		})
	}()
	defer func() {
		releaseWorker()
		cancelRun()
		<-runDone
	}()

	select {
	case <-workerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("leader worker did not start")
	}

	b := node("node-b", nil)
	if err := a.BeatSync(context.Background()); err != nil {
		t.Fatalf("BeatSync on active Postgres cluster: %v", err)
	}

	stepReturned := make(chan struct{})
	go func() {
		defer close(stepReturned)
		a.StepDown(context.Background())
	}()

	select {
	case <-workerCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("StepDown did not cancel node-a leader worker")
	}

	// While node-a's worker is still finishing, node-b must NOT acquire the
	// PostgreSQL advisory lock and a.StepDown must NOT return yet.
	time.Sleep(300 * time.Millisecond)
	if b.IsLeader() {
		t.Fatal("node-b acquired leadership before node-a's RunAsLeader worker exited")
	}
	select {
	case <-stepReturned:
		t.Fatal("StepDown returned before node-a's RunAsLeader worker exited")
	default:
	}

	releaseWorker()
	select {
	case <-stepReturned:
	case <-time.After(3 * time.Second):
		t.Fatal("StepDown did not return after node-a's worker exited")
	}
	waitFor(t, "node-b takes over", 5*time.Second, b.IsLeader)
}
