package benchkit

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/relab/gorums"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Control is the [Stats]-backed implementation of the generated
// ControlServer interface: the protocol-neutral measurement control plane. A
// protocol binary registers a Control alongside its own workload server on
// the same listener (see [RegisterControlServer]), and the workload handlers
// record into the same Stats instance via [Control.Stats] and
// [Control.RecordOp] so the Stop reply observes their work.
type Control struct {
	stats *Stats
	ops   atomic.Uint64

	mu       sync.Mutex               // guards barriers and ended
	barriers map[uint32]*barrierState // the state of each barrier that has not ended
	ended    uint32                   // every barrier below ended has ended

	// quiesced, if set, runs when the last round of a barrier completes on
	// this server. Peer.Run sets it before the server serves.
	quiesced func(barrier uint32, next string)
}

// NewControl creates a Control server backed by a fresh Stats instance.
func NewControl() *Control {
	return &Control{stats: new(Stats)}
}

// Stats returns the Stats instance backing this control server. The protocol's
// workload handlers record server-measured latencies here so the Stop reply and
// the handlers observe the same samples.
func (c *Control) Stats() *Stats { return c.stats }

// barrierState holds the Done calls of one barrier on a server.
type barrierState struct {
	next    string                   // the next name of the first Done call
	senders []map[gorums.ID]struct{} // the senders of each round
	done    []chan struct{}          // done[r] closes when every peer has called round r
	failed  chan struct{}            // closes when err is set
	err     error                    // the error that ended the barrier
}

// newBarrierState returns the state of a barrier with rounds rounds and the
// next name next.
func newBarrierState(rounds uint32, next string) *barrierState {
	s := &barrierState{next: next, failed: make(chan struct{})}
	for range rounds {
		s.senders = append(s.senders, make(map[gorums.ID]struct{}))
		s.done = append(s.done, make(chan struct{}))
	}
	return s
}

// fail ends s with err, unless s has an error already. c.mu must be held.
func (s *barrierState) fail(err error) {
	if s.err == nil {
		s.err = err
		close(s.failed)
	}
}

// join records the Done call req of sender in a peer group of size peers. It
// returns the state of the barrier, and whether this call completed its round.
// It returns an error if the barrier has ended or failed. It fails the barrier
// if req has another round count or next name than the first call.
func (c *Control) join(req *DoneRequest, sender gorums.ID, peers int) (*barrierState, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	barrier, round := req.GetBarrier(), req.GetRound()
	if barrier < c.ended {
		return nil, false, fmt.Errorf("benchkit: barrier %d has ended", barrier)
	}
	s, ok := c.barriers[barrier]
	if !ok {
		s = newBarrierState(req.GetRounds(), req.GetNext())
		if c.barriers == nil {
			c.barriers = make(map[uint32]*barrierState)
		}
		c.barriers[barrier] = s
	}
	switch {
	case s.err != nil:
	case len(s.done) != int(req.GetRounds()):
		s.fail(fmt.Errorf("benchkit: barrier %d: node %d runs %d rounds, an earlier peer runs %d", barrier, sender, req.GetRounds(), len(s.done)))
	case s.next != req.GetNext():
		s.fail(fmt.Errorf("benchkit: barrier %d: node %d starts %q, an earlier peer starts %q", barrier, sender, req.GetNext(), s.next))
	}
	if s.err != nil {
		return nil, false, s.err
	}
	senders := s.senders[round]
	if _, seen := senders[sender]; seen {
		return s, false, nil
	}
	senders[sender] = struct{}{}
	return s, len(senders) == peers, nil
}

// complete marks round of barrier as complete. The caller is the Done call
// that completed the round. For the last round, complete first runs the
// quiesced hook, and then ends every earlier barrier. It returns at once for a
// failed barrier.
func (c *Control) complete(barrier uint32, s *barrierState, round uint32) {
	last := int(round) == len(s.done)-1
	c.mu.Lock()
	failed := s.err != nil
	c.mu.Unlock()
	if failed {
		return
	}
	if last && c.quiesced != nil {
		c.quiesced(barrier, s.next)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.err != nil {
		return
	}
	if last {
		for n := range c.barriers {
			if n < barrier {
				delete(c.barriers, n)
			}
		}
		c.ended = max(c.ended, barrier)
	}
	close(s.done[round])
}

// abandon fails barrier with err if the barrier has not ended. Then the
// waiting Done calls of the barrier, and every later one, return err.
func (c *Control) abandon(barrier uint32, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if barrier < c.ended {
		return
	}
	s, ok := c.barriers[barrier]
	if !ok {
		s = newBarrierState(0, "")
		if c.barriers == nil {
			c.barriers = make(map[uint32]*barrierState)
		}
		c.barriers[barrier] = s
	}
	s.fail(err)
}

// missingDone returns, in increasing order, the IDs of the nodes of peers whose
// Done call for round of barrier has not reached c.
func (c *Control) missingDone(barrier, round uint32, peers Config) []uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var senders map[gorums.ID]struct{}
	if s := c.barriers[barrier]; s != nil && int(round) < len(s.senders) {
		senders = s.senders[round]
	}
	var missing []uint32
	for _, id := range peers.NodeIDs() {
		if _, seen := senders[id]; !seen {
			missing = append(missing, id)
		}
	}
	slices.Sort(missing)
	return missing
}

// DoneCount returns the number of peers that wait in the final barrier, the
// latest barrier with an empty next name. It returns 0 when round 0 of that
// barrier is complete, and before any final barrier. A straggler uses the
// count to classify a failed cross-node call as the end of the run.
func (c *Control) DoneCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	var final *barrierState
	var finalNum uint32
	for n, s := range c.barriers {
		if s.next == "" && len(s.done) > 0 && (final == nil || n > finalNum) {
			final, finalNum = s, n
		}
	}
	if final == nil {
		return 0
	}
	select {
	case <-final.done[0]:
		return 0
	default:
		return len(final.senders[0])
	}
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

// Done records the call of the sender before it releases the stream. When the
// last round of a barrier completes, the quiesced hook runs before any reply
// of that round.
//
// Done returns an error at once when the server has no peers, when the sender
// is outside the peer configuration, when the round is at or above the round
// count, and when the barrier has ended or failed. A call with another round
// count or next name than the first call fails the barrier, and every waiting
// call returns that error. Done returns the error of ctx when ctx ends first.
func (c *Control) Done(ctx gorums.ServerContext, req *DoneRequest) (*emptypb.Empty, error) {
	peers := ctx.PeerConfig()
	if peers == nil {
		return nil, errNoPeers
	}
	sender := ctx.SenderID()
	if !peers.Contains(sender) {
		return nil, fmt.Errorf("benchkit: Done from node %d, which is not a peer", sender)
	}
	if req.GetRound() >= req.GetRounds() {
		return nil, fmt.Errorf("benchkit: barrier %d: round %d of %d rounds", req.GetBarrier(), req.GetRound(), req.GetRounds())
	}
	s, completed, err := c.join(req, sender, peers.Size())
	if err != nil {
		return nil, err
	}
	ctx.Release()
	if completed {
		c.complete(req.GetBarrier(), s, req.GetRound())
	}
	select {
	case <-s.done[req.GetRound()]:
		return &emptypb.Empty{}, nil
	case <-s.failed:
		return nil, s.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// errNoPeers is the error from [Control.PeerView] and [Control.Done] on a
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
