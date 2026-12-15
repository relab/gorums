package benchkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
	"github.com/relab/gorums/internal/testutils/mock"
	"github.com/relab/gorums/internal/testutils/mockcall"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// lockedBuffer is a [bytes.Buffer] that several peers of one test can write
// at the same time.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureDiag sends the self-diagnosis of [Peer.AwaitReady] to a buffer until
// the test ends.
func captureDiag(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := new(lockedBuffer)
	orig := diagWriter
	diagWriter = buf
	t.Cleanup(func() { diagWriter = orig })
	return buf
}

// shortenReadiness sets the attempt and stall bounds of [AwaitMesh] to the
// given values until the test ends.
func shortenReadiness(t *testing.T, attempt, stall time.Duration) {
	t.Helper()
	origAttempt, origStall := meshAttemptTimeout, meshStallTimeout
	meshAttemptTimeout, meshStallTimeout = attempt, stall
	t.Cleanup(func() { meshAttemptTimeout, meshStallTimeout = origAttempt, origStall })
}

// meshPeers returns a serving Peer for each of servers.
func meshPeers(servers []*gorums.Server) []*Peer {
	peers := make([]*Peer, len(servers))
	for i, srv := range servers {
		peers[i] = NewPeer(srv)
	}
	serve(servers...)
	return peers
}

// registerPeerViewDropper registers a PeerView handler on srv that sends no
// reply to the first drop calls and a complete view to later calls. It returns
// the counter of calls left to drop, which is negative once a later call got
// an answer. Call it before srv serves.
func registerPeerViewDropper(srv *gorums.Server, drop int64) *atomic.Int64 {
	var remaining atomic.Int64
	remaining.Store(drop)
	srv.RegisterHandler("benchkit.Control.PeerView", func(_ gorums.ServerContext, _ *gorums.Message, send func(proto.Message)) error {
		if remaining.Add(-1) >= 0 {
			return nil // no reply and no error
		}
		send(PeerViewResponse_builder{}.Build())
		return nil
	})
	return &remaining
}

// TestPeerNewDistributedPeerAppliesServerOptions verifies that the server options of
// opts reach the server of [NewDistributedPeer]. Stream deduplication is the
// observable case: a peer with a lower ID than this node shares the channel of
// that peer's stream, which [gorums.Node.IsShared] reports before any peer
// connects.
func TestPeerNewDistributedPeerAppliesServerOptions(t *testing.T) {
	// Self is the higher address, so the sorted list gives it ID 2.
	remotes := []string{"127.0.0.1:0", "127.0.0.2:0"}
	tests := []struct {
		name       string
		streamMode string
		wantShared bool
	}{
		{name: "Dual"},
		{name: "Dedup", streamMode: "dedup", wantShared: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewDistributedPeer(remotes[1], remotes, Options{StreamMode: tt.streamMode}, gorumstest.InsecureDialOptions(t))
			t.Cleanup(p.Stop)
			if got := p.Server().NodeID(); got != 2 {
				t.Errorf("NodeID() = %d, want 2", got)
			}
			peer := gorumstest.PeerNode(t, p.Server().PeerConfig(), 1)
			if got := peer.IsShared(); got != tt.wantShared {
				t.Errorf("peer 1 IsShared() = %v, want %v", got, tt.wantShared)
			}
		})
	}
}

// TestPeerNewDistributedPeerPanics verifies that [NewDistributedPeer] panics
// when self is not in remotes or an address has no port.
func TestPeerNewDistributedPeerPanics(t *testing.T) {
	tests := []struct {
		name    string
		self    string
		remotes []string
		want    string
	}{
		{name: "UnknownSelf", self: "127.0.0.3:0", remotes: []string{"127.0.0.1:0", "127.0.0.2:0"}, want: "is not the address of a peer"},
		{name: "MissingPort", self: "node1", remotes: []string{"node1", "localhost:9001"}, want: "missing port in address"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("NewDistributedPeer did not panic")
				}
				if got := fmt.Sprint(r); !strings.Contains(got, tt.want) {
					t.Errorf("panic = %q, want it to contain %q", got, tt.want)
				}
			}()
			NewDistributedPeer(tt.self, tt.remotes, Options{}, gorumstest.InsecureDialOptions(t))
		})
	}
}

// TestPeerNewDistributedPeerBindsSelfIP verifies that the server of [NewDistributedPeer]
// listens on the IP address of self, as [gorums.Server.ListenAndServe] does
// for a self address with an IP host. Port 0 lets the server pick a free port,
// so the test reserves no port beforehand.
func TestPeerNewDistributedPeerBindsSelfIP(t *testing.T) {
	remotes := []string{"127.0.0.2:0", "127.0.0.1:0"}
	p := NewDistributedPeer(remotes[1], remotes, Options{}, gorumstest.InsecureDialOptions(t))
	t.Cleanup(p.Stop)
	serve(p.Server())

	var addr string
	if !gorumstest.WaitUntil(t, 2*time.Second, func() bool {
		addr = p.Server().Addr()
		_, port, err := net.SplitHostPort(addr)
		return err == nil && port != "" && port != "0"
	}) {
		t.Fatalf("listener did not bind a concrete port; Addr = %q", addr)
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("SplitHostPort(%s): %v", addr, err)
	}
	if host != "127.0.0.1" {
		t.Errorf("listener bound to host %q, want 127.0.0.1", host)
	}
	if got := p.Server().NodeID(); got != 1 {
		t.Errorf("NodeID() = %d, want 1, the index of self in the sorted remotes plus one", got)
	}
}

// TestPeerBarrierTimeout verifies that the barrier timeout grows with the run
// size, starts at the base, and is clamped for large runs.
func TestPeerBarrierTimeout(t *testing.T) {
	const (
		base       = 3 * time.Second
		perNode    = 300 * time.Millisecond
		maxTimeout = 20 * time.Second
	)
	tests := []struct {
		numNodes int
		want     time.Duration
	}{
		{0, base},
		{3, base + 3*perNode},
		{25, base + 25*perNode},
		{120, maxTimeout}, // base + 120*perNode = 39s, clamped to maxTimeout
	}
	for _, tt := range tests {
		if got := BarrierTimeout(tt.numNodes); got != tt.want {
			t.Errorf("BarrierTimeout(%d) = %v, want %v", tt.numNodes, got, tt.want)
		}
	}
	prev := BarrierTimeout(1)
	for n := 2; n <= 200; n++ {
		got := BarrierTimeout(n)
		if got < prev {
			t.Fatalf("BarrierTimeout(%d) = %v < BarrierTimeout(%d) = %v; want non-decreasing", n, got, n-1, prev)
		}
		prev = got
	}
}

// TestPeerAwaitReady verifies that [Peer.AwaitReady] passes in both stream
// modes, and that every peer then has every peer in its connected view. In
// dedup mode it passes without first waiting for all peers, and the
// lower-ID peers of node 3 then use shared inbound streams.
func TestPeerAwaitReady(t *testing.T) {
	for _, mode := range streamModes {
		t.Run(mode.name, func(t *testing.T) {
			peers := meshPeers(meshServers(t, 3, mode.opts, nil))
			if err := peers[0].AwaitReady(gorumstest.Context(t, 10*time.Second)); err != nil {
				t.Fatalf("AwaitReady: %v", err)
			}
			for _, p := range peers {
				if got := p.Server().ConnectedPeers().Size(); got != 3 {
					t.Errorf("%s: ConnectedPeers().Size() = %d, want 3", p, got)
				}
			}
			if mode.name != "Dedup" {
				return
			}
			for _, node := range peers[2].Server().PeerConfig() {
				if node.ID() < 3 && (node.IsOutbound() || !node.IsInbound()) {
					t.Errorf("node 3 to node %d: IsOutbound() = %v, IsInbound() = %v, want a shared inbound stream",
						node.ID(), node.IsOutbound(), node.IsInbound())
				}
			}
		})
	}
}

// TestPeerAwaitReadyStaggeredStartup verifies that readiness tolerates a node
// that starts serving 500 ms after its peer. Both listeners are bound up front,
// so the stagger is in when each node begins to accept streams.
func TestPeerAwaitReadyStaggeredStartup(t *testing.T) {
	servers := meshServers(t, 2, nil, nil)
	peers := []*Peer{NewPeer(servers[0]), NewPeer(servers[1])}
	serve(servers[0])
	time.AfterFunc(500*time.Millisecond, func() { serve(servers[1]) })

	ctx := gorumstest.Context(t, 5*time.Second)
	errCh := make(chan error, len(peers))
	for _, p := range peers {
		go func() { errCh <- p.AwaitReady(ctx) }()
	}
	var errs error
	for range peers {
		errs = errors.Join(errs, <-errCh)
	}
	if errs != nil {
		t.Fatalf("AwaitReady after a staggered startup: %v", errs)
	}
}

// TestPeerAwaitReadyRetriesDroppedReply verifies that readiness survives a
// peer that drops one PeerView reply: the call times out after the attempt
// bound, and a later round passes.
func TestPeerAwaitReadyRetriesDroppedReply(t *testing.T) {
	shortenReadiness(t, 300*time.Millisecond, meshStallTimeout)

	servers := meshServers(t, 2, nil, nil)
	p := NewPeer(servers[0])
	remaining := registerPeerViewDropper(servers[1], 1)
	serve(servers...)

	start := time.Now()
	if err := p.AwaitReady(gorumstest.Context(t, 10*time.Second)); err != nil {
		t.Fatalf("AwaitReady with one dropped reply: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < meshAttemptTimeout || elapsed > 5*time.Second {
		t.Errorf("AwaitReady took %v, want one lost reply to cost about one round of %v", elapsed, meshAttemptTimeout)
	}
	if got := remaining.Load(); got >= 0 {
		t.Errorf("node 2 has %d PeerView calls left to drop, want the dropped call and a later answer", got+1)
	}
}

// TestPeerAwaitReadyFailsFast verifies that readiness fails within the stall
// bound, well before a long deadline, when a peer never answers or is gone.
// The error names the peer and its address, and the self-diagnosis reports
// the bound listener, a self-dial of the advertised address, and a goroutine
// dump.
func TestPeerAwaitReadyFailsFast(t *testing.T) {
	tests := []struct {
		name  string
		node2 func(srv *gorums.Server)
	}{
		{name: "SilentPeer", node2: func(srv *gorums.Server) {
			registerPeerViewDropper(srv, math.MaxInt64)
			serve(srv)
		}},
		{name: "StoppedPeer", node2: func(srv *gorums.Server) { srv.Stop() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shortenReadiness(t, 100*time.Millisecond, 500*time.Millisecond)
			diag := captureDiag(t)

			servers := meshServers(t, 2, nil, nil)
			node1Addr, node2Addr := servers[0].Addr(), servers[1].Addr()
			p := NewPeer(servers[0])
			tt.node2(servers[1])
			serve(servers[0])

			start := time.Now()
			err := p.AwaitReady(gorumstest.Context(t, 30*time.Second))
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Errorf("AwaitReady took %v, want it to fail well before the 30s deadline", elapsed)
			}
			if err == nil {
				t.Fatal("AwaitReady = nil, want an error")
			}
			for _, want := range []string{"peers not ready", "no further node reported a complete view", "node 2 (" + node2Addr + ")"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("AwaitReady error %q does not contain %q", err, want)
				}
			}
			got := diag.String()
			for _, want := range []string{"listener bound to ", "self-dial " + node1Addr + " ok", "goroutine dump"} {
				if !strings.Contains(got, want) {
					t.Errorf("self-diagnosis does not contain %q; got:\n%s", want, got)
				}
			}
		})
	}
}

// TestPeerFlushOutbound verifies that once [Peer.FlushOutbound] returns, every
// peer has handled the one-way requests sent before it.
func TestPeerFlushOutbound(t *testing.T) {
	const sends = 200
	servers := meshServers(t, 3, nil, nil)
	received := make([]atomic.Int64, len(servers))
	for i, srv := range servers {
		srv.RegisterHandler(mock.TestMethod, func(gorums.ServerContext, *gorums.Message, func(proto.Message)) error {
			received[i].Add(1)
			return nil
		})
	}
	peers := meshPeers(servers)
	ctx := gorumstest.Context(t, 10*time.Second)
	if err := peers[0].AwaitReady(ctx); err != nil {
		t.Fatalf("AwaitReady: %v", err)
	}

	cfg := peers[0].Server().PeerConfig()
	for range sends {
		if err := mockcall.Multicast(ctx, cfg, "x").Async().Wait(); err != nil {
			t.Fatalf("Multicast: %v", err)
		}
	}
	if err := peers[0].FlushOutbound(ctx); err != nil {
		t.Fatalf("FlushOutbound: %v", err)
	}
	for i := range received {
		if got := received[i].Load(); got != sends {
			t.Errorf("node %d handled %d requests before the flush returned, want %d", i+1, got, sends)
		}
	}
}

// setBenchSlack sets [benchSlack] to slack until the end of t, so a barrier
// that must time out does so without the 30 s slack of a benchmark.
func setBenchSlack(t *testing.T, slack time.Duration) {
	t.Helper()
	old := benchSlack
	benchSlack = slack
	t.Cleanup(func() { benchSlack = old })
}

// barrierRequest returns the request of barrier num with the given rounds.
func barrierRequest(num uint32, schedule []string, rounds uint32) *BarrierRequest {
	return BarrierRequest_builder{Barrier: num, Rounds: rounds, Schedule: schedule}.Build()
}

// barrierAll runs [Peer.barrier] with barrier, schedule, and rounds on
// every peer of peers at once and returns the error of each peer, in the
// order of peers.
func barrierAll(ctx context.Context, peers []*Peer, barrier uint32, schedule []string, rounds uint32) []error {
	errs := make([]error, len(peers))
	var wg sync.WaitGroup
	for i, p := range peers {
		wg.Go(func() { errs[i] = p.barrier(ctx, barrierRequest(barrier, schedule, rounds)) })
	}
	wg.Wait()
	return errs
}

// TestPeerBarrier verifies that [Peer.barrier] returns nil once every peer has
// called it, and that it returns an error that names the barrier and round
// when one peer never calls it.
func TestPeerBarrier(t *testing.T) {
	t.Run("AllCall", func(t *testing.T) {
		peers := meshPeers(meshServers(t, 3, nil, nil))
		ctx := gorumstest.Context(t, 10*time.Second)
		if err := peers[0].AwaitReady(ctx); err != nil {
			t.Fatalf("AwaitReady: %v", err)
		}
		for i, err := range barrierAll(ctx, peers, 0, nil, 1) {
			if err != nil {
				t.Errorf("%s: barrier: %v", peers[i], err)
			}
		}
	})
	t.Run("PeerNeverCalls", func(t *testing.T) {
		peers := meshPeers(meshServers(t, 2, nil, nil))
		if err := peers[0].AwaitReady(gorumstest.Context(t, 10*time.Second)); err != nil {
			t.Fatalf("AwaitReady: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		err := peers[0].barrier(ctx, barrierRequest(0, nil, 1)) // node 2 never calls barrier
		if err == nil {
			t.Fatal("barrier = nil, want an error when node 2 never calls barrier")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("barrier error = %v, want it to wrap %v", err, context.DeadlineExceeded)
		}
		for _, want := range []string{"barrier 0 round 0", "no call from node(s) [2]"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("barrier error = %q, want it to contain %q", err, want)
			}
		}
	})
	t.Run("RoundsMismatch", func(t *testing.T) {
		peers := meshPeers(meshServers(t, 2, nil, nil))
		ctx := gorumstest.Context(t, 10*time.Second)
		if err := peers[0].AwaitReady(ctx); err != nil {
			t.Fatalf("AwaitReady: %v", err)
		}
		first := make(chan error, 1)
		go func() { first <- peers[0].barrier(ctx, barrierRequest(0, nil, 1)) }()
		reached := func() bool { return peers[0].Control().FinishedPeers() == 1 && peers[1].Control().FinishedPeers() == 1 }
		if !gorumstest.WaitUntil(t, 5*time.Second, reached) {
			t.Fatal("node 1's Barrier call did not reach both servers")
		}
		second := peers[1].barrier(ctx, barrierRequest(0, nil, 2)) // 2 rounds, where node 1 runs 1
		for i, err := range []error{<-first, second} {
			if err == nil || !strings.Contains(err.Error(), "rounds") {
				t.Errorf("node %d: barrier error = %v, want the round mismatch", i+1, err)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("node %d: barrier error = %v, want it before the deadline", i+1, err)
			}
		}
	})
	t.Run("ScheduleMismatch", func(t *testing.T) {
		peers := meshPeers(meshServers(t, 2, nil, nil))
		ctx := gorumstest.Context(t, 10*time.Second)
		if err := peers[0].AwaitReady(ctx); err != nil {
			t.Fatalf("AwaitReady: %v", err)
		}
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, name := range []string{"A", "B"} {
			wg.Go(func() { errs[i] = peers[i].barrier(ctx, barrierRequest(0, []string{name}, 1)) })
		}
		wg.Wait()
		for i, err := range errs {
			if err == nil || !strings.Contains(err.Error(), "benchmarks") {
				t.Fatalf("node %d: barrier error = %v, want the schedule mismatch", i+1, err)
			}
			if strings.Contains(err.Error(), "no call from") {
				t.Errorf("node %d: barrier error = %v, want no missing peers for a failed barrier", i+1, err)
			}
		}
	})
	t.Run("AbandonedBarrierRejectsLateCall", func(t *testing.T) {
		peers := meshPeers(meshServers(t, 2, nil, nil))
		ctx := gorumstest.Context(t, 10*time.Second)
		if err := peers[0].AwaitReady(ctx); err != nil {
			t.Fatalf("AwaitReady: %v", err)
		}
		shortCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		if err := peers[0].barrier(shortCtx, barrierRequest(0, nil, 1)); err == nil {
			t.Fatal("node 1: barrier = nil, want an error when node 2 never calls barrier")
		}
		start := time.Now()
		if err := peers[1].barrier(ctx, barrierRequest(0, nil, 1)); err == nil {
			t.Fatal("node 2: barrier = nil, want an error for a barrier that node 1 abandoned")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("node 2: barrier took %v, want an error at once", elapsed)
		}
	})
	t.Run("RejectsEndedBarrier", func(t *testing.T) {
		peers := meshPeers(meshServers(t, 2, nil, nil))
		ctx := gorumstest.Context(t, 10*time.Second)
		if err := peers[0].AwaitReady(ctx); err != nil {
			t.Fatalf("AwaitReady: %v", err)
		}
		schedule := []string{"A", "B"}
		for barrier := range uint32(3) {
			for i, err := range barrierAll(ctx, peers, barrier, schedule, 2) {
				if err != nil {
					t.Fatalf("barrier %d: %s: barrier: %v", barrier, peers[i], err)
				}
			}
		}
		if err := peers[0].barrier(ctx, barrierRequest(0, schedule, 2)); err == nil || !strings.Contains(err.Error(), "ended") {
			t.Errorf("barrier call of an ended barrier = %v, want an error that it has ended", err)
		}
	})
	t.Run("InvalidRequest", func(t *testing.T) {
		peers := meshPeers(meshServers(t, 2, nil, nil))
		for name, req := range map[string]*BarrierRequest{
			"NoRounds":    BarrierRequest_builder{}.Build(),
			"BeyondFinal": BarrierRequest_builder{Barrier: 2, Rounds: 1, Schedule: []string{"A"}}.Build(),
			"MaxBarrier":  BarrierRequest_builder{Barrier: math.MaxUint32, Rounds: 1, Schedule: []string{"A"}}.Build(),
		} {
			if err := peers[0].barrier(t.Context(), req); err == nil {
				t.Errorf("%s: barrier = nil, want an error", name)
			}
		}
	})
}

// TestPeerBarrierSurvivesImmediateStop verifies that a node can stop its
// server right after its [Peer.barrier] returns, and its peer's barrier still
// returns nil. The sender first queues a 16 MiB backlog of one-way requests to
// the waiter, so the barrier traffic is still queued behind them when the stop
// begins. A stop that discards queued requests or replies fails most subtests.
//
// The stop bound here is longer than [stopFlushBound], so a slow test machine
// cannot reach the Stop fallback while the backlog drains.
func TestPeerBarrierSurvivesImmediateStop(t *testing.T) {
	const (
		backlog   = 256
		stopBound = 10 * time.Second
	)
	payload := strings.Repeat("x", 64<<10)
	for i := range 10 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			servers := meshServers(t, 2, nil, nil)
			for _, srv := range servers {
				srv.RegisterHandler(mock.TestMethod, func(gorums.ServerContext, *gorums.Message, func(proto.Message)) error {
					return nil
				})
			}
			peers := meshPeers(servers)
			sender, waiter := peers[0], peers[1]
			ctx := gorumstest.Context(t, 2*stopBound)
			if err := sender.AwaitReady(ctx); err != nil {
				t.Fatalf("AwaitReady: %v", err)
			}

			waiterErr := make(chan error, 1)
			go func() { waiterErr <- waiter.barrier(ctx, barrierRequest(0, nil, 1)) }()
			cfg := sender.Server().PeerConfig()
			for range backlog {
				if err := mockcall.Multicast(ctx, cfg, payload).Async().Wait(); err != nil {
					t.Fatalf("Multicast: %v", err)
				}
			}
			if err := sender.barrier(ctx, barrierRequest(0, nil, 1)); err != nil {
				t.Fatalf("sender barrier: %v", err)
			}
			stopFlushed(sender.Server(), stopBound) // the process exits right after the stop

			if err := <-waiterErr; err != nil {
				t.Fatalf("waiter missed the barrier of a node that stopped right after it: %v", err)
			}
		})
	}
}

// relayChain registers the relay handler of registerRelay on each of servers,
// which form one peer group with node IDs 1 to len(servers). The last node
// counts the requests it handles in received.
func relayChain(servers []*gorums.Server, delay time.Duration, received *atomic.Int64) {
	for _, srv := range servers {
		registerRelay(srv, gorums.ID(len(servers)), delay, received)
	}
}

// registerRelay registers a [mock.TestMethod] handler on srv, a node of a peer
// group whose last node has ID last. The last node counts the requests it
// handles in received. Every other node waits for delay and then forwards each
// request to the next node, before its handler returns.
func registerRelay(srv *gorums.Server, last gorums.ID, delay time.Duration, received *atomic.Int64) {
	id := srv.NodeID()
	srv.RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, _ *gorums.Message, _ func(proto.Message)) error {
		if id == last {
			received.Add(1)
			return nil
		}
		time.Sleep(delay)
		return mockcall.Unicast(ctx, srv.PeerConfig().Node(id+1), "relay").Async().Wait()
	})
}

// TestPeerBarrierOrdersRelays verifies that [Peer.barrier] with 3 rounds
// returns on the last node of a three-hop relay chain only after that node has
// handled every relay. Node 1 sends to node 2, nodes 2 and 3 forward each
// request to the next node, and node 4 counts. The forwarders wait before they
// forward, so a barrier with fewer rounds returns before the last relays
// arrive.
func TestPeerBarrierOrdersRelays(t *testing.T) {
	const n, sends = 4, 100
	servers := meshServers(t, n, nil, nil)
	var received atomic.Int64
	relayChain(servers, 200*time.Microsecond, &received)
	peers := meshPeers(servers)
	ctx := gorumstest.Context(t, 10*time.Second)
	if err := peers[0].AwaitReady(ctx); err != nil {
		t.Fatalf("AwaitReady: %v", err)
	}

	node2 := peers[0].Server().PeerConfig().Node(2)
	for range sends {
		if err := mockcall.Unicast(ctx, node2, "ping").Async().Wait(); err != nil {
			t.Fatalf("Unicast: %v", err)
		}
	}
	var seen int64
	var wg sync.WaitGroup
	for _, p := range peers {
		wg.Go(func() {
			if err := p.barrier(ctx, barrierRequest(0, nil, 3)); err != nil {
				t.Errorf("%s: barrier: %v", p, err)
			}
			if p.Server().NodeID() == n {
				seen = received.Load()
			}
		})
	}
	wg.Wait()
	if seen != sends {
		t.Errorf("node 4 handled %d relays when its barrier returned, want %d", seen, sends)
	}
}

// pingWorkload returns a [Workload] whose one benchmark sends sends one-way
// requests from each peer to every peer, itself included. Its final hook sets
// the TotalOps of the result of each peer to the number of requests that the
// peer received.
func pingWorkload(sends int) Workload {
	var received [8]atomic.Int64 // indexed by node ID
	return Workload{
		Setup: func(p *Peer) ([]Bench, error) {
			id := p.Server().NodeID()
			p.Server().RegisterHandler(mock.TestMethod, func(gorums.ServerContext, *gorums.Message, func(proto.Message)) error {
				received[id].Add(1)
				return nil
			})
			ping := func(context.Context, Options) (*Result, error) {
				cfg := p.Server().PeerConfig()
				for range sends {
					if err := mockcall.Multicast(context.Background(), cfg, "ping").Async().Wait(); err != nil {
						return nil, err
					}
				}
				r := &Result{}
				r.SetTotalOps(uint64(sends))
				return r, nil
			}
			return []Bench{{Name: "Ping", Run: ping}}, nil
		},
		Final: func(p *Peer, results []*Result) error {
			results[0].SetTotalOps(uint64(received[p.Server().NodeID()].Load()))
			return nil
		},
	}
}

// localOpts returns the local server options of a test run of [RunLocal] in
// the given stream mode.
func localOpts(t *testing.T, serverOpts []gorums.ServerOption) []gorums.LocalServerOption {
	return []gorums.LocalServerOption{
		gorums.WithLocalOptions(serverOpts...),
		gorums.WithLocalOptions(gorumstest.InsecureDialOptions(t)),
	}
}

// pingOpts are the benchmark options of the tests of [Peer.Run].
var pingOpts = Options{Workers: 1, Duration: 10 * time.Millisecond}

// TestPeerRunLocal verifies the lifecycle of [Peer.Run] through [RunLocal] in
// both stream modes. The final hook of every peer observes the requests of all
// peers, so it ran after every peer finished, and the change of the hook to the
// results shows in the returned results.
func TestPeerRunLocal(t *testing.T) {
	const n, sends = 3, 50
	for _, mode := range streamModes {
		t.Run(mode.name, func(t *testing.T) {
			results, err := RunLocal(gorumstest.Context(t, 30*time.Second), n, regexp.MustCompile("Ping"),
				pingWorkload(sends), pingOpts, localOpts(t, mode.opts)...)
			if err != nil {
				t.Fatalf("RunLocal: %v", err)
			}
			if len(results) != n {
				t.Fatalf("len(results) = %d, want %d", len(results), n)
			}
			for i, r := range results {
				if len(r) != 1 {
					t.Fatalf("node %d: len(results) = %d, want 1", i+1, len(r))
				}
				if got, want := r[0].GetTotalOps(), uint64(n*sends); got != want {
					t.Errorf("node %d: final hook saw %d requests, want %d", i+1, got, want)
				}
				if got := r[0].GetConfig().GetName(); got != "Ping" {
					t.Errorf("node %d: result name = %q, want %q", i+1, got, "Ping")
				}
			}
		})
	}
}

// relayWorkload returns a [Workload] of n peers with two benchmarks, A and B,
// over a relay chain (see registerRelay). In each benchmark, node 1 sends
// sends requests to node 2, and the other nodes return at once. Node n records
// its counter in each Quiesced call, and its final hook sets the TotalOps of
// each result to the requests that node n counted during that benchmark.
// Rounds is n-1: the request and the n-2 relays of the chain.
func relayWorkload(n, sends int) Workload {
	var received atomic.Int64
	last := gorums.ID(n)
	w := countingWorkload(last, &received, func(p *Peer, ctx context.Context) error {
		node2 := p.Server().PeerConfig().Node(2)
		for range sends {
			if err := mockcall.Unicast(ctx, node2, "ping").Async().Wait(); err != nil {
				return err
			}
		}
		return nil
	})
	setup := w.Setup
	w.Setup = func(p *Peer) ([]Bench, error) {
		registerRelay(p.Server(), last, 200*time.Microsecond, &received)
		return setup(p)
	}
	w.Rounds = uint32(n - 1)
	return w
}

// countingWorkload returns a [Workload] with two benchmarks, A and B. In each
// benchmark, node 1 runs send and the other nodes return at once. The handlers
// that the caller registers count the requests of node last in received. Node
// last records received in each Quiesced call, and its final hook sets the
// TotalOps of each result to the requests that it counted between the
// Quiesced call before that benchmark and the next one.
func countingWorkload(last gorums.ID, received *atomic.Int64, send func(*Peer, context.Context) error) Workload {
	var (
		mu    sync.Mutex
		marks []int64 // received at each Quiesced call of node last, in barrier order
	)
	return Workload{
		Setup: func(p *Peer) ([]Bench, error) {
			bench := func(name string) Bench {
				run := func(ctx context.Context, _ Options) (*Result, error) {
					if p.Server().NodeID() == 1 {
						if err := send(p, ctx); err != nil {
							return nil, err
						}
					}
					return &Result{}, nil
				}
				return Bench{Name: name, Run: run}
			}
			return []Bench{bench("A"), bench("B")}, nil
		},
		Quiesced: func(p *Peer, _ string) {
			if p.Server().NodeID() != last {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			marks = append(marks, received.Load())
		},
		Final: func(p *Peer, results []*Result) error {
			if p.Server().NodeID() != last {
				return nil
			}
			mu.Lock()
			defer mu.Unlock()
			if len(marks) != len(results)+1 {
				return fmt.Errorf("node %d: %d Quiesced calls, want %d", last, len(marks), len(results)+1)
			}
			for i, r := range results {
				r.SetTotalOps(uint64(marks[i+1] - marks[i]))
			}
			return nil
		},
	}
}

// TestPeerRunLocalRelayCounters verifies that [Peer.Run] runs a barrier before
// each benchmark and before the final hook: the last node of a relay chain
// counts every relay of each benchmark under that benchmark, and the results
// stay sorted by name.
func TestPeerRunLocalRelayCounters(t *testing.T) {
	const n, sends = 4, 100
	results, err := RunLocal(gorumstest.Context(t, 30*time.Second), n, regexp.MustCompile(".*"),
		relayWorkload(n, sends), pingOpts, localOpts(t, nil)...)
	if err != nil {
		t.Fatalf("RunLocal: %v", err)
	}
	for i, want := range []string{"A", "B"} {
		if got := results[0][i].GetConfig().GetName(); got != want {
			t.Errorf("node 1: results[%d] name = %q, want %q", i, got, want)
		}
	}
	for _, r := range results[n-1] {
		if got := r.GetTotalOps(); got != sends {
			t.Errorf("node %d, benchmark %s: counted %d relays, want %d", n, r.GetConfig().GetName(), got, sends)
		}
	}
}

// delayBarrierReplies returns a server option that delays the replies of the
// server's Barrier handler to the node with ID to by delay.
func delayBarrierReplies(to gorums.ID, delay time.Duration) gorums.ServerOption {
	return gorums.WithServerInterceptors(func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
		if _, ok := in.Proto.(*BarrierRequest); !ok || ctx.SenderID() != to {
			return next(ctx, in, send)
		}
		return next(ctx, in, func(resp proto.Message) {
			time.Sleep(delay)
			send(resp)
		})
	})
}

// TestPeerRunLocalQuiescedSplitsBenchmarks verifies that the Quiesced hook of
// [Peer.Run] splits the requests of a node between benchmarks exactly, even
// when that node leaves each barrier last. Node 1 sends sends requests straight
// to node 3 in each benchmark, and node 2 delays its barrier replies to node 3,
// so node 1 starts each benchmark well before node 3's barrier returns. It
// also verifies the names that each peer's Quiesced calls receive.
func TestPeerRunLocalQuiescedSplitsBenchmarks(t *testing.T) {
	const n, sends = 3, 100
	var received atomic.Int64
	w := countingWorkload(n, &received, func(p *Peer, ctx context.Context) error {
		node3 := p.Server().PeerConfig().Node(n)
		for range sends {
			if err := mockcall.Unicast(ctx, node3, "ping").Async().Wait(); err != nil {
				return err
			}
		}
		return nil
	})
	setup, quiesced := w.Setup, w.Quiesced
	w.Setup = func(p *Peer) ([]Bench, error) {
		p.Server().RegisterHandler(mock.TestMethod, func(gorums.ServerContext, *gorums.Message, func(proto.Message)) error {
			if p.Server().NodeID() == n {
				received.Add(1)
			}
			return nil
		})
		return setup(p)
	}
	var mu sync.Mutex
	names := make(map[gorums.ID][]string)
	w.Quiesced = func(p *Peer, next string) {
		mu.Lock()
		names[p.Server().NodeID()] = append(names[p.Server().NodeID()], next)
		mu.Unlock()
		quiesced(p, next)
	}
	opts := append(localOpts(t, nil), gorums.WithLocalOptionFunc(func(id gorums.ID) gorums.ServerOption {
		if id == 2 {
			return delayBarrierReplies(n, 50*time.Millisecond)
		}
		return nil
	}))
	results, err := RunLocal(gorumstest.Context(t, 30*time.Second), n, regexp.MustCompile(".*"), w, pingOpts, opts...)
	if err != nil {
		t.Fatalf("RunLocal: %v", err)
	}
	for _, r := range results[n-1] {
		if got := r.GetTotalOps(); got != sends {
			t.Errorf("node %d, benchmark %s: counted %d requests, want %d", n, r.GetConfig().GetName(), got, sends)
		}
	}
	for id := gorums.ID(1); id <= n; id++ {
		if got, want := names[id], []string{"A", "B", ""}; !slices.Equal(got, want) {
			t.Errorf("node %d: Quiesced names = %q, want %q", id, got, want)
		}
	}
}

// runPeers runs [Peer.Run] with w on n local peers and returns the results
// and the error of each peer, indexed by node ID - 1. The peers share ctx, so
// an error in one peer leaves the others running, as in a distributed run.
func runPeers(ctx context.Context, t *testing.T, n int, w Workload) ([][]*Result, []error) {
	t.Helper()
	results := make([][]*Result, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, srv := range meshServers(t, n, nil, nil) {
		p := NewPeer(srv)
		wg.Go(func() { results[i], errs[i] = p.Run(ctx, regexp.MustCompile(".*"), w, pingOpts) })
	}
	wg.Wait()
	return results, errs
}

// TestPeerRunRejectsOtherSchedule verifies that [Peer.Run] returns an error on
// every peer, before the first benchmark, when the peers select other
// benchmarks or order them differently.
func TestPeerRunRejectsOtherSchedule(t *testing.T) {
	tests := []struct {
		name  string
		node2 []string // the benchmark names of node 2; node 1 has A, B
	}{
		{name: "Order", node2: []string{"B", "A"}},
		{name: "Shorter", node2: []string{"A"}},
		{name: "Longer", node2: []string{"A", "B", "C"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ran atomic.Int32
			run := func(context.Context, Options) (*Result, error) {
				ran.Add(1)
				return &Result{}, nil
			}
			w := Workload{Setup: func(p *Peer) ([]Bench, error) {
				names := []string{"A", "B"}
				if p.Server().NodeID() == 2 {
					names = tt.node2
				}
				var benches []Bench
				for _, name := range names {
					benches = append(benches, Bench{Name: name, Run: run})
				}
				return benches, nil
			}}
			results, errs := runPeers(gorumstest.Context(t, 30*time.Second), t, 2, w)
			for i, err := range errs {
				if err == nil || !strings.Contains(err.Error(), "benchmarks") {
					t.Errorf("node %d: Run error = %v, want the schedule mismatch", i+1, err)
				}
				if results[i] != nil {
					t.Errorf("node %d: Run returned %d results, want none", i+1, len(results[i]))
				}
			}
			if got := ran.Load(); got != 0 {
				t.Errorf("%d benchmarks ran, want 0", got)
			}
		})
	}
}

// TestPeerRunRejectsEmptyName verifies that [Peer.Run] returns an error at
// once for a selected benchmark without a name, because the empty name marks
// the final barrier for the Quiesced hook.
func TestPeerRunRejectsEmptyName(t *testing.T) {
	empty := func(context.Context, Options) (*Result, error) { return &Result{}, nil }
	w := Workload{Setup: func(*Peer) ([]Bench, error) {
		return []Bench{{Name: "A", Run: empty}, {Name: "", Run: empty}}, nil
	}}
	start := time.Now()
	_, errs := runPeers(gorumstest.Context(t, 30*time.Second), t, 2, w)
	for i, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "name") {
			t.Errorf("node %d: Run error = %v, want an error for the benchmark without a name", i+1, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Run took %v, want the error at once", elapsed)
	}
}

// TestPeerRunRejectsDuplicateName verifies that [Peer.Run] returns an error at
// once when two selected benchmarks have the same name, because the peers
// identify a benchmark by its name.
func TestPeerRunRejectsDuplicateName(t *testing.T) {
	empty := func(context.Context, Options) (*Result, error) { return &Result{}, nil }
	w := Workload{Setup: func(*Peer) ([]Bench, error) {
		return []Bench{{Name: "A", Run: empty}, {Name: "A", Run: empty}}, nil
	}}
	start := time.Now()
	_, errs := runPeers(gorumstest.Context(t, 30*time.Second), t, 2, w)
	for i, err := range errs {
		if err == nil || !strings.Contains(err.Error(), `"A"`) {
			t.Errorf("node %d: Run error = %v, want an error for the duplicate name", i+1, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Run took %v, want the error at once", elapsed)
	}
}

// TestPeerRunLocalFailsOnMissedBoundary verifies that [Peer.Run] returns an
// error when the barrier before a benchmark ends at the barrier timeout: node
// 2 stays in benchmark A longer than the timeout.
func TestPeerRunLocalFailsOnMissedBoundary(t *testing.T) {
	setBenchSlack(t, 0)
	const n = 2
	run := func(p *Peer) func(context.Context, Options) (*Result, error) {
		return func(ctx context.Context, _ Options) (*Result, error) {
			if p.Server().NodeID() == 2 {
				select {
				case <-time.After(BarrierTimeout(n) + time.Second):
				case <-ctx.Done():
				}
			}
			return &Result{}, nil
		}
	}
	w := Workload{Setup: func(p *Peer) ([]Bench, error) {
		return []Bench{{Name: "A", Run: run(p)}, {Name: "B", Run: run(p)}}, nil
	}}
	_, err := RunLocal(gorumstest.Context(t, 30*time.Second), n, regexp.MustCompile(".*"), w, pingOpts, localOpts(t, nil)...)
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		t.Fatalf("RunLocal error = %v, want the joined errors of the peers", err)
	}
	var node1 error
	for _, peerErr := range joined.Unwrap() {
		if strings.HasPrefix(peerErr.Error(), "node 1 ") {
			node1 = peerErr
		}
	}
	if want := "barrier 1 round 0"; node1 == nil || !strings.Contains(node1.Error(), want) {
		t.Errorf("node 1 error = %v, want its barrier before benchmark B (%q)", node1, want)
	}
	if !errors.Is(node1, context.DeadlineExceeded) {
		t.Errorf("node 1 error = %v, want it to wrap %v", node1, context.DeadlineExceeded)
	}
}

// TestPeerRunLocalPassivePeerWaits verifies that a peer that only serves in a
// benchmark waits in the next barrier until that benchmark may end, which is
// its duration plus the slack for the work around the window, such as clock
// probes. Node 1 runs benchmark A for longer than the window plus the barrier
// timeout, and node 2 returns at once.
func TestPeerRunLocalPassivePeerWaits(t *testing.T) {
	const n = 2
	setBenchSlack(t, BarrierTimeout(n)+time.Second)
	opts := Options{Workers: 1, Duration: 100 * time.Millisecond}
	measure := func(p *Peer) func(context.Context, Options) (*Result, error) {
		return func(ctx context.Context, opts Options) (*Result, error) {
			if p.Server().NodeID() == 1 {
				select {
				case <-time.After(opts.Duration + BarrierTimeout(n) + 500*time.Millisecond):
				case <-ctx.Done():
				}
			}
			return &Result{}, nil
		}
	}
	serve := func(context.Context, Options) (*Result, error) { return &Result{}, nil }
	w := Workload{Setup: func(p *Peer) ([]Bench, error) {
		return []Bench{{Name: "A", Run: measure(p)}, {Name: "B", Run: serve}}, nil
	}}
	results, err := RunLocal(gorumstest.Context(t, 30*time.Second), n, regexp.MustCompile(".*"), w, opts, localOpts(t, nil)...)
	if err != nil {
		t.Fatalf("RunLocal: %v", err)
	}
	for i, r := range results {
		if len(r) != 2 {
			t.Errorf("node %d: %d results, want 2", i+1, len(r))
		}
	}
}

// namedMetricsWorkload returns a [Workload] with two benchmarks that record
// named metrics. On every node, Local records sends samples of a client-side
// series and a counter. On node 1, Server runs [ServerMeasured] against every
// peer, and the handler of each peer records a server-measured series and a
// counter for each request; on the other nodes, Server returns an empty result.
func namedMetricsWorkload(sends int) Workload {
	return Workload{
		Setup: func(p *Peer) ([]Bench, error) {
			stats := p.Control().Stats()
			deliver := stats.Series("deliver")
			received := stats.Counter("received", "msgs")
			p.Server().RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, _ *gorums.Message, _ func(proto.Message)) error {
				stats.AddLatency(time.Microsecond)
				deliver.AddBySender(ctx.SenderID(), time.Microsecond)
				received.Add(1)
				return nil
			})
			local := func(_ context.Context, opts Options) (*Result, error) {
				m := StartMeasurement(opts)
				encode := m.Stats.Series("encode")
				blocks := m.Stats.Counter("blocks", "blocks")
				for i := range sends {
					m.Stats.AddLatency(time.Microsecond)
					encode.Add(time.Duration(i+1) * time.Microsecond)
					blocks.Add(1)
				}
				return m.Finish()
			}
			server := func(ctx context.Context, opts Options) (*Result, error) {
				if p.Server().NodeID() != 1 {
					return &Result{}, nil
				}
				setup := func(ctx context.Context, cfg Config, _ Options, _ *Stats) func() error {
					return func() error { return mockcall.Multicast(ctx, cfg, "ping").Async().Wait() }
				}
				return ServerMeasured(p.Server().PeerConfig(), setup)(ctx, opts)
			}
			return []Bench{{Name: "Local", Run: local}, {Name: "Server", Run: server}}, nil
		},
	}
}

// TestPeerRunLocalNamedMetrics verifies that named metrics reach the results of
// a local run: the client-side metrics of Local on every node, the metrics
// that the servers recorded for Server merged across nodes, and both in the
// protojson form of the results.
func TestPeerRunLocalNamedMetrics(t *testing.T) {
	const n, sends = 3, 20
	opts := Options{Workers: 1, Duration: 20 * time.Millisecond}
	results, err := RunLocal(gorumstest.Context(t, 30*time.Second), n, regexp.MustCompile(".*"),
		namedMetricsWorkload(sends), opts, localOpts(t, nil)...)
	if err != nil {
		t.Fatalf("RunLocal: %v", err)
	}
	for i, r := range results {
		local := r[0]
		if got := len(metricByName(local, "encode").GetDistribution().GetSamples()); got != sends {
			t.Errorf("node %d: encode samples = %d, want %d", i+1, got, sends)
		}
		if c := metricByName(local, "blocks").GetCounter(); c.GetSum() != sends || c.GetNodes() != 1 {
			t.Errorf("node %d: blocks = (sum %d, nodes %d), want (%d, 1)", i+1, c.GetSum(), c.GetNodes(), sends)
		}
	}

	server := results[0][1]
	ops := server.GetTotalOps()
	if ops == 0 {
		t.Fatal("node 1: Server recorded no operations")
	}
	deliver := metricByName(server, "deliver")
	if !deliver.IsServerMeasured() {
		t.Errorf("deliver measurement mode = %v, want SERVER_MEASURED", deliver.GetMeasurementMode())
	}
	if got := uint64(len(deliver.GetDistribution().GetSamples())); got != ops {
		t.Errorf("deliver samples = %d, want %d, one per received request", got, ops)
	}
	if c := metricByName(server, "received").GetCounter(); c.GetSum() != ops || c.GetNodes() != n || c.GetMax() > ops {
		t.Errorf("received = (sum %d, max %d, nodes %d), want (%d, <= %d, %d)", c.GetSum(), c.GetMax(), c.GetNodes(), ops, ops, n)
	}

	// The protojson form names every metric and renders a counter's sum.
	type jsonMetric struct {
		Name    string `json:"name"`
		Counter *struct {
			Sum string `json:"sum"`
		} `json:"counter"`
	}
	var got []string
	for _, r := range []*Result{results[0][0], server} {
		data, err := protojson.Marshal(r)
		if err != nil {
			t.Fatalf("protojson.Marshal: %v", err)
		}
		var decoded struct {
			Metrics []jsonMetric `json:"metrics"`
		}
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		for _, m := range decoded.Metrics {
			got = append(got, m.Name)
			if m.Name == "blocks" && (m.Counter == nil || m.Counter.Sum != fmt.Sprint(sends)) {
				t.Errorf("protojson blocks counter = %+v, want sum %d", m.Counter, sends)
			}
		}
	}
	if want := []string{"blocks", "encode", "deliver", "received"}; !slices.Equal(got, want) {
		t.Errorf("protojson metric names = %v, want %v", got, want)
	}
}

// TestPeerRunLocalSetupError verifies that a setup error on one peer makes
// [RunLocal] return an error that names that peer and wraps the setup error,
// without waiting out the readiness bounds of the other peers.
func TestPeerRunLocalSetupError(t *testing.T) {
	captureDiag(t)
	errSetup := errors.New("setup error")
	w := pingWorkload(1)
	setup := w.Setup
	w.Setup = func(p *Peer) ([]Bench, error) {
		if p.Server().NodeID() == 2 {
			return nil, errSetup
		}
		return setup(p)
	}
	start := time.Now()
	_, err := RunLocal(gorumstest.Context(t, 30*time.Second), 3, regexp.MustCompile("Ping"), w, pingOpts, localOpts(t, nil)...)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("RunLocal took %v, want the setup error to end the run at once", elapsed)
	}
	if !errors.Is(err, errSetup) {
		t.Fatalf("RunLocal error = %v, want it to wrap %v", err, errSetup)
	}
	if want := "node 2"; !strings.Contains(err.Error(), want) {
		t.Errorf("RunLocal error = %q, want it to contain %q", err, want)
	}
}

// TestPeerRunLocalIncompleteMesh verifies that [Peer.Run] fails at readiness
// when one stream of the mesh never comes up: node 3 refuses the streams of
// node 2.
func TestPeerRunLocalIncompleteMesh(t *testing.T) {
	captureDiag(t)
	gate, _ := streamGate(2)
	opts := append(localOpts(t, nil), gorums.WithLocalOptionFunc(func(id gorums.ID) gorums.ServerOption {
		if id == 3 {
			return gate
		}
		return nil
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err := RunLocal(ctx, 3, regexp.MustCompile("Ping"), pingWorkload(1), pingOpts, opts...)
	if err == nil {
		t.Fatal("RunLocal = nil error, want a readiness error")
	}
	for _, want := range []string{"peers not ready", "is missing peers [3]"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("RunLocal error = %q, want it to contain %q", err, want)
		}
	}
}

// TestPeerRunCanceledSkipsFinal verifies that [Peer.Run] returns the error of a
// canceled context, instead of results, when the context ends during the final
// barrier, and that it skips the final hook. Node 1 cancels the run at the end
// of its benchmark, before it enters the barrier, so no barrier can complete
// before the cancel.
func TestPeerRunCanceledSkipsFinal(t *testing.T) {
	ctx, cancel := context.WithCancel(gorumstest.Context(t, 30*time.Second))
	defer cancel()
	var finals atomic.Int32
	w := pingWorkload(1)
	setup := w.Setup
	w.Setup = func(p *Peer) ([]Bench, error) {
		benches, err := setup(p)
		if err != nil || p.Server().NodeID() != 1 {
			return benches, err
		}
		run := benches[0].Run
		benches[0].Run = func(ctx context.Context, opts Options) (*Result, error) {
			defer cancel()
			return run(ctx, opts)
		}
		return benches, nil
	}
	w.Final = func(*Peer, []*Result) error {
		finals.Add(1)
		return nil
	}
	_, err := RunLocal(ctx, 3, regexp.MustCompile("Ping"), w, pingOpts, localOpts(t, nil)...)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunLocal error = %v, want it to wrap %v", err, context.Canceled)
	}
	if got := finals.Load(); got != 0 {
		t.Errorf("final hook ran %d times, want 0", got)
	}
}

// TestPeerRunLocalStragglerKeepsResults verifies that a peer that reaches the
// final barrier after its peers have left it still runs the final hook and
// returns its results. Node 2 stays in its benchmark until the barrier timeout
// has ended the final barrier of node 1, and node 1 has stopped. Each peer
// writes the error of its final barrier to stderr without verbose logging,
// because its results can lack requests of the other peer.
func TestPeerRunLocalStragglerKeepsResults(t *testing.T) {
	setBenchSlack(t, 0)
	const n = 2
	var finals atomic.Int32
	w := Workload{
		Setup: func(p *Peer) ([]Bench, error) {
			run := func(ctx context.Context, _ Options) (*Result, error) {
				if p.Server().NodeID() == 2 {
					select {
					case <-time.After(BarrierTimeout(n) + time.Second):
					case <-ctx.Done():
					}
				}
				return &Result{}, nil
			}
			return []Bench{{Name: "A", Run: run}}, nil
		},
		Final: func(*Peer, []*Result) error {
			finals.Add(1)
			return nil
		},
	}
	var results [][]*Result
	var err error
	stderr := captureStderr(t, func() {
		results, err = RunLocal(gorumstest.Context(t, 30*time.Second), n, regexp.MustCompile("A"), w, pingOpts, localOpts(t, nil)...)
	})
	if err != nil {
		t.Fatalf("RunLocal: %v", err)
	}
	for i, r := range results {
		if len(r) != 1 {
			t.Errorf("node %d: %d results, want 1", i+1, len(r))
		}
	}
	if got := finals.Load(); got != n {
		t.Errorf("final hook ran %d times, want %d", got, n)
	}
	if got := strings.Count(stderr, "final barrier failed"); got != n {
		t.Errorf("stderr reports %d failed final barriers, want %d:\n%s", got, n, stderr)
	}
}

// TestPeerRunLocalRejectsPeerCount verifies that [RunLocal] returns an error
// for fewer than two peers.
func TestPeerRunLocalRejectsPeerCount(t *testing.T) {
	for _, n := range []int{-1, 0, 1} {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			results, err := RunLocal(t.Context(), n, regexp.MustCompile("Ping"), pingWorkload(1), pingOpts, localOpts(t, nil)...)
			if err == nil {
				t.Fatalf("RunLocal(%d) = %v, nil error; want an error", n, results)
			}
			if want := "at least 2 peers"; !strings.Contains(err.Error(), want) {
				t.Errorf("RunLocal(%d) error = %q, want it to contain %q", n, err, want)
			}
		})
	}
}

// TestPeerRunLocalCancelsRunningBenchmarks verifies that a benchmark error on
// one peer ends the running benchmarks of the other peers at once, because
// [RunLocal] cancels their context and [Peer.Run] passes it to each benchmark.
func TestPeerRunLocalCancelsRunningBenchmarks(t *testing.T) {
	captureDiag(t)
	errBench := errors.New("benchmark error")
	w := Workload{Setup: func(p *Peer) ([]Bench, error) {
		run := func(ctx context.Context, opts Options) (*Result, error) {
			if p.Server().NodeID() == 2 {
				return nil, errBench
			}
			benchCtx, cancel := BenchContext(ctx, opts)
			defer cancel()
			<-benchCtx.Done()
			return &Result{}, nil
		}
		return []Bench{{Name: "Wait", Run: run}}, nil
	}}
	opts := pingOpts
	opts.Duration = time.Minute
	start := time.Now()
	_, err := RunLocal(gorumstest.Context(t, 2*time.Minute), 3, regexp.MustCompile("Wait"), w, opts, localOpts(t, nil)...)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("RunLocal took %v, want the benchmark error to end the run at once", elapsed)
	}
	if !errors.Is(err, errBench) {
		t.Fatalf("RunLocal error = %v, want it to wrap %v", err, errBench)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("RunLocal error = %v, want the other peers to return %v", err, context.Canceled)
	}
}

// TestPeerRunLocalRequestTiming verifies that each result of [Peer.Run] holds
// the request timing series of its own benchmark, in the stats mode of the
// run. Node 1 sends a different number of requests to node 2 in A and B, and
// Setup lists B before A, so the run order differs from the result order.
func TestPeerRunLocalRequestTiming(t *testing.T) {
	const n = 3
	sends := map[string]int{"A": 30, "B": 70}
	for _, tt := range []struct {
		name   string
		mode   StatsMode
		timing bool
	}{
		{"exact", StatsMode_EXACT, true},
		{"hdr", StatsMode_HDR, true},
		{"off", StatsMode_EXACT, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := Workload{
				Setup: func(p *Peer) ([]Bench, error) {
					p.Server().RegisterHandler(mock.TestMethod, func(gorums.ServerContext, *gorums.Message, func(proto.Message)) error {
						return nil
					})
					bench := func(name string) Bench {
						run := func(ctx context.Context, _ Options) (*Result, error) {
							if p.Server().NodeID() == 1 {
								node2 := p.Server().PeerConfig().Node(2)
								for range sends[name] {
									if err := mockcall.Unicast(ctx, node2, "ping").Async().Wait(); err != nil {
										return nil, err
									}
								}
							}
							return &Result{}, nil
						}
						return Bench{Name: name, Run: run}
					}
					return []Bench{bench("B"), bench("A")}, nil
				},
			}
			opts := Options{Workers: 1, Duration: 10 * time.Millisecond, StatsMode: tt.mode, RequestTiming: tt.timing}
			results, err := RunLocal(gorumstest.Context(t, 30*time.Second), n, regexp.MustCompile(".*"), w, opts, localOpts(t, nil)...)
			if err != nil {
				t.Fatalf("RunLocal: %v", err)
			}
			for i, name := range []string{"A", "B"} {
				for id, rs := range results {
					r := rs[i]
					if got := r.GetConfig().GetName(); got != name {
						t.Fatalf("node %d: results[%d] name = %q, want %q", id+1, i, got, name)
					}
					m := metricByName(r, "server_work_test")
					switch {
					case !tt.timing:
						if len(r.GetMetrics()) != 0 {
							t.Errorf("node %d, %s: metrics = %v, want none", id+1, name, r.GetMetrics())
						}
					case id != 1:
						if m != nil {
							t.Errorf("node %d, %s: has server_work_test, want none", id+1, name)
						}
					case m == nil:
						t.Errorf("node 2, %s: no server_work_test", name)
					default:
						d := m.GetDistribution()
						if got := len(d.GetSamples()) + int(totalCount(d.GetHistogram())); got != sends[name] {
							t.Errorf("node 2, %s: server_work_test has %d samples, want %d", name, got, sends[name])
						}
						if hist := d.GetHistogram() != nil; hist != (tt.mode == StatsMode_HDR) {
							t.Errorf("node 2, %s: histogram = %t, want %t", name, hist, tt.mode == StatsMode_HDR)
						}
					}
				}
			}
		})
	}
}
