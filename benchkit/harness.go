package benchkit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/relab/gorums"
	"golang.org/x/exp/collection/set"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
)

// memSnapshot captures heap allocation counters for computing client-side
// per-op memory stats across a measurement window.
type memSnapshot struct {
	ms runtime.MemStats
}

// read records the current heap allocation counters.
func (m *memSnapshot) read() { runtime.ReadMemStats(&m.ms) }

// delta returns the allocations and bytes allocated per operation between m and
// end, or zero when totalOps is zero.
func (m memSnapshot) delta(end memSnapshot, totalOps uint64) (allocsPerOp, memPerOp uint64) {
	if totalOps == 0 {
		return 0, 0
	}
	return (end.ms.Mallocs - m.ms.Mallocs) / totalOps,
		(end.ms.TotalAlloc - m.ms.TotalAlloc) / totalOps
}

// benchSlack bounds the scheduling and shutdown slack on top of the run
// duration for a single benchmark invocation. A hung RPC is thus surfaced as a
// timeout rather than a hang.
var benchSlack = 30 * time.Second

// Options controls the parameters shared by every benchmark the harness runs.
type Options struct {
	Workers    int           // Number of concurrent worker goroutines
	Duration   time.Duration // Duration of benchmark
	MaxAsync   int           // Max async calls at once
	NumNodes   int           // Number of nodes to include in configuration
	Payload    int           // Size of message payload
	QuorumSize int           // Number of messages to wait for
	Rate       int           // Target sends per second per node; 0 means unlimited (saturate)
	Remote     bool          // Whether the servers are remote (true) or local (false)
	StatsMode  StatsMode     // Aggregate latency backing store; 0 = StatsMode_EXACT (default)
	Interval   time.Duration // Ticker interval for per-interval metrics; 0 = disabled
	BenchName  string        // Benchmark name, stamped by Run before invoking Bench.Run
	RateStep   int           // Rate increment per step during the ramp; 0 = disabled
	// RateStepMax is the maximum target rate during the ramp; 0 = disabled. The
	// duration of each ramp step is derived: Duration divided evenly across the
	// rate levels (rampSteps), so a ramp always spans exactly Duration and ends
	// exactly at RateStepMax.
	RateStepMax int
	StreamMode  string // Symmetric stream topology: "dual" (default) or "dedup"
	// CallTimeout is the per-call deadline for quorum-call workloads; 0 =
	// disabled. With a deadline, a call stalled behind an unresponsive peer
	// fails the run with DeadlineExceeded — an attributable error in the
	// manifest — instead of silently zeroing the node's throughput until the
	// run-scoped context expires.
	CallTimeout time.Duration
	// SendQueue and RecvQueue record the queue sizes the run is configured
	// with, so results differing only by queue size stay distinguishable.
	// Zero keeps the Gorums default for that queue.
	SendQueue uint
	RecvQueue uint
	// RequestTiming makes a peer of a distributed run record the server-side
	// receive-queue and handler time of each workload request as named
	// series; see [Control.TimingInterceptor]. [ListenPeer] reads it.
	RequestTiming bool
}

// rampEnabled reports whether rate ramping is active: both ramp options
// (RateStep, RateStepMax) must be set.
func (o Options) rampEnabled() bool {
	return o.RateStep > 0 && o.RateStepMax > 0
}

// rampSteps returns the number of offered-load levels in a ramp: one per
// RateStep increment from the start rate up to and including RateStepMax, where
// a partial final increment still counts as a level. A start rate at or above
// RateStepMax yields a single level.
func (o Options) rampSteps() int {
	span := o.RateStepMax - o.startRate()
	if span <= 0 {
		return 1
	}
	return (span+o.RateStep-1)/o.RateStep + 1
}

// startRate returns the offered rate of the first measurement phase: Rate
// normally, but RateStep when ramping is enabled and Rate is unset, so a
// ramped run climbs from the first step instead of starting unlimited and
// dropping at the first transition.
func (o Options) startRate() int {
	if o.rampEnabled() && o.Rate <= 0 {
		return o.RateStep
	}
	return o.Rate
}

// StreamDedupOption returns the [gorums.WithStreamDedup] server option when the
// stream mode requests deduplication, or nil otherwise.
func (o Options) StreamDedupOption() gorums.ServerOption {
	if o.StreamMode == "dedup" {
		return gorums.WithStreamDedup()
	}
	return nil
}

// QueueOptions returns the server options that set the run's queue sizes,
// omitting the option for a queue whose size is zero.
func (o Options) QueueOptions() []gorums.ServerOption {
	var opts []gorums.ServerOption
	if o.RecvQueue > 0 {
		opts = append(opts, gorums.WithServerRecvQueue(o.RecvQueue))
	}
	if o.SendQueue > 0 {
		opts = append(opts, gorums.WithServerSendQueue(o.SendQueue))
	}
	return opts
}

// ServerOptions returns the server options this run's configuration implies,
// with any that do not apply omitted.
func (o Options) ServerOptions() []gorums.ServerOption {
	var opts []gorums.ServerOption
	if opt := o.StreamDedupOption(); opt != nil {
		opts = append(opts, opt)
	}
	return append(opts, o.QueueOptions()...)
}

// Validate checks the generic constraints every benchkit binary shares,
// independent of workload topology; topology-specific checks (e.g. node
// counts) belong to the caller. [Run] calls this before executing any
// benchmark.
func (o Options) Validate() error {
	switch {
	case o.Workers < 1:
		return fmt.Errorf("workers must be >= 1, got %d", o.Workers)
	case o.Duration <= 0:
		return fmt.Errorf("duration must be > 0, got %v", o.Duration)
	case o.Payload < 0:
		return fmt.Errorf("payload must be >= 0, got %d", o.Payload)
	case o.Rate < 0:
		return fmt.Errorf("rate must be >= 0, got %d", o.Rate)
	case o.Interval < 0:
		return fmt.Errorf("interval must be >= 0, got %v", o.Interval)
	case o.CallTimeout < 0:
		return fmt.Errorf("call timeout must be >= 0, got %v", o.CallTimeout)
	case o.RateStep < 0:
		return fmt.Errorf("rate step must be >= 0, got %d", o.RateStep)
	case o.RateStepMax < 0:
		return fmt.Errorf("rate step max must be >= 0, got %d", o.RateStepMax)
	case (o.RateStep > 0) != (o.RateStepMax > 0):
		return fmt.Errorf("rate-step and rate-step-max must both be set or both be zero, got rate-step=%d rate-step-max=%d", o.RateStep, o.RateStepMax)
	case o.rampEnabled() && o.RateStepMax < o.RateStep:
		return fmt.Errorf("rate-step-max (%d) must be >= rate-step (%d)", o.RateStepMax, o.RateStep)
	}
	switch o.StreamMode {
	case "", "dual", "dedup":
	default:
		return fmt.Errorf("invalid stream mode %q (want: dual or dedup)", o.StreamMode)
	}
	return nil
}

// Bench is a named, runnable benchmark. Run performs one measured campaign with
// the given options and returns this node's Result. Run returns soon after ctx
// ends, typically by deriving its context from ctx with [BenchContext]. The
// harness (Run) stamps the shared run metadata (name, node count, mode,
// duration, …) onto the returned Result, so a Bench.Run closure only fills in
// the measured fields.
type Bench struct {
	Name        string
	Description string
	Run         func(context.Context, Options) (*Result, error)
}

// checkUniqueNames returns an error if two of benches have the same name.
func checkUniqueNames(benches []Bench) error {
	distinct := make(set.Set[string], len(benches))
	for _, b := range benches {
		if !distinct.Insert(b.Name) {
			return fmt.Errorf("two benchmarks are named %q", b.Name)
		}
	}
	return nil
}

// ListBenches writes a name/description listing of benches to w, one per
// line, aligned by tab.
func ListBenches(w io.Writer, benches []Bench) {
	tw := tabwriter.NewWriter(w, 0, 0, 4, ' ', 0)
	for _, b := range benches {
		fmt.Fprintf(tw, "%s:\t%s\n", b.Name, b.Description)
	}
	tw.Flush()
}

// BenchContext returns a context derived from ctx and bounded by the
// benchmark's run duration plus a fixed slack, so a stuck RPC fails the
// benchmark instead of blocking indefinitely.
func BenchContext(ctx context.Context, opts Options) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, benchBound(opts))
}

// benchBound returns how long a benchmark with opts can run: its duration plus
// [benchSlack].
func benchBound(opts Options) time.Duration {
	return opts.Duration + benchSlack
}

// CollectReplies drains a ResponseSeq into a map keyed by node ID. It returns
// the joined errors observed from any node so that a single failing server is
// not silently dropped and so the caller sees every failure, not just the
// first.
func CollectReplies[T proto.Message](seq gorums.ResponseSeq[T]) (map[uint32]T, error) {
	replies := make(map[uint32]T)
	var errs []error
	for r := range seq {
		if r.Err != nil {
			errs = append(errs, fmt.Errorf("node %d: %w", r.NodeID, r.Err))
			continue
		}
		replies[r.NodeID] = r.Value
	}
	return replies, errors.Join(errs...)
}

// ErrRunOver is returned by a workload op to signal that the measurement run is
// over (e.g. a straggler's peers have already finished and closed their
// listeners): the worker that receives it stops cleanly, and the op is recorded
// neither as a success nor as a failure. RunPhase treats it as a clean stop
// rather than a fault, so MeasureLatency returns the samples gathered before
// the run ended instead of failing.
var ErrRunOver = errors.New("benchmark run over")

// RunPhase launches numG goroutines per doOp, each calling its doOp in a tight
// loop from start until endTime or until ctx is cancelled, collecting the first
// non-nil error. When rate > 0, the goroutines for a single doOp are paced to a
// combined rate sends per second (each worker takes an equal, staggered share);
// rate <= 0 saturates. A doOp returning ErrRunOver stops its worker cleanly
// without failing the phase. Passing more than one doOp fans the phase out
// across several independent send targets that run concurrently in one shared
// errgroup, each with its own pool of numG paced workers; this is how the
// symmetric runners drive every system at once. It is the shared measurement
// skeleton used by the benchmark runners.
func RunPhase(ctx context.Context, numG, rate int, start, endTime time.Time, doOps ...func() error) error {
	var g errgroup.Group
	for _, doOp := range doOps {
		for w := range numG {
			g.Go(func() error {
				p := NewPacer(rate, numG, w, start)
				// The loop checks ctx itself: a closed-loop (nil-pacer) worker
				// never blocks in Wait, so cancellation would otherwise go
				// unnoticed and the worker would spin until endTime.
				for time.Now().Before(endTime) && ctx.Err() == nil {
					if !p.Wait(ctx) {
						return nil
					}
					if err := doOp(); err != nil {
						if errors.Is(err, ErrRunOver) {
							return nil
						}
						return err
					}
				}
				return nil
			})
		}
	}
	return g.Wait()
}

// RunOffsetCorrected runs the server-measured-latency sequence: estimate peer
// clock offsets, run the measurement send, estimate offsets again, then build
// the per-node corrected results and aggregate them into one cluster-wide
// Result.
//
// estimate samples the per-peer clock offsets and is called once before and once
// after the measurement; the offset type O differs between callers (a single
// offset map coordinator-side, one map per system in symmetric mode), so it is a
// type parameter. measure brackets the send window tightly between the two
// estimate calls: it starts the run, runs the send loop, and stops the run,
// so neither client memory accounting nor the server-measured throughput
// window includes clock-offset estimation time. buildReplies is the
// correction step: it turns the before/after offsets and the replies measure
// collected into per-node corrected Results.
func RunOffsetCorrected[O any](
	estimate func() (O, error),
	measure func() error,
	buildReplies func(before, after O) (map[uint32]*Result, error),
) (*Result, error) {
	// Estimate offsets just before the measurement window; servers measure
	// one-way latency against their own clock, so samples carry this offset.
	before, err := estimate()
	if err != nil {
		return nil, err
	}
	if err := measure(); err != nil {
		return nil, err
	}
	// Estimate offsets again after the window; averaging before and after
	// tolerates small clock drift over the run.
	after, err := estimate()
	if err != nil {
		return nil, err
	}
	replies, err := buildReplies(before, after)
	if err != nil {
		return nil, err
	}
	return AggregateServerResults(replies)
}

// OfferedOps returns the number of sends the offered-load schedule asks of one
// send target over the run: rate × duration, summed per level when ramping. It
// returns 0 for an unlimited (closed-loop) run, which has no schedule.
func (o Options) OfferedOps() float64 {
	if o.rampEnabled() {
		numSteps := o.rampSteps()
		stepSec := (o.Duration / time.Duration(numSteps)).Seconds()
		rate := o.startRate()
		var total float64
		for range numSteps {
			total += float64(rate) * stepSec
			rate = min(rate+o.RateStep, o.RateStepMax)
		}
		return total
	}
	if o.Rate <= 0 {
		return 0
	}
	return float64(o.Rate) * o.Duration.Seconds()
}

// paceTolerance is the fraction of the offered sends below which a paced run
// is reported as having fallen behind its open-loop schedule.
const paceTolerance = 0.95

// PaceWarning returns a warning if a paced run attempted fewer than 95% of the
// sends that its offered-load schedule asked for, and "" otherwise. Such a run
// could not sustain the offered rate: it degraded toward closed-loop
// saturation, while its rate markers still record the offered load.
// Sustaining rate R at per-operation latency L needs about R × L operations
// in flight. level is a suffix that names the level that fell behind, such as
// " at 100 ops/s"; pass "" for a run with a single level.
func PaceWarning(level string, sent uint64, offered float64) string {
	if offered <= 0 || float64(sent) >= paceTolerance*offered {
		return ""
	}
	return fmt.Sprintf("warning: offered rate not sustained%s: %d of %.0f scheduled sends (%.0f%%); "+
		"raise -workers (sustaining a rate needs about rate x latency in-flight ops) or lower the rate",
		level, sent, offered, 100*float64(sent)/offered)
}

// paceLevel is one offered-load level of a paced run: its rate per send
// target, its length, and the sends attempted during it across all targets.
type paceLevel struct {
	rate int
	dur  time.Duration
	sent uint64
}

// paceWarnings returns one warning per level that fell behind its schedule,
// where targets is the number of send targets that share each level. A ramp is
// checked level by level, because its top levels are where the workers run out,
// and the lower levels would hide that shortfall in a whole-run count. A
// single-level run gets the [PaceWarning] message.
func paceWarnings(levels []paceLevel, targets int) []string {
	var msgs []string
	for _, l := range levels {
		offered := float64(l.rate) * l.dur.Seconds() * float64(targets)
		level := ""
		if len(levels) > 1 {
			level = fmt.Sprintf(" at %d ops/s", l.rate)
		}
		if msg := PaceWarning(level, l.sent, offered); msg != "" {
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

// runMeasure executes the measurement phase, applying rate ramping if both
// ramp options (RateStep, RateStepMax) are set. When the run is paced, it
// counts the attempted sends and warns on stderr for each offered-load level
// that fell behind its schedule (see [PaceWarning]); the count is one atomic
// add per send, taken only on the paced path, where each send already pays a
// timer wait. The unlimited (closed-loop) path is untouched.
func runMeasure(ctx context.Context, ticker *Ticker, opts Options, doOps ...func() error) error {
	if opts.OfferedOps() <= 0 {
		return runSchedule(ctx, ticker, opts, nil, doOps...)
	}
	var sent atomic.Uint64
	counted := make([]func() error, len(doOps))
	for i, doOp := range doOps {
		counted[i] = func() error {
			sent.Add(1)
			return doOp()
		}
	}
	var levels []paceLevel
	var levelStart uint64
	levelDone := func(rate int, dur time.Duration) {
		total := sent.Load()
		levels = append(levels, paceLevel{rate: rate, dur: dur, sent: total - levelStart})
		levelStart = total
	}
	if err := runSchedule(ctx, ticker, opts, levelDone, counted...); err != nil {
		return err
	}
	for _, msg := range paceWarnings(levels, len(doOps)) {
		fmt.Fprintln(os.Stderr, msg)
	}
	return nil
}

// runSchedule drives the offered-load schedule. It emits a RateStep event on
// the ticker before each rate transition. When ramping is disabled, the entire
// Duration runs at opts.Rate. A ramp starts at opts.startRate (RateStep when
// Rate is unset), climbs by RateStep per level up to RateStepMax, and divides
// Duration evenly across the levels, so it always spans exactly Duration and
// ends exactly at RateStepMax. Passing more than one doOp fans the phase out
// across independent send targets, as the symmetric runners do (see [RunPhase]).
// When levelDone is not nil, it is called after each level with that level's
// rate and length; the lengths add up to Duration.
func runSchedule(ctx context.Context, ticker *Ticker, opts Options, levelDone func(rate int, dur time.Duration), doOps ...func() error) error {
	if !opts.rampEnabled() {
		start := time.Now()
		if err := RunPhase(ctx, opts.Workers, opts.Rate, start, start.Add(opts.Duration), doOps...); err != nil {
			return err
		}
		if levelDone != nil {
			levelDone(opts.Rate, opts.Duration)
		}
		return nil
	}
	// Rate-ramp mode: one phase per offered-load level.
	numSteps := opts.rampSteps()
	stepDur := opts.Duration / time.Duration(numSteps)
	currentRate := opts.startRate()
	for i := range numSteps {
		dur := stepDur
		if i == numSteps-1 {
			// The last level absorbs the integer-division remainder.
			dur = opts.Duration - time.Duration(i)*stepDur
		}
		stepStart := time.Now()
		if err := RunPhase(ctx, opts.Workers, currentRate, stepStart, stepStart.Add(dur), doOps...); err != nil {
			return err
		}
		if levelDone != nil {
			levelDone(currentRate, dur)
		}
		if i < numSteps-1 {
			currentRate = min(currentRate+opts.RateStep, opts.RateStepMax)
			ticker.RateStep(int64(currentRate))
		}
	}
	return nil
}

// StartRemote resets the remote servers' op counters and Stats baselines at the
// start of a client-measured run, so the Stop reply observes only the work done
// in the measurement window. It is a no-op in local mode, where the in-process
// servers share the client's heap and their memory stats cannot be separated.
func StartRemote(ctx context.Context, cfg Config, opts Options) error {
	if !opts.Remote {
		return nil
	}
	_, err := NewControlClient(cfg).Start(ctx, StartRequest_builder{StatsMode: opts.StatsMode}.Build()).All()
	return err
}

// StopRemote collects each remote server's per-op memory stats via
// [Control.Stop] and appends them to result, together with the servers' named
// metrics merged by name. It returns an error when the metrics do not merge,
// hold a server-measured series, or share a name with a metric of result. It
// returns the per-server Stop replies keyed by node ID so callers can verify
// them (see [WithVerify]). It is the counterpart to [StartRemote] and is
// likewise a no-op in local mode, where it returns a nil map.
func StopRemote(ctx context.Context, cfg Config, opts Options, result *Result) (map[uint32]*Result, error) {
	if !opts.Remote {
		return nil, nil
	}
	replies, err := CollectReplies(NewControlClient(cfg).Stop(ctx, &StopRequest{}).Results())
	if err != nil {
		return nil, err
	}
	if err := result.addServerStats(replies, nil); err != nil {
		return nil, err
	}
	return replies, nil
}

// stopRemoteCorrected collects each remote server's Stop reply, estimates the
// servers' clock offsets again, and appends the replies to result as
// [StopRemote] does, with each reply's server-measured series corrected by the
// average of the before offsets and the new estimate. It returns the corrected
// replies keyed by node ID. The estimate runs after Control.Stop, so its
// ClockSync rounds are not part of the servers' statistics.
func stopRemoteCorrected(ctx context.Context, cfg Config, result *Result, before map[uint32]int64) (map[uint32]*Result, error) {
	replies, err := CollectReplies(NewControlClient(cfg).Stop(ctx, &StopRequest{}).Results())
	if err != nil {
		return nil, err
	}
	after, err := EstimateOffsets(ctx, cfg)
	if err != nil {
		return nil, err
	}
	LogOffsets("servers", before, after)
	if err := result.addServerStats(replies, AverageOffsets(before, after)); err != nil {
		return nil, err
	}
	return replies, nil
}

// SetupFunc builds, once per run and configuration, the operation that the
// harness measures. Work such as creating the client and request belongs in
// the SetupFunc, so it is not measured. The operation can record named metrics
// into stats, the client Stats of the measurement window, with [Stats.Series]
// and [Stats.Counter]; they join the metrics of the Result. Every
// configuration of a run gets the same stats.
type SetupFunc func(ctx context.Context, cfg Config, opts Options, stats *Stats) func() error

// MeasureLatency runs one client-measured window and returns its Result.
// It calls setup once for each configuration in configs and runs all the
// returned operations concurrently, paced by opts. It measures the latency of
// each successful operation and counts each failed operation. An operation
// that returns [ErrRunOver] stops its worker and is not counted.
// One configuration measures a single client; one configuration per peer
// measures a symmetric system. MeasureLatency does not call [StartRemote] or
// [StopRemote]; the caller does.
func MeasureLatency(ctx context.Context, opts Options, configs iter.Seq[Config], setup SetupFunc) (*Result, error) {
	m := StartMeasurement(opts)
	var doOps []func() error
	for cfg := range configs {
		op := setup(ctx, cfg, opts, m.Stats)
		doOps = append(doOps, func() error {
			start := time.Now()
			err := op()
			if err != nil {
				if errors.Is(err, ErrRunOver) {
					// The workload declared the run over: pass the sentinel
					// through to RunPhase so this worker stops, recording the
					// op neither as a success nor as a failure.
					return err
				}
				// Count the failed op and continue: a saturating workload can
				// see failed quorum calls, and aborting the run on the first
				// one turns graceful degradation into a crash. FailedOps records
				// them; only latencies of successful ops feed TotalOps and the
				// latency distribution.
				m.RecordError()
				return nil
			}
			m.Stats.AddLatency(time.Since(start))
			return nil
		})
	}
	if err := runMeasure(ctx, m.ticker, opts, doOps...); err != nil {
		m.stop()
		return nil, err
	}
	return m.Finish()
}

// MeasureOneWay builds the client-side send window for a server-measured run. It
// wraps each one-way send into a doOp that records a client op on success (the
// op count feeds only the throughput time-series; latency is measured server
// side) and returns the Measurement together with a window closure that starts
// the measurement, runs the paced phase via runMeasure, and stops the
// measurement. Server-measured runners therefore get rate ramping and ticker
// rate-step events without counting work outside the send window. Passing more
// than one send fans the window out across independent targets, as the
// symmetric multicast runner does.
//
// MeasureOneWay owns only the send window: the caller feeds window into
// RunOffsetCorrected as the measure step and Attaches the resulting Result to
// the returned Measurement. Any pre/post-window work (server resets, client
// memory snapshots, outbound flushes) stays with the caller.
func MeasureOneWay(ctx context.Context, opts Options, sends ...func() error) (*Measurement, func() error) {
	m := newMeasurement(opts)
	window := m.oneWayWindow(ctx, opts, sends...)
	return m, window
}

// oneWayWindow returns the send window of m for [MeasureOneWay]: it wraps each
// send into a doOp that records a client op on success, and the window starts
// m, runs the paced phase via runMeasure, and stops m.
func (m *Measurement) oneWayWindow(ctx context.Context, opts Options, sends ...func() error) func() error {
	doOps := make([]func() error, len(sends))
	for i, send := range sends {
		doOps[i] = func() error {
			if err := send(); err != nil {
				return err
			}
			m.Stats.AddOp()
			return nil
		}
	}
	return func() error {
		m.start()
		defer m.stop()
		return runMeasure(ctx, m.ticker, opts, doOps...)
	}
}

// LifecycleOption customizes the reusable lifecycles built by ClientMeasured
// and ServerMeasured with optional hooks.
type LifecycleOption func(*lifecycleHooks)

// lifecycleHooks holds the optional hooks of one lifecycle. The zero value
// disables every hook.
type lifecycleHooks struct {
	quiesce   func(context.Context) error
	verify    func(map[uint32]*Result) error
	clockSync bool
}

// newLifecycleHooks applies opts to a zero hook set.
func newLifecycleHooks(opts []LifecycleOption) lifecycleHooks {
	var h lifecycleHooks
	for _, o := range opts {
		o(&h)
	}
	return h
}

// runQuiesce invokes the quiesce hook when one is registered.
func (h lifecycleHooks) runQuiesce(ctx context.Context) error {
	if h.quiesce == nil {
		return nil
	}
	return h.quiesce(ctx)
}

// WithQuiesce registers a drain hook invoked after the measurement window
// closes and before Control.Stop collects the server-side statistics, letting
// a benchmark drain in-flight operations so the boundary measurement observes
// them. The context is the run's BenchContext; a non-nil error fails the run.
func WithQuiesce(f func(context.Context) error) LifecycleOption {
	return func(h *lifecycleHooks) { h.quiesce = f }
}

// runVerify invokes the verify hook when one is registered.
func (h lifecycleHooks) runVerify(replies map[uint32]*Result) error {
	if h.verify == nil {
		return nil
	}
	return h.verify(replies)
}

// WithVerify registers a correctness check over the per-server Control.Stop
// replies, keyed by node ID, invoked after the measurement completes. A
// non-nil error fails the run, so no result file is written for a run that
// does not verify (e.g. reject when per-server TotalOps diverge beyond a
// tolerance). The server-measured series in the replies are already corrected
// for each server's clock offset. In a local client-measured run there are no
// remote replies and the hook receives a nil map.
func WithVerify(f func(map[uint32]*Result) error) LifecycleOption {
	return func(h *lifecycleHooks) { h.verify = f }
}

// WithClockSync makes a remote [ClientMeasured] run estimate the clock offset
// of each server before Control.Start and again after Control.Stop, and
// correct the servers' server-measured series by the average of the two
// estimates. A server records such a series with [Series.AddBySender], timed
// from a stamp that the client set. Both estimates run outside the
// measurement window, as in [ServerMeasured]. A local run has no server replies
// and synchronizes no clocks. [ServerMeasured] always synchronizes clocks and
// ignores this option.
func WithClockSync() LifecycleOption {
	return func(h *lifecycleHooks) { h.clockSync = true }
}

// ClientMeasured returns a [Bench].Run function that measures, on the client,
// the latency and throughput of the operation that setup builds for cfg.
// In remote mode, the Result also holds each server's memory stats and named
// metrics from its Control.Stop reply. A server-measured series is an error,
// unless [WithClockSync] corrects it. The lifecycle options add hooks, such as
// [WithQuiesce], [WithVerify], and [WithClockSync].
func ClientMeasured(cfg Config, setup SetupFunc, lifecycleOpts ...LifecycleOption) func(context.Context, Options) (*Result, error) {
	hooks := newLifecycleHooks(lifecycleOpts)
	return func(ctx context.Context, opts Options) (*Result, error) {
		ctx, cancel := BenchContext(ctx, opts)
		defer cancel()
		syncClocks := hooks.clockSync && opts.Remote
		var before map[uint32]int64
		if syncClocks {
			var err error
			if before, err = EstimateOffsets(ctx, cfg); err != nil {
				return nil, err
			}
		}
		if err := StartRemote(ctx, cfg, opts); err != nil {
			return nil, err
		}
		result, err := MeasureLatency(ctx, opts, slices.Values([]Config{cfg}), setup)
		if err != nil {
			return nil, err
		}
		if err := hooks.runQuiesce(ctx); err != nil {
			return nil, err
		}
		var replies map[uint32]*Result
		if syncClocks {
			replies, err = stopRemoteCorrected(ctx, cfg, result, before)
		} else {
			replies, err = StopRemote(ctx, cfg, opts, result)
		}
		if err != nil {
			return nil, err
		}
		if err := hooks.runVerify(replies); err != nil {
			return nil, err
		}
		return result, nil
	}
}

// ServerMeasured returns a [Bench].Run function that measures, on the servers
// in cfg, the one-way latency and throughput of the operation that setup
// builds. The operation must stamp and send one one-way message. The Result
// combines the servers' latency samples, each corrected for its clock offset
// to the client. A failed send fails the run. The lifecycle options add hooks,
// such as [WithQuiesce] and [WithVerify].
func ServerMeasured(cfg Config, setup SetupFunc, lifecycleOpts ...LifecycleOption) func(context.Context, Options) (*Result, error) {
	hooks := newLifecycleHooks(lifecycleOpts)
	return func(ctx context.Context, opts Options) (*Result, error) {
		ctx, cancel := BenchContext(ctx, opts)
		defer cancel()
		control := NewControlClient(cfg)
		m := newMeasurement(opts)
		window := m.oneWayWindow(ctx, opts, setup(ctx, cfg, opts, m.Stats))
		var startMem, endMem memSnapshot
		var replies map[uint32]*Result

		measure := func() error {
			// Start, the memory snapshots, and Stop are issued here, inside the
			// window estimate() brackets, so the two clock-sync phases (50
			// sequential RPC rounds each) never inflate client per-op memory
			// accounting or the server-measured throughput window.
			if _, err := control.Start(ctx, StartRequest_builder{StatsMode: opts.StatsMode}.Build()).All(); err != nil {
				return err
			}
			startMem.read()
			if err := window(); err != nil {
				return err
			}
			if err := hooks.runQuiesce(ctx); err != nil {
				return err
			}
			endMem.read()
			var err error
			replies, err = CollectReplies(control.Stop(ctx, &StopRequest{}).Results())
			return err
		}
		estimate := func() (map[uint32]int64, error) {
			return EstimateOffsets(ctx, cfg)
		}
		buildReplies := func(before, after map[uint32]int64) (map[uint32]*Result, error) {
			LogOffsets("servers", before, after)
			offsets := AverageOffsets(before, after)
			for id, reply := range replies {
				reply.CorrectLatencies(offsets[id])
			}
			// Verify the corrected per-server replies: exactly what the
			// aggregation step below will combine.
			if err := hooks.runVerify(replies); err != nil {
				return nil, err
			}
			return replies, nil
		}
		resp, err := RunOffsetCorrected(estimate, measure, buildReplies)
		if err != nil {
			m.stop()
			return nil, err
		}
		if err := m.Attach(resp); err != nil {
			return nil, err
		}

		// Divide the client-side memory delta by the client's own send count;
		// resp.GetTotalOps() aggregates over all servers (N x the sends for
		// multicast) and would under-report the per-send client cost.
		clientAllocs, clientMem := startMem.delta(endMem, m.Stats.Ops())
		resp.SetAllocsPerOp(clientAllocs)
		resp.SetMemPerOp(clientMem)
		return resp, nil
	}
}

// Run runs the benchmarks whose names match sel, with opts, and returns their
// results sorted by name, each stamped with the run metadata from opts. Run
// returns an error when sel matches no benchmark, and when a benchmark returns
// a result that holds a server-measured series but that neither
// [Measurement.Finish] nor [Measurement.Attach] built, since no lifecycle
// corrected the series. When ctx ends, the running benchmark stops, and Run
// returns an error that wraps ctx.Err().
func Run(ctx context.Context, sel *regexp.Regexp, benches []Bench, opts Options) ([]*Result, error) {
	if err := opts.Validate(); err != nil {
		return nil, fmt.Errorf("invalid options: %w", err)
	}
	if opts.StreamMode == "" {
		opts.StreamMode = "dual"
	}
	mode := "local"
	if opts.Remote {
		mode = "remote"
	}
	if err := checkUniqueNames(benches); err != nil {
		return nil, err
	}
	var matched bool
	var results []*Result
	for _, b := range benches {
		if !sel.MatchString(b.Name) {
			continue
		}
		matched = true
		opts.BenchName = b.Name
		result, err := b.Run(ctx, opts)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("benchmark %s: %w", b.Name, err)
		}
		// Every lifecycle that corrects clock offsets builds its result with
		// Finish or Attach, which stamp the config.
		if result.GetConfig() == nil {
			if err := serverMeasuredMetric(result.GetMetrics(), "a result that neither Measurement.Finish nor Measurement.Attach built"); err != nil {
				return nil, fmt.Errorf("benchmark %s: %w", b.Name, err)
			}
		}
		// The runner stamped the measurement mode via Finish/Attach; preserve it
		// while filling in the rest of the metadata from opts.
		result.SetConfig(RunConfig_builder{
			Name:            b.Name,
			NumNodes:        int32(opts.NumNodes),
			Mode:            mode,
			Duration:        int64(opts.Duration),
			Workers:         int32(opts.Workers),
			Payload:         int32(opts.Payload),
			Rate:            int64(opts.Rate),
			Interval:        int64(opts.Interval),
			MeasurementMode: result.GetConfig().GetMeasurementMode(),
			StatsMode:       opts.StatsMode,
			StreamMode:      opts.StreamMode,
			QuorumSize:      int32(opts.QuorumSize),
			MaxAsync:        int32(opts.MaxAsync),
			RateStep:        int64(opts.RateStep),
			RateStepMax:     int64(opts.RateStepMax),
			CallTimeout:     int64(opts.CallTimeout),
			SendQueue:       int32(opts.SendQueue),
			RecvQueue:       int32(opts.RecvQueue),
		}.Build())
		i := sort.Search(len(results), func(i int) bool {
			return results[i].GetConfig().GetName() >= result.GetConfig().GetName()
		})
		results = append(results, nil)
		copy(results[i+1:], results[i:])
		results[i] = result
	}
	if !matched {
		return nil, fmt.Errorf("no benchmarks match %q", sel)
	}
	return results, nil
}
