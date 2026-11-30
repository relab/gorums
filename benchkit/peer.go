package benchkit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"regexp"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/relab/gorums"
)

// Peer is one gorums server of a peer-to-peer benchmark run, together with
// the [Control] service registered on it. Every peer of the run calls every
// other peer, and the Control service of each peer answers the readiness and
// barrier calls of the others.
type Peer struct {
	srv    *gorums.Server
	ctrl   *Control
	timing *Stats // dedicated to reply timing, independent of control RPC resets
}

// NewPeer returns a Peer for srv, which must have peers ([gorums.WithPeers])
// and must not serve yet. NewPeer registers a new [Control] on srv.
func NewPeer(srv *gorums.Server) *Peer {
	p := new(Peer)
	p.register(srv)
	return p
}

func (p *Peer) register(srv *gorums.Server) {
	p.srv, p.ctrl = srv, NewControl()
	RegisterControlServer(srv, p.ctrl)
}

// ListenPeer returns the Peer for node self of a distributed run over the
// addresses in remotes, which must include self. Every node of the run sorts
// remotes in the same way, so node i of the sorted list has node ID i+1 on
// every machine. The server listens on the port of self on every interface,
// with the server options of opts, and dials its peers with dialOpts. It does
// not serve yet.
func ListenPeer(self string, remotes []string, opts Options, dialOpts ...gorums.DialOption) (*Peer, error) {
	sorted := slices.Clone(remotes)
	slices.Sort(sorted)
	idx := slices.Index(sorted, self)
	if idx < 0 {
		return nil, fmt.Errorf("self address %q not found in peer list", self)
	}
	// Listen on the wildcard address rather than self: listening on a hostname
	// binds the single IP the local resolver returns for it, and hosts that
	// follow the Debian convention resolve their own name to the loopback
	// address 127.0.1.1, which no peer can reach.
	_, port, err := net.SplitHostPort(self)
	if err != nil {
		return nil, fmt.Errorf("invalid self address %q: %w", self, err)
	}
	p := &Peer{}
	srv := gorums.NewServer(append([]gorums.ServerOption{
		p.timingOption(opts),
		gorums.WithAddr(net.JoinHostPort("", port)),
		gorums.WithPeers(uint32(idx+1), gorums.NodeList(sorted), dialOpts...),
	}, opts.ServerOptions()...)...)
	p.register(srv)
	return p, nil
}

// Server returns the gorums server of p.
func (p *Peer) Server() *gorums.Server { return p.srv }

// Control returns the [Control] service registered on the server of p.
func (p *Peer) Control() *Control { return p.ctrl }

// String describes p as "node ID (address)", with the address of p in its
// peer list.
func (p *Peer) String() string {
	return fmt.Sprintf("node %d (%s)", p.srv.NodeID(), p.selfAddr())
}

// selfAddr returns the address of p in its peer list.
func (p *Peer) selfAddr() string {
	id := p.srv.NodeID()
	for _, node := range p.srv.PeerConfig() {
		if node.ID() == id {
			return node.Address()
		}
	}
	return p.srv.Addr()
}

// AwaitReady returns nil once every peer of p reports a connected stream to
// each of its peers, as [AwaitMesh] checks it. The server of p must serve, and
// every peer must run a [Control] service. A peer that does not answer fails
// the check within the stall bound of [AwaitMesh]. On an error other than a
// canceled ctx, AwaitReady also writes a network self-diagnosis of this host to
// stderr: whether the listener is reachable at the address of p, and a
// goroutine dump.
func (p *Peer) AwaitReady(ctx context.Context) error {
	if err := AwaitMesh(ctx, p.srv.PeerConfig()); err != nil {
		if !errors.Is(err, context.Canceled) {
			diagnoseStall(diagWriter, p.srv, p.selfAddr())
		}
		return fmt.Errorf("%s: peers not ready: %w", p, err)
	}
	Logf("[ready] %s: listening on %s, every peer connected\n", p, p.srv.Addr())
	return nil
}

// FlushOutbound returns nil once every peer of p has answered a Control call
// from p. A peer handles the requests on one stream in order, so its answer
// means that it has handled every one-way request that p sent it earlier. The
// error names each peer with a recorded stream or call error.
func (p *Peer) FlushOutbound(ctx context.Context) error {
	out := p.srv.PeerConfig()
	_, err := NewControlClient(out).PeerView(ctx, &PeerViewRequest{}).Threshold(out.Size())
	if err != nil {
		if unresponsive := unresponsivePeers(out); unresponsive != "" {
			return fmt.Errorf("%w; unresponsive peers: %s", err, unresponsive)
		}
	}
	return err
}

// unresponsivePeers names the nodes of cfg with a recorded stream or call
// error, formatted as "node ID (address): error". It returns "" when every
// node is healthy.
func unresponsivePeers(cfg Config) string {
	var details []string
	for _, node := range cfg {
		if node.LastErr() != nil {
			details = append(details, node.Detail())
		}
	}
	return strings.Join(details, ", ")
}

// Barrier returns nil when every peer of p, p included, has called Barrier
// with the same barrier number, next name, and relayHops. The next name tells
// what the peers start after the barrier. An empty name marks the final
// barrier, which [Control.DoneCount] counts. Barrier runs relayHops+1 rounds.
// Each round is a Done quorum call on the peer configuration of p, and it
// starts when the previous round has returned.
//
// When Barrier returns nil, p has handled every request that a peer sent it
// before that peer called Barrier. p has also handled every relay of such a
// request along at most relayHops hops. This holds under these conditions:
//
//   - Each peer calls Barrier once per barrier number.
//   - Each peer sends its requests and relays on the nodes of its peer
//     configuration, which carry the Done calls.
//   - Each handler dispatches its relays before it calls
//     [gorums.ServerContext.Release].
//
// A handler that changes state after Release can still change it after
// Barrier returns.
//
// ctx bounds Barrier. On an error, Barrier fails the barrier on the server of
// p, so the waiting and later Done calls of the barrier on p return an error.
// The error names the barrier and round, the peers whose Done call has not
// reached p, and the peers with a recorded stream or call error. It wraps the
// cause of ctx when ctx has ended. Barrier returns an error at once if
// relayHops is outside [0, math.MaxUint32).
func (p *Peer) Barrier(ctx context.Context, barrier uint32, next string, relayHops int) error {
	rounds, err := roundCount(relayHops)
	if err != nil {
		return fmt.Errorf("barrier %d: %w", barrier, err)
	}
	cfg := p.srv.PeerConfig()
	for round := range rounds {
		req := DoneRequest_builder{Barrier: barrier, Round: round, Rounds: rounds, Next: next}.Build()
		if _, err := NewControlClient(cfg).Done(ctx, req).Threshold(cfg.Size()); err != nil {
			err = p.barrierError(ctx, barrier, round, err)
			p.ctrl.abandon(barrier, err)
			return err
		}
	}
	return nil
}

// barrierError returns err, the error of round of barrier, extended with the
// peers whose Done call has not reached p, the peers with a recorded stream or
// call error, and the cause of ctx when ctx has ended.
func (p *Peer) barrierError(ctx context.Context, barrier, round uint32, err error) error {
	cfg := p.srv.PeerConfig()
	err = fmt.Errorf("barrier %d round %d: %w", barrier, round, err)
	if missing := p.ctrl.missingDone(barrier, round, cfg); len(missing) > 0 {
		err = fmt.Errorf("%w; no Done from node(s) %v", err, missing)
	}
	if unresponsive := unresponsivePeers(cfg); unresponsive != "" {
		err = fmt.Errorf("%w; unresponsive peers: %s", err, unresponsive)
	}
	if cause := context.Cause(ctx); cause != nil {
		err = fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

// roundCount returns the number of rounds of a barrier with relayHops relay
// hops. It returns an error if relayHops is outside [0, math.MaxUint32).
func roundCount(relayHops int) (uint32, error) {
	if relayHops < 0 || int64(relayHops) >= math.MaxUint32 {
		return 0, fmt.Errorf("relayHops %d is outside [0, %d)", relayHops, uint32(math.MaxUint32))
	}
	return uint32(relayHops) + 1, nil
}

// Stop stops the server of p so that a request or reply queued just before
// the stop, such as a reply of the last round of [Peer.Barrier], normally
// reaches its peer before the process exits. Stop returns within one second.
func (p *Peer) Stop() {
	stopFlushed(p.srv, stopFlushBound)
}

// readyTimeout bounds the readiness check of [Peer.Run]. A large run that
// still makes progress needs this much time; a dead peer fails the check
// within the stall bound of [AwaitMesh].
const readyTimeout = 2 * time.Minute

// Workload holds the hooks of one workload for [Peer.Run].
type Workload struct {
	// Setup registers the services of the workload on the server of the peer
	// and returns its benchmarks. Setup runs before the server serves.
	Setup func(*Peer) ([]Bench, error)
	// RelayHops, if set, returns the relay hops of every barrier of the run
	// (see [Peer.Barrier]). The value is the longest chain of relays that a
	// call of the workload starts. Every peer returns the same value. Nil
	// means 0, for a workload without relays.
	RelayHops func(p *Peer) int
	// Quiesced, if set, runs on the server of p when a barrier of [Peer.Run]
	// completes there. next is the name of the benchmark after the barrier,
	// or "" before Final. At that point p has handled the requests and relays
	// of the earlier benchmarks that [Peer.Barrier] covers, and no peer has
	// started benchmark next. A workload takes its per-benchmark snapshots of
	// server state here. A snapshot includes the state that handlers change
	// before they call [gorums.ServerContext.Release]. The barrier waits for
	// Quiesced. Quiesced runs only for a barrier that completes.
	Quiesced func(p *Peer, next string)
	// Final, if set, runs after the final barrier of the run (see
	// [Peer.Barrier]), or after the exit grace ends that barrier. It observes
	// the state that the requests of the peers changed before Release.
	// It can change the results before [Peer.Run] returns them.
	Final func(*Peer, []*Result) error
}

// Run runs the lifecycle of p for one benchmark run. It returns the results
// of the benchmarks of w that match sel, sorted by name. Run calls w.Setup,
// serves, and waits until the mesh of the run is complete (see
// [Peer.AwaitReady]). Then it runs a barrier before each benchmark, and a
// final barrier before w.Final (see [Peer.Barrier]). Each barrier ends at the
// latest after [ExitGrace] of the peer count. When the exit grace ends the
// final barrier, Run logs the error and calls w.Final. Run returns at every
// other error, without w.Final. It stops the server on every return (see
// [Peer.Stop]).
func (p *Peer) Run(ctx context.Context, sel *regexp.Regexp, w Workload, opts Options) ([]*Result, error) {
	defer p.Stop()
	benches, err := w.Setup(p)
	if err != nil {
		return nil, fmt.Errorf("%s: setup: %w", p, err)
	}
	hops := 0
	if w.RelayHops != nil {
		hops = w.RelayHops(p)
	}
	selected := slices.DeleteFunc(slices.Clone(benches), func(b Bench) bool { return !sel.MatchString(b.Name) })
	if len(selected) == 0 {
		return nil, fmt.Errorf("%s: no benchmarks match %q", p, sel)
	}
	var snapshots [][]*Metric
	var advance func(uint32)
	if p.timing != nil {
		snapshots = make([][]*Metric, len(selected))
		advance = p.timing.barrierTiming(opts.StatsMode, snapshots)
	}
	if w.Quiesced != nil || advance != nil {
		p.ctrl.quiesced = func(barrier uint32, next string) {
			if advance != nil {
				advance(barrier)
			}
			if w.Quiesced != nil {
				w.Quiesced(p, next)
			}
		}
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- p.srv.ListenAndServe() }()

	readyCtx, cancel := context.WithTimeout(ctx, readyTimeout)
	err = p.AwaitReady(readyCtx)
	cancel()
	if err != nil {
		select {
		case serr := <-serveErr:
			return nil, errors.Join(err, fmt.Errorf("%s: serve: %w", p, serr))
		default:
			return nil, err
		}
	}

	var results []*Result
	for i, b := range selected {
		if err := p.awaitPeers(ctx, uint32(i), b.Name, hops); err != nil {
			return nil, err
		}
		result, err := Run(ctx, sel, []Bench{b}, opts)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		results = append(results, result...)
	}
	if err := p.awaitPeers(ctx, uint32(len(selected)), "", hops); err != nil {
		return nil, err
	}
	if advance != nil {
		advance(uint32(len(selected)))
		for i, r := range results {
			if err := r.addTimingMetrics(snapshots[i]); err != nil {
				return nil, err
			}
		}
	}
	slices.SortStableFunc(results, func(a, b *Result) int {
		return strings.Compare(a.GetConfig().GetName(), b.GetConfig().GetName())
	})

	if w.Final != nil {
		if err := w.Final(p, results); err != nil {
			return nil, fmt.Errorf("%s: final: %w", p, err)
		}
	}
	return results, nil
}

// awaitPeers runs [Peer.Barrier] for up to [ExitGrace] of the peer count. For
// the final barrier, next is empty, and awaitPeers logs an exit grace timeout
// and returns nil. It returns every other error.
func (p *Peer) awaitPeers(ctx context.Context, barrier uint32, next string, relayHops int) error {
	grace := ExitGrace(p.srv.PeerConfig().Size())
	Logf("[%s %s] barrier %d: waiting up to %v for peers\n", time.Now().Format(time.TimeOnly), p, barrier, grace)
	start := time.Now()
	barrierCtx, cancel := context.WithTimeout(ctx, grace)
	err := p.Barrier(barrierCtx, barrier, next, relayHops)
	cancel()
	switch {
	case err == nil:
		Logf("[%s %s] barrier %d: all peers arrived after %v\n", time.Now().Format(time.TimeOnly), p, barrier, time.Since(start))
		return nil
	case next == "" && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		Logf("[%s %s] barrier %d: exit grace ended after %v: %v\n", time.Now().Format(time.TimeOnly), p, barrier, time.Since(start), err)
		return nil
	default:
		return fmt.Errorf("%s: %w", p, err)
	}
}

// NewLocalPeers creates n peers and registers a [Control] on each server.
// The caller registers its workload before serving and calls stop for cleanup.
func NewLocalPeers(n int, opts Options, localOpts ...gorums.LocalServerOption) ([]*Peer, func(), error) {
	if n < 1 {
		return nil, nil, fmt.Errorf("benchkit: need at least one peer, got %d", n)
	}
	peers := make([]*Peer, n)
	for i := range peers {
		peers[i] = new(Peer)
	}
	options := []gorums.LocalServerOption{gorums.WithLocalOptions(opts.ServerOptions()...)}
	if opts.RequestTiming {
		options = append(options, gorums.WithLocalOptionFunc(func(id gorums.ID) gorums.ServerOption {
			return peers[id-1].timingOption(opts)
		}))
	}
	servers, stop, err := gorums.NewLocalServers(n, append(options, localOpts...)...)
	if err != nil {
		return nil, nil, err
	}
	for i, srv := range servers {
		peers[i].register(srv)
	}
	return peers, stop, nil
}

func (p *Peer) timingOption(opts Options) gorums.ServerOption {
	if !opts.RequestTiming {
		return nil
	}
	p.timing = new(Stats)
	return gorums.WithRequestTiming(p.timing.RequestTiming())
}

// RunLocal runs n peers in this process, each with [Peer.Run], and returns
// the results of each peer, indexed by node ID - 1. The servers come from
// [gorums.NewLocalServers], with the server options of opts and then localOpts.
// n must be at least 2. RunLocal returns the errors of all peers, each naming
// its peer. An error in one peer cancels the context of the others.
func RunLocal(ctx context.Context, n int, sel *regexp.Regexp, w Workload, opts Options, localOpts ...gorums.LocalServerOption) ([][]*Result, error) {
	if n < 2 {
		return nil, fmt.Errorf("RunLocal needs at least 2 peers, got %d", n)
	}
	peers, stop, err := NewLocalPeers(n, opts, localOpts...)
	if err != nil {
		return nil, err
	}
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make([][]*Result, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, p := range peers {
		wg.Go(func() {
			results[i], errs[i] = p.Run(ctx, sel, w, opts)
			if errs[i] != nil {
				cancel()
			}
		})
	}
	wg.Wait()
	return results, errors.Join(errs...)
}

// stopFlushBound caps how long [Peer.Stop] waits for a graceful stop.
const stopFlushBound = time.Second

// stopFlushed stops srv so that a request or reply queued just before the
// stop reaches its peer. [gorums.Server.GracefulStop] first waits until the
// peers have ended the streams that they dialed to srv, and it sends the
// replies of its handlers on those streams. The streams that srv dialed keep
// sending during that wait, which normally gives a request queued before the
// stop the time to leave the queue. GracefulStop then drains the streams that
// srv dialed, and a request still queued at that point fails with
// [gorums.ErrNodeClosed]. [gorums.Server.Stop] discards every queued request
// and reply at once, so the last node to finish its barrier would exit before
// its peers have its last replies, and they would wait out their grace period.
//
// A graceful stop also waits for running handlers and for slow peers, so after
// bound stopFlushed calls [gorums.Server.Stop] and returns without waiting for
// the graceful stop to end: Stop does not end in-process handlers that ignore
// their context, and the graceful stop waits for them. stopFlushed always ends
// with Stop, which also closes a listener that the server never served.
func stopFlushed(srv *gorums.Server, bound time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.GracefulStop()
	}()
	select {
	case <-done:
	case <-time.After(bound):
	}
	srv.Stop()
}

// ExitGrace returns how long a peer of a run with numNodes nodes waits in a
// barrier for its peers (see [Peer.Barrier]). Most runs finish within
// milliseconds of each other, so a barrier ends long before this bound. The
// bound matters when a peer fails or the whole run is slow. It
// grows with the run size, because the skew between the nodes' start times
// grows with it, and it is at most 20 seconds.
func ExitGrace(numNodes int) time.Duration {
	const (
		base     = 3 * time.Second
		perNode  = 300 * time.Millisecond
		maxGrace = 20 * time.Second
	)
	return min(base+time.Duration(numNodes)*perNode, maxGrace)
}

// diagWriter receives the self-diagnosis of [Peer.AwaitReady]. It is a
// variable so tests can capture the diagnosis.
var diagWriter io.Writer = os.Stderr

// diagnoseStall writes a network self-diagnosis to w when the readiness check
// of [Peer.AwaitReady] fails. This process still runs on the affected host,
// so it can tell the known error classes apart:
//
//   - self-dial fails and the bound address differs from the advertised
//     address: the listener is bound to the wrong interface, because the host
//     resolves its own name to an unexpected address, such as a loopback
//     address.
//   - self-dial fails with matching addresses: a local firewall refuses new
//     connections, or the listener died.
//   - self-dial succeeds: the listener works from this host, so the blockage
//     is between the peers and this host (network filtering, peer-side state).
//
// The goroutine dump at the end shows whether the readiness calls stalled
// inside gorums rather than on the network.
func diagnoseStall(w io.Writer, srv *gorums.Server, selfAddr string) {
	fmt.Fprintf(w, "[diag] readiness stall: listener bound to %s; self peer-list address %s\n", srv.Addr(), selfAddr)
	tcpAddr, err := net.ResolveTCPAddr("tcp", selfAddr)
	if err != nil {
		fmt.Fprintf(w, "[diag] cannot resolve self address %s: %v\n", selfAddr, err)
		return
	}
	advertised := tcpAddr.String()
	if tcpAddr.IP.IsLoopback() {
		fmt.Fprintf(w, "[diag] note: %s resolves to a loopback address on this host; remote peers dialing the host's real IP cannot reach a loopback-bound listener\n", selfAddr)
	}
	conn, err := net.DialTimeout("tcp", advertised, 2*time.Second)
	if err != nil {
		fmt.Fprintf(w, "[diag] self-dial %s failed: %v (listener unreachable on advertised address: wrong bind or local firewall)\n", advertised, err)
	} else {
		_ = conn.Close()
		fmt.Fprintf(w, "[diag] self-dial %s ok (listener reachable from this host; inbound blockage is between peers and this host)\n", advertised)
	}
	fmt.Fprintf(w, "[diag] goroutine dump:\n")
	_ = pprof.Lookup("goroutine").WriteTo(w, 2)
}
