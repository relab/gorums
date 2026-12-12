package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/relab/iago"
)

// command is a sweep subcommand. Each command owns a flag set, built from the
// flag groups below, so its help lists only the flags that apply to it.
type command struct {
	name    string
	args    string // the arguments after the flags, for the synopsis
	summary string // one line for the command list
	define  func(fs *flag.FlagSet, cfg *config, in *inputs)
}

// inputs holds the flag values that parseArgs resolves into cfg.
type inputs struct {
	rawHosts string
	testN    int
	profiles bool // export compact -profiles
	now      bool // collect -now
}

// commands lists the subcommands in the order that the help lists them.
var commands = []command{
	{name: "run", args: "-hosts HOSTS [flags]", summary: "run a sweep", define: defineRun},
	{name: "check", args: "-hosts HOSTS [flags]", summary: "check the hosts", define: defineCheck},
	{name: "collect", args: "[flags] [host:path]", summary: "download a detached run", define: defineCollect},
	{name: "list", args: "[flags] [host]", summary: "list detached runs", define: defineList},
	{name: "explain", args: "-model M [flags] [DIR | host:path]", summary: "triage failed runs with an LLM", define: defineExplain},
	{name: "plot", args: "[flags] DIR", summary: "regenerate the report", define: definePlot},
	{name: "verify", args: "[flags] DIR", summary: "check a run against the smoke criteria", define: defineVerify},
	{name: "export", args: "csv|compact [flags] DIR", summary: "regenerate the CSV files or the compact transfer", define: defineExport},
}

// lookupCommand returns the command with the given name.
func lookupCommand(name string) (command, bool) {
	i := slices.IndexFunc(commands, func(c command) bool { return c.name == name })
	if i < 0 {
		return command{}, false
	}
	return commands[i], true
}

// newConfig returns a config that holds the flag defaults that the flag
// definitions do not set, such as the default sweep dimensions.
func newConfig() *config {
	return &config{
		rootDir:         defaultOutRoot,
		remoteDir:       "/tmp",
		transferMode:    "rsync",
		explainProvider: providerLocal,
		explainMaxLog:   defaultExplainMaxLog,
		sweep: sweepConfig{
			numNodes:    []int{9},
			workers:     []int{1},
			payloads:    []int{0},
			rates:       []int{0},
			benchmarks:  []string{"SymmetricQuorumCall"},
			streamModes: []string{"dual"},
			reps:        1,
		},
	}
}

// newFlagSet returns the flag set of cmd, with its flags bound to cfg and in.
func newFlagSet(cmd command, cfg *config, in *inputs) *flag.FlagSet {
	fs := flag.NewFlagSet("sweep "+cmd.name, flag.ContinueOnError)
	cmd.define(fs, cfg, in)
	return fs
}

func defineRun(fs *flag.FlagSet, cfg *config, in *inputs) {
	defineHostFlags(fs, cfg, in)
	defineSSHFlags(fs, cfg)
	defineOutdirFlag(fs, cfg)
	defineDimensionFlags(fs, cfg, in)
	defineBinaryFlags(fs, cfg)
	fs.DurationVar(&cfg.duration, "duration", 10*time.Second, "measurement duration per run")
	fs.BoolVar(&cfg.verbose, "verbose", false, "pass -verbose to benchmark nodes")
	fs.StringVar(&cfg.interval, "interval", "", "pass -interval to benchmark nodes (e.g. 250ms, 0 disables events; empty = binary default)")
	fs.StringVar(&cfg.statsMode, "stats-mode", "", "pass -stats-mode to benchmark nodes (exact or hdr; empty = binary default)")
	fs.IntVar(&cfg.rateStep, "rate-step", 0, "pass -rate-step to benchmark nodes (ops/s per ramp step; 0 = no ramp)")
	fs.IntVar(&cfg.rateStepMax, "rate-step-max", 0, "pass -rate-step-max to benchmark nodes (ceiling ops/s; 0 = no ramp)")
	fs.StringVar(&cfg.extraArgs, "extra-args", "", "extra flags appended verbatim to every benchmark node command")
	fs.BoolVar(&cfg.collectProfiles, "collect-profiles", false, "pass -cpuprofile/-memprofile to every node and download the profiles alongside the result files")
	fs.BoolVar(&cfg.pgo, "pgo", false, "merge the collected CPU profiles into <outdir>/default.pgo for profile-guided optimization (implies -collect-profiles)")
	fs.IntVar(&cfg.fdLimit, "fd-limit", 65536, "raise the soft open-file limit (ulimit -Sn) for launched benchmark nodes and, in driven mode, the driver-side sweep; 0 uses the host default")
	fs.DurationVar(&cfg.trim, "trim", 0, "drop interval samples before this offset when summarizing (0 = no trim)")
	fs.BoolVar(&cfg.netcheck, "netcheck", true, "probe every host link with a ping ring before the sweep and abort on heavy packet loss")
	fs.Float64Var(&cfg.degradedBelow, "degraded-below", 0.5, "flag a run as degraded when a node's throughput falls below this fraction of the run median (0 disables)")
	fs.Float64Var(&cfg.degradedAbove, "degraded-above", 2, "flag a run as degraded when a node's throughput exceeds this multiple of the run median, which a symmetric benchmark cannot produce (0 disables)")
	fs.Float64Var(&cfg.degradedLatencyBelow, "degraded-latency-below", 0.2, "flag a run as degraded when a node's median latency falls below this fraction of the run median, too fast for the network round trip the benchmark measures (0 disables)")
	fs.Var(optionalValueFlag{&cfg.driver, "first"}, "detach", "run the sweep on a cluster-local `[host]` (default: first -hosts entry) and exit once safe to disconnect")
	fs.BoolVar(&cfg.driven, "driven", false, "internal: set automatically on the cluster-local driver; relaxes laptop-only steps (repo root, build, replay script)")
	fs.StringVar(&cfg.readyMarker, "ready-marker", "", "internal: path the driven sweep touches once its peers are dialed, so a -detach launcher knows the forwarded agent is no longer needed")
}

func defineCheck(fs *flag.FlagSet, cfg *config, in *inputs) {
	defineHostFlags(fs, cfg, in)
	defineSSHFlags(fs, cfg)
	fs.StringVar(&cfg.binaryPath, "binary", "", "benchmark binary whose lingering processes the check reports (default: the built-in benchmark)")
	fs.BoolVar(&cfg.strict, "strict", false, "also fail on busy benchmark ports, lingering benchmark processes, and port or process probes that could not run")
	fs.Var(optionalValueFlag{&cfg.driver, "first"}, "detach", "run the check from a cluster-local `[host]` (default: first -hosts entry), which measures clock skew on the LAN")
	fs.StringVar(&cfg.selfHost, "self-host", "", "internal: set by a driver-routed check to the driver's own alias, which is probed locally instead of over SSH (a host cannot SSH to itself)")
}

func defineCollect(fs *flag.FlagSet, cfg *config, in *inputs) {
	defineSSHFlags(fs, cfg)
	defineOutdirFlag(fs, cfg)
	fs.BoolVar(&in.now, "now", false, "collect a best-effort snapshot, even of an active run")
	fs.BoolVar(&cfg.wait, "wait", false, "poll the run every 15s until it has finished, then collect it")
	fs.DurationVar(&cfg.waitTimeout, "wait-timeout", 30*time.Minute, "with -wait, give up and exit non-zero after this long")
}

func defineList(fs *flag.FlagSet, cfg *config, _ *inputs) {
	defineSSHFlags(fs, cfg)
	defineOutdirFlag(fs, cfg)
}

func defineExplain(fs *flag.FlagSet, cfg *config, _ *inputs) {
	fs.StringVar(&cfg.explainProvider, "provider", providerLocal, "LLM backend: local, openai, or claude")
	fs.StringVar(&cfg.explainModel, "model", "", "model name passed to the provider (e.g. llama3.3, gpt-4o, claude-opus-4-8); required")
	fs.IntVar(&cfg.explainMaxLog, "max-log", defaultExplainMaxLog, "head+tail byte cap on the node log included in the prompt")
	fs.BoolVar(&cfg.explainCheck, "check", false, "verify that the LLM answers a trivial prompt, then exit")
	defineSSHFlags(fs, cfg)
	defineOutdirFlag(fs, cfg)
}

func definePlot(fs *flag.FlagSet, cfg *config, _ *inputs) {
	fs.BoolVar(&cfg.includeDegraded, "include-degraded", false, "keep degraded repetitions in the aggregate figures")
	fs.Var(stringListFlag(&cfg.excludeRuns), "exclude-run", "comma-separated run base names to drop from the report")
	fs.Var(stringListFlag(&cfg.excludeDims), "exclude", "comma-separated DIM=VALUE tokens to drop (DIM: benchmark, nodes, workers, payload, rate, send_queue, recv_queue, stream_mode, or a -dim name)")
}

func defineVerify(fs *flag.FlagSet, cfg *config, in *inputs) {
	defineDimensionFlags(fs, cfg, in)
	fs.StringVar(&cfg.summaryPath, "summary", "", "also write the Markdown verdict to this file")
	fs.DurationVar(&cfg.maxDrift, "max-drift", time.Millisecond, "the largest allowed absolute clock drift in the node logs")
}

func defineExport(fs *flag.FlagSet, _ *config, in *inputs) {
	fs.BoolVar(&in.profiles, "profiles", false, "with compact, include the collected CPU and heap profiles")
}

// defineHostFlags registers the flags that select the benchmark hosts.
func defineHostFlags(fs *flag.FlagSet, cfg *config, in *inputs) {
	fs.StringVar(&in.rawHosts, "hosts", "", "SSH host aliases; see 'sweep help hosts'")
	fs.IntVar(&cfg.port, "port", 9000, "base port for benchmark nodes")
}

// defineSSHFlags registers the flags of every command that reaches hosts over
// SSH.
func defineSSHFlags(fs *flag.FlagSet, cfg *config) {
	fs.StringVar(&cfg.sshConfig, "config", "", "SSH config file (default: ~/.ssh/config)")
	fs.StringVar(&cfg.remoteDir, "remote-dir", "/tmp", "remote storage root; sweep creates and uses <root>/sweep-$USER")
	fs.StringVar(&cfg.transferMode, "transfer", "rsync", "file transfer backend for driver uploads and downloads: rsync (3.2.4 or later) or sftp")
}

// defineOutdirFlag registers -outdir, which also holds the record of the
// latest detached run.
func defineOutdirFlag(fs *flag.FlagSet, cfg *config) {
	fs.StringVar(&cfg.rootDir, "outdir", defaultOutRoot, "root output directory for sweep runs")
}

// defineBinaryFlags registers the flags that select the benchmark binary.
func defineBinaryFlags(fs *flag.FlagSet, cfg *config) {
	fs.StringVar(&cfg.binaryPath, "binary", "", "pre-built Linux binary path for the hosts' architecture (required for a foreign protocol; default: auto-build for linux/amd64, or linux/$GOARCH when GOARCH is set)")
	fs.StringVar(&cfg.buildCmd, "build", "", "build command for the auto-build path; {{output}} is replaced with the output path (default: go build github.com/relab/gorums/benchkit/cmd/benchmark)")
}

// defineDimensionFlags registers the sweep dimensions and the flags that name
// a sweep's runs. run uses them to launch the runs, and verify uses them to
// know which runs to expect.
func defineDimensionFlags(fs *flag.FlagSet, cfg *config, in *inputs) {
	fs.Var(intListFlag(&cfg.sweep.numNodes), "n", "comma-separated node counts to sweep")
	fs.Var(intListFlag(&cfg.sweep.workers), "workers", "comma-separated worker counts to sweep")
	fs.Var(intListFlag(&cfg.sweep.payloads), "payload", "comma-separated payload sizes in bytes to sweep")
	fs.Var(intListFlag(&cfg.sweep.rates), "rate", "comma-separated target sends/sec per node to sweep; 0 = unlimited (saturating)")
	fs.Var(intListFlag(&cfg.sweep.sendQueues), "send-queue", "comma-separated per-node send queue sizes to sweep (default: the binary's own)")
	fs.Var(intListFlag(&cfg.sweep.recvQueues), "recv-queue", "comma-separated receive queue sizes to sweep (default: the binary's own)")
	fs.Var(stringListFlag(&cfg.sweep.benchmarks), "benchmarks", "comma-separated benchmark names to run (built-in binary: symmetric benchmarks only)")
	fs.Var(stringListFlag(&cfg.sweep.streamModes), "stream-mode", "comma-separated stream modes to sweep: dual,dedup; or baseline alone (requires -binary)")
	fs.Var(dimFlag{&cfg.sweep.dims}, "dim", "repeatable: declare a custom sweep dimension as `name=v1,v2`; every node gets -name=value")
	fs.IntVar(&cfg.sweep.reps, "reps", 1, "repetitions per parameter combination")
	fs.IntVar(&in.testN, "test", 0, "quick smoke test with N nodes (0 = full sweep)")
	fs.StringVar(&cfg.sweepLabel, "sweep", "run", "label prefix for output filenames and, when set explicitly, the run directory name")
}

// usageError is a command line error. The parser prints it with a hint to
// the command's help and exits with status 2.
type usageError struct {
	cmd string // the command whose help the hint names; "" for sweep help
	msg string
}

func (e usageError) Error() string { return e.msg }

func usageErrorf(cmd, format string, args ...any) error {
	return usageError{cmd: cmd, msg: fmt.Sprintf(format, args...)}
}

// errHelpShown reports that parseArgs printed the help that the arguments
// asked for.
var errHelpShown = errors.New("help shown")

// parseArgs parses the command line after the program name. It returns the
// config, and the hosts that -hosts names. For a help request it prints the
// help to w and returns errHelpShown.
func parseArgs(w io.Writer, args []string) (*config, []string, error) {
	if len(args) == 0 {
		return nil, nil, usageErrorf("", "missing command")
	}
	name := args[0]
	switch {
	case name == "help":
		return nil, nil, printHelp(w, args[1:])
	case isHelpFlag(name):
		return nil, nil, printHelp(w, nil)
	case strings.HasPrefix(name, "-"):
		return nil, nil, usageErrorf("", "flag %s before a command; sweep takes a command first, such as 'sweep run' or 'sweep collect'", name)
	}
	cmd, ok := lookupCommand(name)
	if !ok {
		return nil, nil, usageErrorf("", "unknown command %q", name)
	}
	args = args[1:]

	cfg, in := newConfig(), &inputs{}
	cfg.cmd = cmd.name
	if cmd.name == "export" {
		if len(args) == 0 || isHelpFlag(args[0]) {
			if len(args) > 0 {
				return nil, nil, printCommandHelp(w, cmd)
			}
			return nil, nil, usageErrorf(cmd.name, "missing export kind: csv or compact")
		}
		cfg.exportKind, args = args[0], args[1:]
		if cfg.exportKind != "csv" && cfg.exportKind != "compact" {
			return nil, nil, usageErrorf(cmd.name, "unknown export kind %q: want csv or compact", cfg.exportKind)
		}
	}
	fs := newFlagSet(cmd, cfg, in)
	fs.SetOutput(io.Discard)
	args = normalizeOptionalArgs(fs, args)
	switch err := fs.Parse(args); {
	case errors.Is(err, flag.ErrHelp):
		return nil, nil, printCommandHelp(w, cmd)
	case err != nil:
		return nil, nil, usageError{cmd: cmd.name, msg: err.Error()}
	}
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	hosts, err := resolveArgs(cfg, in, cmd, fs.Args(), explicit)
	if err != nil {
		return nil, nil, err
	}
	return cfg, hosts, nil
}

func isHelpFlag(arg string) bool {
	switch arg {
	case "-h", "-help", "--h", "--help":
		return true
	}
	return false
}

// resolveArgs checks the positional arguments and the flag combinations of
// cmd, and resolves the values that depend on them into cfg.
func resolveArgs(cfg *config, in *inputs, cmd command, args []string, explicit map[string]bool) ([]string, error) {
	// maxArgs is the most positional arguments that cmd takes; DIR commands
	// take exactly one.
	maxArgs, needArg := 0, false
	switch cmd.name {
	case "collect", "list":
		maxArgs = 1
	case "explain":
		maxArgs = 1
	case "plot", "verify", "export":
		maxArgs, needArg = 1, true
	}
	if len(args) > maxArgs {
		return nil, usageErrorf(cmd.name, "unexpected argument(s): %s; flags go before the arguments", strings.Join(args[maxArgs:], " "))
	}
	if needArg && len(args) == 0 {
		return nil, usageErrorf(cmd.name, "missing argument: %s", cmd.args)
	}
	var arg string
	if len(args) > 0 {
		arg = args[0]
	}

	if cfg.remoteDir == "" || !filepath.IsAbs(cfg.remoteDir) || filepath.Clean(cfg.remoteDir) == "/" {
		return nil, errors.New("-remote-dir must be an absolute path other than /")
	}

	switch cmd.name {
	case "run":
		if err := resolveRun(cfg, in, explicit); err != nil {
			return nil, err
		}
	case "check":
		if in.rawHosts == "" {
			return nil, hostsRequired()
		}
	case "collect":
		if in.now && cfg.wait {
			return nil, errors.New("-now and -wait cannot be combined")
		}
		ref := &cfg.collect
		if in.now {
			ref = &cfg.collectNow
		}
		*ref = cmp.Or(arg, latestRunSentinel)
		if arg != "" {
			host, workDir, err := splitRemoteRun(arg)
			if err != nil {
				return nil, err
			}
			cfg.driver, *ref = host, workDir
		}
	case "list":
		cfg.list = cmp.Or(arg, latestRunSentinel)
		cfg.driver = arg
	case "explain":
		if cfg.explainModel == "" {
			return nil, errors.New("-model is required (e.g. -model llama3.3)")
		}
		if key := providerKeyEnv(cfg.explainProvider); os.Getenv(key) == "" {
			return nil, fmt.Errorf("the %s environment variable must be set", key)
		}
		switch host, workDir, err := splitRemoteRun(arg); {
		case cfg.explainCheck:
			cfg.driver = arg
		case arg == "":
			cfg.explainWorkDir = latestRunSentinel
		case err == nil:
			cfg.driver, cfg.explainWorkDir = host, workDir
		default:
			// A missing directory would look like a run without failed runs.
			if info, statErr := os.Stat(arg); statErr != nil || !info.IsDir() {
				if strings.Contains(arg, ":") {
					return nil, err
				}
				return nil, fmt.Errorf("run directory %s: not a directory", arg)
			}
			cfg.explainDir = arg
		}
	case "plot":
		cfg.plotDir = arg
	case "verify":
		cfg.verifyDir = arg
		applyTestMode(cfg, in.testN, explicit["sweep"], explicit["benchmarks"])
		cfg.verifyHosts = in.testN
	case "export":
		if in.profiles && cfg.exportKind != "compact" {
			return nil, errors.New("-profiles applies only to export compact")
		}
		cfg.exportDir = arg
		cfg.collectProfiles = in.profiles
	}

	// A bare collect, list, or explain addresses the latest launch recorded in
	// .sweep-last.json.
	if cfg.collect == latestRunSentinel || cfg.collectNow == latestRunSentinel || cfg.list == latestRunSentinel || cfg.explainWorkDir == latestRunSentinel {
		state, err := readLastRunState(cfg.rootDir)
		if err != nil {
			return nil, err
		}
		if cfg.driver == "" {
			cfg.driver = state.Driver
		}
		if cfg.collect == latestRunSentinel {
			cfg.collect = state.RemoteWorkDir
		}
		if cfg.collectNow == latestRunSentinel {
			cfg.collectNow = state.RemoteWorkDir
		}
		if cfg.explainWorkDir == latestRunSentinel {
			cfg.explainWorkDir = state.RemoteWorkDir
		}
		cfg.outDir = state.LocalRunDir
		if cfg.sshConfig == "" {
			cfg.sshConfig = state.SSHConfig
		}
		if !explicit["transfer"] && state.TransferMode != "" {
			cfg.transferMode = state.TransferMode
		}
	}

	var hosts []string
	if in.rawHosts != "" {
		var err error
		hosts, err = iago.ParseHosts(in.rawHosts, cfg.sshConfig)
		if err != nil {
			return nil, fmt.Errorf("invalid -hosts: %w", err)
		}
		if len(hosts) == 0 {
			return nil, fmt.Errorf("-hosts %q matched no hosts", in.rawHosts)
		}
	}
	var err error
	cfg.driver, err = resolveDriverHost(cfg.driver, hosts)
	if err != nil {
		return nil, err
	}

	switch cmd.name {
	case "run":
		if cfg.outDir == "" {
			cfg.outDir = resolveOutputDir(cfg.rootDir, time.Now(), cfg.sweepLabel, explicit["sweep"] || in.testN > 0, "")
		}
		if err := prepareOutputDir(cfg.outDir); err != nil {
			return nil, fmt.Errorf("output directory: %w", err)
		}
	case "collect", "explain":
		workDir := cmp.Or(cfg.collect, cfg.collectNow, cfg.explainWorkDir)
		if workDir == "" {
			break // a local explain or explain -check
		}
		if cfg.outDir == "" {
			cfg.outDir = resolveOutputDir(cfg.rootDir, time.Now(), cfg.sweepLabel, false, workDir)
		}
		if err := os.MkdirAll(cfg.outDir, 0o755); err != nil {
			return nil, fmt.Errorf("output directory: %w", err)
		}
	case "list":
		if err := os.MkdirAll(cfg.rootDir, 0o755); err != nil {
			return nil, fmt.Errorf("output directory: %w", err)
		}
	}
	return hosts, nil
}

// resolveRun checks the run flags and applies -test.
func resolveRun(cfg *config, in *inputs, explicit map[string]bool) error {
	if in.rawHosts == "" {
		return hostsRequired()
	}
	if cfg.driver != "" && cfg.driven {
		return errors.New("-detach cannot be combined with -driven")
	}
	if cfg.pgo {
		cfg.collectProfiles = true
	}
	if err := validateStreamModes(cfg.sweep.streamModes, cfg.binaryPath); err != nil {
		return fmt.Errorf("-stream-mode: %w", err)
	}
	if err := validateDimensionArgs(cfg.sweep.dims, cfg.extraArgs); err != nil {
		return err
	}
	applyTestMode(cfg, in.testN, explicit["sweep"], explicit["benchmarks"])
	// A custom binary or build command may provide different benchmark names.
	// The built-in binary always runs each host in distributed symmetric mode.
	if cfg.binaryPath == "" && cfg.buildCmd == "" {
		if err := validateDistributedBenchmarks(cfg.sweep.benchmarks); err != nil {
			return fmt.Errorf("-benchmarks: %w", err)
		}
	}
	return nil
}

func hostsRequired() error {
	return errors.New("-hosts is required; use 'bb[1-30]' for range expansion or 'bb*' to match SSH config entries")
}

// parseCommandLine parses os.Args, and exits after a help request or a
// command line error.
func parseCommandLine() (*config, []string) {
	cfg, hosts, err := parseArgs(os.Stderr, os.Args[1:])
	if err == nil {
		return cfg, hosts
	}
	if errors.Is(err, errHelpShown) {
		os.Exit(0)
	}
	if ue, ok := errors.AsType[usageError](err); ok {
		fmt.Fprintf(os.Stderr, "sweep: %s\n", ue.msg)
		if ue.cmd != "" {
			fmt.Fprintf(os.Stderr, "run 'sweep %s -h' for help\n", ue.cmd)
		} else {
			fmt.Fprintln(os.Stderr, "run 'sweep help' for help")
		}
		os.Exit(2)
	}
	log.Fatal(err)
	return nil, nil
}
