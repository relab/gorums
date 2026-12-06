package benchkit

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	srv  *gorums.Server
	ctrl *Control
}

// NewPeer returns a Peer for srv, which must have peers ([gorums.WithPeers])
// and must not serve yet. NewPeer registers a new [Control] on srv.
func NewPeer(srv *gorums.Server) *Peer {
	return newPeer(srv, NewControl())
}

// newPeer returns a Peer for srv with ctrl registered on it.
func newPeer(srv *gorums.Server, ctrl *Control) *Peer {
	RegisterControlServer(srv, ctrl)
	return &Peer{srv: srv, ctrl: ctrl}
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
	ctrl := NewControl()
	serverOpts := opts.ServerOptions()
	if opts.RequestTiming {
		serverOpts = append(serverOpts, gorums.WithServerInterceptors(ctrl.TimingInterceptor))
	}
	srv := gorums.NewServer(append([]gorums.ServerOption{
		gorums.WithAddr(net.JoinHostPort("", port)),
		gorums.WithPeers(ID(idx+1), gorums.NodeList(sorted), dialOpts...),
	}, serverOpts...)...)
	return newPeer(srv, ctrl), nil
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

// barrier waits until every peer has reached the barrier of req and its server
// has handled the requests that the peers sent before, and their relays. Round
// k of req covers the relays of depth k. barrier returns an error when ctx ends,
// when req is invalid, or when a call to a peer returns an error. The error
// names the round and the peers whose call has not reached p.
func (p *Peer) barrier(ctx context.Context, req *BarrierRequest) error {
	if err := req.validate(); err != nil {
		return err
	}
	client := NewControlClient(p.srv.PeerConfig())
	for round := range req.GetRounds() {
		req.SetRound(round)
		if _, err := client.Barrier(ctx, req).All(); err != nil {
			roundErr := p.roundError(ctx, req.GetBarrier(), round)
			p.ctrl.abandon(req.GetBarrier(), roundErr)
			return fmt.Errorf("%w: %w", roundErr, err)
		}
	}
	return nil
}

// roundError returns the error of p for round of barrier num. It names the
// peers whose call has not reached p, and it wraps the cause of ctx when ctx
// has ended.
func (p *Peer) roundError(ctx context.Context, num, round uint32) error {
	err := fmt.Errorf("barrier %d round %d failed", num, round)
	if missing := p.ctrl.missingCallers(num, round, p.srv.PeerConfig()); len(missing) > 0 {
		err = fmt.Errorf("%w: no call from node(s) %v", err, missing)
	}
	if cause := context.Cause(ctx); cause != nil {
		err = fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

// Stop stops the server of p so that a request or reply queued just before
// the stop, such as a reply of the last round of the final barrier, normally
// reaches its peer before the process exits. Stop returns within one second.
func (p *Peer) Stop() {
	stopFlushed(p.srv, stopFlushBound)
}

// readyTimeout bounds the readiness check of [Peer.Run]. A large run that
// still makes progress needs this much time; a dead peer fails the check
// within the stall bound of [AwaitMesh].
const readyTimeout = 2 * time.Minute

// Workload holds the hooks of one workload for [Peer.Run].
//
// Run separates the benchmarks with barriers. A barrier completes on a peer
// when every peer has reached it, and the server of the peer has handled:
//
//   - every request that a peer sent before it reached the barrier, and
//   - every relay of such a request, as far as Rounds covers.
//
// A server has handled a request when its handler has called
// [gorums.ServerContext.Release] or has returned. So a barrier covers the
// state that a handler changes before Release, and the relays that it
// dispatches before Release. The requests and relays travel on the nodes of
// [gorums.Server.PeerConfig].
//
// A barrier covers a request only if the stream that carries it stays up
// until the barrier. A server orders the requests of one stream, so after a
// reconnect a handler of the replaced stream can still run when the barrier
// completes, and its state change counts for the next benchmark.
type Workload struct {
	// Setup registers the services of the workload on the server of the peer
	// and returns its benchmarks. Setup runs before the server serves. Every
	// peer returns benchmarks with the same names in the same order, and each
	// benchmark has a name.
	Setup func(*Peer) ([]Bench, error)
	// Rounds is the number of rounds of a barrier. A barrier covers a chain of
	// h relays with h+1 rounds, so Rounds is h+1 for the longest chain of
	// relays that one request of the workload starts, however deep. A workload
	// without relays can leave Rounds unset.
	Rounds uint32
	// Quiesced, if set, runs on p when a barrier completes on its server:
	// before each benchmark, with the name of that benchmark as next, and
	// before Final, with next "". Every peer waits in the barrier until
	// Quiesced returns, so no peer has started benchmark next. Use Quiesced
	// to snapshot the server state of each benchmark.
	Quiesced func(p *Peer, next string)
	// Final, if set, runs once, after the final barrier. It can change the
	// results before Run returns them. When the final barrier returns an
	// error, because a peer is late or has stopped, the server state can lack
	// requests of that peer, and the Quiesced call of that barrier can be
	// absent or still running.
	Final func(*Peer, []*Result) error
}

// barrierRequest returns the request for the barriers of a run of the selected
// benchmarks. It returns an error if a benchmark has no name, or if two
// benchmarks have the same name.
func (w Workload) barrierRequest(selected []Bench) (*BarrierRequest, error) {
	if err := checkUniqueNames(selected); err != nil {
		return nil, err
	}
	schedule := make([]string, len(selected))
	for i, b := range selected {
		if b.Name == "" {
			return nil, fmt.Errorf("benchmark %d of %d has no name", i+1, len(selected))
		}
		schedule[i] = b.Name
	}
	return BarrierRequest_builder{Rounds: max(w.Rounds, 1), Schedule: schedule}.Build(), nil
}

// Run runs the lifecycle of p for one benchmark run. It returns the results
// of the benchmarks of w that match sel, sorted by name. Run calls w.Setup,
// serves, and waits until the mesh of the run is complete (see
// [Peer.AwaitReady]). Then it runs the benchmarks in the order of w.Setup,
// with a barrier before each benchmark and a final barrier before w.Final
// (see [Workload]). So the peers start each benchmark together. A peer waits
// in a barrier for its peers until [BarrierTimeout] of the peer count has
// passed since the latest end of the benchmark before the barrier, which is
// the bound of [BenchContext]. So a peer that only serves in a benchmark waits
// for the peers that measure.
//
// With opts.RequestTiming, each result holds the request timing series that
// the peer recorded between the barriers around its benchmark.
//
// The first barrier returns an error on every peer when the peers disagree on
// the names of the selected benchmarks, on their order, or on Rounds. A
// barrier before a benchmark also returns an error when a peer is late or has
// stopped. Run then returns the error. When the final barrier returns an
// error while ctx is live, Run prints the error to stderr and calls w.Final,
// so a peer that outlives its peers keeps its results. Run returns at every
// other error, without w.Final: a selected benchmark without a name is such
// an error, before the server serves. Run stops the server on every return
// (see [Peer.Stop]).
func (p *Peer) Run(ctx context.Context, sel *regexp.Regexp, w Workload, opts Options) ([]*Result, error) {
	defer p.Stop()
	benches, err := w.Setup(p)
	if err != nil {
		return nil, fmt.Errorf("%s: setup: %w", p, err)
	}
	selected := slices.DeleteFunc(slices.Clone(benches), func(b Bench) bool { return !sel.MatchString(b.Name) })
	if len(selected) == 0 {
		return nil, fmt.Errorf("%s: no benchmarks match %q", p, sel)
	}
	req, err := w.barrierRequest(selected)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	// timing[i] holds the series cut at barrier i, so timing[i+1] belongs to
	// selected[i].
	var (
		timingMu sync.Mutex
		timing   [][]*Metric
	)
	if opts.RequestTiming {
		// A series registered during the run takes the mode of the Stats.
		p.ctrl.stats.Reset(opts.StatsMode)
	}
	if w.Quiesced != nil || opts.RequestTiming {
		p.ctrl.quiesced = func(next string) {
			if opts.RequestTiming {
				cut := p.ctrl.cutTiming()
				timingMu.Lock()
				timing = append(timing, cut)
				timingMu.Unlock()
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

	results := make([]*Result, 0, len(selected)) // results[i] belongs to selected[i]
	var benchEnd time.Time                       // the latest end of the benchmark before the next barrier
	for i, b := range selected {
		req.SetBarrier(uint32(i))
		if err := p.runBarrier(ctx, req, benchEnd); err != nil {
			return nil, err
		}
		benchEnd = time.Now().Add(benchBound(opts))
		result, err := Run(ctx, sel, []Bench{b}, opts)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		results = append(results, result...)
	}
	req.SetBarrier(uint32(len(selected)))
	if err := p.runBarrier(ctx, req, benchEnd); err != nil {
		return nil, err
	}

	timingMu.Lock()
	cuts := timing
	timingMu.Unlock()
	for i, r := range results {
		if i+1 >= len(cuts) {
			break
		}
		if err := r.AddMetrics(cuts[i+1]); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", p, r.GetConfig().GetName(), err)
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

// runBarrier runs [Peer.barrier] for [Peer.Run]. The barrier ends at the
// latest [BarrierTimeout] of the peer count after the later of the call and
// benchEnd, the latest end of the previous benchmark. For the final barrier,
// runBarrier prints an error and returns nil while ctx is live.
func (p *Peer) runBarrier(ctx context.Context, req *BarrierRequest, benchEnd time.Time) error {
	num := req.GetBarrier()
	timeout := BarrierTimeout(p.srv.PeerConfig().Size()) + max(time.Until(benchEnd), 0)
	Logf("[%s %s] barrier %d: waiting up to %v for peers\n", time.Now().Format(time.TimeOnly), p, num, timeout)
	start := time.Now()
	barrierCtx, cancel := context.WithTimeout(ctx, timeout)
	err := p.barrier(barrierCtx, req)
	cancel()
	switch {
	case err == nil:
		Logf("[%s %s] barrier %d: every peer reached it after %v\n", time.Now().Format(time.TimeOnly), p, num, time.Since(start))
		return nil
	case req.final() && ctx.Err() == nil:
		// The peer returns results that can lack requests of a late or
		// stopped peer, so the error shows without verbose logging.
		Printf("[%s %s] final barrier failed after %v; the results can lack requests of a late or stopped peer: %v\n", time.Now().Format(time.TimeOnly), p, time.Since(start), err)
		return nil
	default:
		return fmt.Errorf("%s: %w", p, err)
	}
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
	ctrls := make([]*Control, n)
	for i := range ctrls {
		ctrls[i] = NewControl()
	}
	localServerOpts := []gorums.LocalServerOption{gorums.WithLocalOptions(opts.ServerOptions()...)}
	if opts.RequestTiming {
		localServerOpts = append(localServerOpts, gorums.WithLocalOptionFunc(func(id gorums.ID) gorums.ServerOption {
			return gorums.WithServerInterceptors(ctrls[id-1].TimingInterceptor)
		}))
	}
	servers, stop, err := gorums.NewLocalServers(n, append(localServerOpts, localOpts...)...)
	if err != nil {
		return nil, err
	}
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make([][]*Result, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, srv := range servers {
		p := newPeer(srv, ctrls[i])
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
// and reply at once, so the last node to leave the final barrier would exit
// before its peers have its last replies, and their barrier would return an
// error.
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

// BarrierTimeout returns how long a peer of a run with numNodes nodes waits
// in a barrier for its peers, after the latest end of the benchmark before
// the barrier (see [Peer.Run]). Most peers reach a barrier within
// milliseconds of each other, so a barrier ends long before this bound. The
// bound matters when a peer fails or the whole run is slow. It grows with the
// run size, because the skew between the nodes' start times grows with it,
// and it is at most 20 seconds.
func BarrierTimeout(numNodes int) time.Duration {
	const (
		base       = 3 * time.Second
		perNode    = 300 * time.Millisecond
		maxTimeout = 20 * time.Second
	)
	return min(base+time.Duration(numNodes)*perNode, maxTimeout)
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
