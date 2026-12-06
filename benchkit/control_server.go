package benchkit

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/relab/gorums"
	"golang.org/x/exp/collection/set"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Control is the [Stats]-backed implementation of the generated
// ControlServer interface: the protocol-neutral measurement control plane. A
// protocol binary registers a Control alongside its own workload server on
// the same listener (see [RegisterControlServer]), and the workload handlers
// record into the same Stats instance via [Control.Stats] and
// [Control.RecordOp] so the Stop reply observes their work.
type Control struct {
	stats  *Stats
	ops    atomic.Uint64
	timing sync.Map // method name → *timingSeries of TimingInterceptor

	mu      sync.Mutex    // guards barrier
	barrier *barrierState // the barrier with the highest number that a call has named

	// quiesced, if set, runs when the last round of a barrier completes on
	// this server. Peer.Run sets it before the server serves.
	quiesced func(next string)
}

// NewControl creates a Control server backed by a fresh Stats instance.
func NewControl() *Control {
	return &Control{stats: new(Stats)}
}

// Stats returns the Stats instance backing this control server. The protocol's
// workload handlers record server-measured latencies here so the Stop reply and
// the handlers observe the same samples.
func (c *Control) Stats() *Stats { return c.stats }

// TimingInterceptor records the receive-queue and handler time of each
// workload request in the series server_recv_queue_<method> and
// server_work_<method>, where <method> is the lowercase method name, such as
// server_work_fragment. It skips the calls of the control plane. Pass it to
// [gorums.WithServerInterceptors].
func (c *Control) TimingInterceptor(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
	if strings.HasPrefix(in.GetMethod(), "benchkit.Control.") {
		return next(ctx, in, send)
	}
	ts := c.timingSeries(in.GetMethod())
	start := time.Now()
	err := next(ctx, in, send)
	ts.recvQueue.Add(start.Sub(ctx.ReceivedAt()))
	ts.work.Add(time.Since(start))
	return err
}

// Names of the timing series, before the method name.
const (
	recvQueuePrefix = "server_recv_queue_"
	workPrefix      = "server_work_"
)

// timingSeries holds the series of one method for [Control.TimingInterceptor].
type timingSeries struct {
	recvQueue, work *Series
}

// timingSeries returns the series of method, registering them on first use.
func (c *Control) timingSeries(method string) *timingSeries {
	v, ok := c.timing.Load(method)
	if !ok {
		name := strings.ToLower(method[strings.LastIndexByte(method, '.')+1:])
		v, _ = c.timing.LoadOrStore(method, &timingSeries{
			recvQueue: c.stats.Series(recvQueuePrefix + name),
			work:      c.stats.Series(workPrefix + name),
		})
	}
	ts, _ := v.(*timingSeries)
	return ts
}

// cutTiming returns the series of [Control.TimingInterceptor] since the last
// cut and clears them.
func (c *Control) cutTiming() []*Metric {
	return c.stats.cutSeries(func(name string) bool {
		return strings.HasPrefix(name, recvQueuePrefix) || strings.HasPrefix(name, workPrefix)
	})
}

// barrierState holds the Barrier calls of one barrier on a server.
type barrierState struct {
	first  *BarrierRequest          // a copy of the first barrier call
	rounds map[uint32]*barrierRound // the rounds that have a call
	failed chan struct{}            // closes when err is set
	err    error                    // the error that ended the barrier
}

// barrierRound holds the Barrier calls of one round of a barrier.
type barrierRound struct {
	barrier *barrierState
	last    bool          // the round is the last one of the barrier
	callers set.Set[ID]   // the peers that have called the round
	done    chan struct{} // closes when every peer has called the round
}

// round returns the state of round of s. The first call of a round allocates
// its state, so a barrier holds memory only for the rounds that a peer has
// reached. The caller must hold c.mu.
func (s *barrierState) round(round uint32) *barrierRound {
	r := s.rounds[round]
	if r == nil {
		r = &barrierRound{
			barrier: s,
			last:    round == s.first.GetRounds()-1,
			callers: set.Set[ID]{},
			done:    make(chan struct{}),
		}
		s.rounds[round] = r
	}
	return r
}

// fail ends s with err, unless s has an error already. c.mu must be held.
func (s *barrierState) fail(err error) {
	if s.err == nil {
		s.err = err
		close(s.failed)
	}
}

// join records the Barrier call req of caller in a peer group of size peers.
// It returns the round of the call, and whether this call completed the
// round. It returns an error if the barrier has ended or failed. It fails the
// barrier if req has another round count or schedule than the first call.
func (c *Control) join(req *BarrierRequest, caller gorums.ID, peers int) (*barrierRound, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := req.nextState(c.barrier)
	if err != nil {
		return nil, false, err
	}
	c.barrier = s
	if err := req.mismatch(s.first, caller); err != nil {
		s.fail(err)
	}
	if s.err != nil {
		return nil, false, s.err
	}
	r := s.round(req.GetRound())
	if !r.callers.Insert(caller) {
		return r, false, nil
	}
	return r, len(r.callers) == peers, nil
}

// complete marks r as complete, unless its barrier has failed. The caller is
// the Barrier call that completed the round. For the last round, complete
// first runs the quiesced hook, so the hook returns before any reply of that
// round.
func (c *Control) complete(r *barrierRound) {
	if c.quiesced != nil && r.last {
		c.quiesced(r.barrier.first.next())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.barrier.err == nil {
		close(r.done)
	}
}

// abandon fails barrier num with err, unless the barrier has ended. Then the
// waiting Barrier calls of the barrier, and every later one, return err.
func (c *Control) abandon(num uint32, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ended := BarrierRequest_builder{Barrier: num}.Build().nextState(c.barrier)
	if ended == nil {
		c.barrier = s
		s.fail(err)
	}
}

// missingCallers returns, in increasing order, the IDs of the nodes of peers
// whose Barrier call for round of barrier num has not reached c. It returns
// nil when a later barrier has started on c, because c then holds no record
// of the calls of barrier num. It also returns nil when barrier num has
// failed on c, because c records no call of a failed barrier.
func (c *Control) missingCallers(num, round uint32, peers Config) []ID {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.barrier
	if s != nil && (s.first.GetBarrier() > num || s.first.GetBarrier() == num && s.err != nil) {
		return nil
	}
	var callers set.Set[ID]
	if s != nil && s.first.GetBarrier() == num && s.rounds[round] != nil {
		callers = s.rounds[round].callers
	}
	return slices.Sorted(set.Of(peers.NodeIDs()...).Difference(callers).All())
}

// FinishedPeers returns the number of peers that have reached the final
// barrier of the run, the barrier after the last benchmark. Such a peer has
// finished its benchmarks. A straggler uses the count to classify a failed
// cross-node call as the end of the run.
func (c *Control) FinishedPeers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.barrier; s != nil && s.first.final() && s.rounds[0] != nil {
		return len(s.rounds[0].callers)
	}
	return 0
}

// RecordOp increments the server-side operation counter. Workload handlers call
// it once per handled operation so client-measured benchmarks can derive per-op
// memory stats in Stop.
func (c *Control) RecordOp() { c.ops.Add(1) }

// Reset clears the op counter, reconfigures the Stats for the given aggregate
// store mode, and starts a fresh measurement window. This is the body of the
// Start RPC, also reused by server-measured benchmarks to reset counters before
// the measurement window; mode carries the client's -stats-mode so a
// server-measured benchmark bounds memory in StatsMode_HDR like the client path.
func (c *Control) Reset(mode StatsMode) {
	c.ops.Store(0)
	c.stats.Reset(mode)
	c.stats.Start()
}

// ClockSync returns the server's current wall-clock time in nanoseconds.
// Peers use it for NTP-style clock-offset estimation when correcting the
// one-way latencies measured by server-measured benchmarks.
func (c *Control) ClockSync(_ gorums.ServerContext, _ *ClockSyncRequest) (*ClockSyncResponse, error) {
	return ClockSyncResponse_builder{ServerTime: time.Now().UnixNano()}.Build(), nil
}

// Start resets the server's op counter and Stats baseline, building the
// aggregate store in the mode requested by the client (see [StartRequest]).
func (c *Control) Start(_ gorums.ServerContext, req *StartRequest) (*StartResponse, error) {
	c.Reset(req.GetStatsMode())
	return &StartResponse{}, nil
}

// Stop ends the benchmark and returns a Result. For server-measured benchmarks
// (e.g. Multicast) the Result carries latency samples; for client-measured
// benchmarks (e.g. QuorumCall) it carries only memory stats derived from the
// op counter.
func (c *Control) Stop(_ gorums.ServerContext, _ *StopRequest) (*Result, error) {
	c.stats.End()
	n := c.ops.Load()
	r := c.stats.GetResult()
	if r.GetTotalOps() == 0 && n > 0 {
		mallocs, totalAlloc := c.stats.MemDelta()
		r.SetTotalOps(n)
		r.SetAllocsPerOp(mallocs / n)
		r.SetMemPerOp(totalAlloc / n)
	}
	return r, nil
}

// Barrier records each call and replies when every peer has made the same
// barrier call. When the call that completes the last round of a barrier
// arrives, Barrier runs the Quiesced hook of the workload (see [Workload])
// before any call of that round returns. Barrier returns an error for an
// invalid request, and the error of the barrier when the barrier fails.
func (c *Control) Barrier(ctx gorums.ServerContext, req *BarrierRequest) (*emptypb.Empty, error) {
	peers := ctx.PeerConfig()
	if peers == nil {
		return nil, errNoPeers
	}
	caller := ctx.SenderID()
	if !peers.Contains(caller) {
		return nil, fmt.Errorf("benchkit: Barrier call from node %d, which is not a peer", caller)
	}
	if err := req.validate(); err != nil {
		return nil, err
	}
	r, completed, err := c.join(req, caller, peers.Size())
	if err != nil {
		return nil, err
	}
	ctx.Release()
	if completed {
		c.complete(r)
	}
	select {
	case <-r.done:
		return &emptypb.Empty{}, nil
	case <-r.barrier.failed:
		return nil, r.barrier.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// errNoPeers is the error from [Control.PeerView] and [Control.Barrier] on a
// server without configured peers.
var errNoPeers = errors.New("benchkit: the server has no configured peers")

// PeerView returns the IDs of the configured peers whose streams with the
// server are not connected at the time of the call. It returns an error if the
// server has no configured peers.
func (*Control) PeerView(ctx gorums.ServerContext, _ *PeerViewRequest) (*PeerViewResponse, error) {
	peers := ctx.PeerConfig()
	if peers == nil {
		return nil, errNoPeers
	}
	missing := peers.Difference(ctx.ConnectedPeers()).NodeIDs()
	slices.Sort(missing)
	return PeerViewResponse_builder{Missing: missing}.Build(), nil
}
