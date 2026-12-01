package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/relab/gorums"
	"github.com/relab/gorums/benchkit"
	"github.com/relab/gorums/benchkit/benchmark"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// flags embeds the benchkit standard flag contract (benchmarks, self, remotes,
// workers, payload, rate, time, output, verbose) and adds the
// gorums-specific extras the reference tool exposes.
type flags struct {
	*benchkit.StandardFlags
	maxAsync    int
	server      string
	serverStats bool
	configSize  int
	qSize       int
	sendQueue   uint
	recvQueue   uint
	list        bool
	label       string
	compare     string
}

func parseFlags() *flags {
	// The standard contract flags are registered by benchkit so this binary
	// complies with what sweep launches; the extras below are gorums-specific.
	f := &flags{StandardFlags: benchkit.RegisterFlags(flag.CommandLine)}
	flag.IntVar(&f.maxAsync, "max-async", 1000, "Maximum number of async calls that can be in flight at once.")
	flag.StringVar(&f.server, "server", "", "Run a benchmark server on given `address`.")
	flag.BoolVar(&f.serverStats, "server-stats", false, "Show server statistics separately.")
	flag.IntVar(&f.configSize, "config-size", 4, "Size of the configuration to use. In local mode this is the number of in-process servers and must be >= 1. In coordinator mode, values < 1 or greater than the number of remotes use all remotes. Ignored in distributed mode (-self), where every remote is used.")
	flag.IntVar(&f.qSize, "quorum-size", 0, "Number of replies to wait for before completing a quorum call.")
	flag.UintVar(&f.sendQueue, "send-queue", gorums.DefaultSendQueueSize, "The per-node send queue size of the client and the server; must be positive.")
	flag.UintVar(&f.recvQueue, "recv-queue", gorums.DefaultRecvQueueSize, "The receive queue size of the client and the server; must be positive.")
	flag.BoolVar(&f.list, "list", false, "List all available benchmarks.")
	flag.StringVar(&f.label, "label", "", "Label for this run, stored in the output file.")
	flag.StringVar(&f.compare, "compare", "", "Compare against results in this `file`.")
	flag.Parse()
	mode, err := normalizeStreamMode(f.StreamMode)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	f.StreamMode = mode
	if err := f.checkQueueSizes(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	return f
}

// normalizeStreamMode validates the -stream-mode flag value and normalizes
// its default: "" and "dual" both resolve to "dual"; "dedup" passes through
// unchanged. Any other value is rejected.
func normalizeStreamMode(mode string) (string, error) {
	switch mode {
	case "", "dual":
		return "dual", nil
	case "dedup":
		return mode, nil
	default:
		return "", fmt.Errorf("invalid -stream-mode %q (want: dual or dedup)", mode)
	}
}

func (f *flags) options() benchkit.Options {
	opts := f.StandardFlags.Options()
	opts.MaxAsync = f.maxAsync
	opts.SendQueue, opts.RecvQueue = f.sendQueue, f.recvQueue
	return opts
}

// checkQueueSizes returns an error if the -send-queue or -recv-queue flag is
// zero, because each Gorums queue-size option requires a positive size.
func (f *flags) checkQueueSizes() error {
	if f.sendQueue == 0 {
		return errors.New("-send-queue must be positive")
	}
	if f.recvQueue == 0 {
		return errors.New("-recv-queue must be positive")
	}
	return nil
}

func (f *flags) dialOpts() []gorums.DialOption {
	return []gorums.DialOption{
		gorums.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
		gorums.WithDialRecvQueue(f.recvQueue),
		gorums.WithDialSendQueue(f.sendQueue),
	}
}

// target configures the benchmark target for local mode (no -remotes) or
// coordinator mode (-remotes set). It returns the target and a cleanup
// function that must be deferred by the caller. The mode selection and setup
// live in benchmark.SetupTarget.
func (f *flags) target(opts *benchkit.Options, dialOpts []gorums.DialOption) (benchmark.Target, func()) {
	target, cleanup, err := benchmark.SetupTarget(opts, f.Remotes, f.configSize, dialOpts...)
	checkf("Failed to set up benchmark target: %v", err)
	return target, cleanup
}

// quorumSize resolves the -quorum-size flag against the configuration size,
// clamping it to numNodes. Unset, it is a majority. The threshold counts the
// local node's in-process reply, so anything below a majority can be satisfied
// without contacting a peer.
func (f *flags) quorumSize(numNodes int) int {
	switch {
	case f.qSize < 1:
		return numNodes/2 + 1
	case f.qSize > numNodes:
		return numNodes
	default:
		return f.qSize
	}
}

func (f *flags) report(results []*benchkit.Result, opts benchkit.Options) {
	benchkit.PrintResults(os.Stdout, results, opts, f.serverStats, f.Self)
	// In distributed mode -self names this node, so it labels the run when
	// -label is unset. The written report and the comparison use the same one.
	label := f.label
	if label == "" && f.Self != "" {
		label = f.Self
	}
	if f.Output != "" {
		checkf("Failed to write results: %v", benchkit.WriteLabeledReport(results, label, f.Output))
	}
	if f.compare != "" {
		checkf("Failed to compare results: %v", benchkit.CompareWithBaseline(f.compare, label, results, os.Stdout))
	}
}

func runServer(addr string, opts benchkit.Options) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)

	lis, err := net.Listen("tcp", addr)
	checkf("Failed to listen on '%s': %v", addr, err)

	ctrl := benchkit.NewControl()
	serverOpts := opts.ServerOptions()
	if opts.RequestTiming {
		serverOpts = append(serverOpts, gorums.WithRequestTiming(ctrl.Stats().RequestTiming()))
	}
	srv := gorums.NewServer(serverOpts...)
	benchmark.RegisterServices(srv, ctrl)
	go func() { checkf("serve failed: %v", srv.Serve(lis)) }()
	benchkit.Logf("Running benchmark server on '%s'\n", addr)

	<-signals
	srv.Stop()
}

func main() {
	f := parseFlags()
	benchkit.SetVerbose(f.Verbose)

	if f.list {
		benchkit.ListBenches(os.Stdout, benchmark.Descriptions())
		return
	}

	stopProfilers, err := benchkit.StartProfilers(f.CPUProfile, f.MemProfile, f.Trace)
	checkf("Failed to start profiling: %v", err)
	defer func() { checkf("Failed to stop profiling: %v", stopProfilers()) }()

	benchkit.ArmFaultInjection(f.FaultKillAfter)

	if f.server != "" {
		runServer(f.server, f.options())
		return
	}

	opts := f.options()
	if f.Self != "" {
		f.runDistributed(opts)
		return
	}
	target, cleanup := f.target(&opts, f.dialOpts())
	defer cleanup()

	opts.QuorumSize = f.quorumSize(opts.NumNodes)

	results, err := benchmark.Run(context.Background(), f.Benchmarks, target, opts)
	checkf("Error running benchmarks: %v", err)
	f.report(results, opts)
}

// runDistributed runs this node of a distributed run (-self set) through the
// whole peer lifecycle of benchkit.Peer.Run, and then writes the report.
func (f *flags) runDistributed(opts benchkit.Options) {
	p, err := benchmark.ListenDistributed(&opts, f.Self, f.Remotes, f.dialOpts()...)
	checkf("Failed to set up distributed node: %v", err)
	opts.QuorumSize = f.quorumSize(opts.NumNodes)
	results, err := p.Run(context.Background(), f.Benchmarks, benchmark.Workload(), opts)
	checkf("Error running benchmarks: %v", err)
	f.report(results, opts)
}

func checkf(format string, args ...any) {
	for _, arg := range args {
		if err, _ := arg.(error); err != nil {
			fmt.Fprintf(os.Stderr, format, args...)
			os.Exit(1) // skipcq: RVV-A0003
		}
	}
}
