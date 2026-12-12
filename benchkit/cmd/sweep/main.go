// Command sweep runs a distributed parameter sweep of the gorums benchmark
// across a cluster of machines reachable via SSH.
//
// Run sweep help for usage.
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/relab/gorums/benchkit"
	"github.com/relab/gorums/benchkit/benchmark"
	"github.com/relab/iago"
)

// config holds all runtime configuration. It is internal to the sweep tool.
type config struct {
	cmd        string // the subcommand: run, check, collect, ...
	binaryPath string
	buildCmd   string
	sshConfig  string
	rootDir    string // -outdir: root directory that holds per-run subdirectories
	outDir     string // actual run directory under rootDir
	port       int
	duration   time.Duration
	trim       time.Duration
	sweepLabel string
	verbose    bool
	strict     bool // check -strict: also fail on busy ports, lingering processes, and probes that could not run
	sweep      sweepConfig
	prog       remoteProgram

	// Pass-through flags forwarded verbatim to every benchmark node.
	interval    string // -interval; empty = binary default
	statsMode   string // -stats-mode; empty = binary default
	rateStep    int    // -rate-step; 0 = no ramp
	rateStepMax int    // -rate-step-max; 0 = no ramp
	extraArgs   string // -extra-args; appended verbatim

	collectProfiles bool // -collect-profiles: gather per-node CPU/heap profiles
	pgo             bool // -pgo: merge collected CPU profiles into default.pgo

	// plot: (re)generate the Typst report from a collected output directory.
	// The remaining fields filter that report.
	plotDir         string   // the plot DIR argument
	includeDegraded bool     // -include-degraded: keep degraded reps in the aggregates
	excludeRuns     []string // -exclude-run: run base names to drop
	excludeDims     []string // -exclude: DIM=VALUE tokens to drop (e.g. nodes=58)

	// export csv regenerates the human- and grep-friendly runs.csv/nodes.csv
	// pair from a collected directory's plotdata.binpb (see exportPlotCSV).
	// export compact rebuilds the reduced plot data, the event streams, and
	// the compact-transfer directory from a sweep work directory's raw result
	// files (see prepareCompactTransfer). This is the driver-side half of a
	// download: it runs where the raw files are, so a run whose compact transfer
	// predates a change to what gets exported can be rebuilt and re-downloaded
	// without shipping the raw archive across the WAN.
	exportKind string // csv or compact
	exportDir  string // the export DIR argument

	// verify: check a collected run directory against the smoke criteria of
	// [verifyRun] and exit non-zero on any failure. The expected runs come from
	// the run plan in the directory.
	verifyDir   string        // the verify DIR argument
	summaryPath string        // -summary: write the Markdown verdict here
	maxDrift    time.Duration // -max-drift: largest allowed absolute clock drift

	// The degradation bounds each node's measurement must respect, relative to
	// the run median (see [findDegradedNodes]); a non-positive value disables that
	// check.
	degradedBelow        float64 // -degraded-below: minimum throughput
	degradedAbove        float64 // -degraded-above: maximum throughput
	degradedLatencyBelow float64 // -degraded-latency-below: minimum median latency

	// netcheck probes every host link with a ping ring before the sweep and
	// aborts on heavy packet loss (see [checkNetworkHealth]).
	netcheck bool // -netcheck

	// fdLimit raises the soft open-file limit (ulimit -Sn) for each launched
	// benchmark node and, in driven mode, the driver-side sweep process. The
	// default lifts the common 1024 soft limit that a large mesh exhausts; 0
	// disables the change and uses the host default (see fdLimitStmt).
	fdLimit int // -fd-limit

	// Cluster-local driver: run the orchestration on a host inside the cluster
	// so per-run SSH and the binary upload stay on the LAN (see [runDriver]).
	driver      string        // driver host from -detach, a collect, list, or explain argument, or saved run state; empty = local
	collect     string        // collect: remote work dir of a finished driver run to collect
	collectNow  string        // collect -now: remote work dir to snapshot even while active
	wait        bool          // collect -wait: poll until the run has finished
	waitTimeout time.Duration // collect -wait-timeout: how long -wait polls before it gives up
	list        string        // list: host whose driver runs to list

	remoteDir    string // -remote-dir: remote storage root; each user gets sweep-$USER below it
	remoteDirs   map[string]string
	driven       bool   // -driven (internal): this process is the orchestrator on the driver
	readyMarker  string // -ready-marker (internal): path to touch once peers are dialed
	selfHost     string // -self-host (internal): alias of the host running a check, probed locally instead of via SSH
	transferMode string // -transfer: file transfer backend for driver uploads/downloads (rsync or sftp)

	// explain: diagnose the failed runs of a run directory with an LLM (see
	// [triageFailedRuns] and [llmProvider]).
	explainDir      string // the explain DIR argument
	explainWorkDir  string // the remote work dir of a detached run to explain on its driver
	explainCheck    bool   // explain -check: verify the LLM responds, then exit
	explainProvider string // explain -provider: local, openai, or claude
	explainModel    string // explain -model: model name passed to the provider
	explainMaxLog   int    // explain -max-log: head+tail byte cap on the node log
}

func main() {
	cfg, hosts := parseCommandLine()
	cfg.prog = newRemoteProgram(cfg.binaryPath)
	if err := runCommand(cfg, hosts); err != nil {
		log.Fatalf("%s: %v", cfg.cmd, err)
	}
}

// runCommand runs the subcommand that cfg names.
func runCommand(cfg *config, hosts []string) error {
	switch cfg.cmd {
	case "export":
		if cfg.exportKind == "csv" {
			if err := exportPlotCSV(cfg.exportDir); err != nil {
				return err
			}
			log.Printf("exported %s", filepath.Join(cfg.exportDir, plotDataDir))
			return nil
		}
		// export compact runs where the raw files are, the driver, so the
		// laptop can then download the rebuilt directory.
		summary, err := prepareCompactTransfer(cfg.exportDir, cfg.collectProfiles)
		if err != nil {
			return err
		}
		logCompactTransfer(cfg.exportDir, summary)
		return nil

	case "verify":
		ok, err := runVerify(cfg)
		if err != nil {
			return err
		}
		if !ok {
			os.Exit(1)
		}
		return nil

	case "plot":
		return generateReport(cfg.plotDir, reportOptionsFromConfig(cfg))

	case "check":
		// check exercises the same iago SSH path the sweep uses, so a clean
		// result means the sweep will connect. It connects to each host
		// independently, so unreachable hosts are reported rather than aborting
		// the whole check. With -detach it ships the check to the driver so
		// clock skew is measured against the driver's LAN-local clock (the
		// vantage the benchmark's own ClockSync uses) instead of the laptop's,
		// whose WAN round-trip otherwise dominates the skew estimate and its
		// uncertainty.
		if cfg.driver != "" {
			return runDriverCheck(cfg, hosts)
		}
		return checkHosts(hosts, cfg.sshConfig, cfg.port, cfg.prog, cfg.selfHost, cfg.remoteDir, cfg.strict)

	case "explain":
		switch {
		case cfg.explainDir != "":
			return triageFailedRuns(cfg, cfg.explainDir)
		case !cfg.explainCheck:
			return runDriverExplain(cfg)
		}
		// With a host, the check runs on that host, which may be the only side
		// of a firewall that can reach the provider.
		if cfg.driver != "" {
			return runDriverExplainCheck(cfg)
		}
		return runExplainCheck(cfg)

	case "collect":
		return runDriverCollect(cfg)

	case "list":
		return runDriverList(cfg)

	case "run":
		// Launch the orchestration on a cluster-local driver host: build, ship,
		// start sweep there with -driven, confirm readiness, and exit. The
		// launcher talks only to the driver; the driven sweep does all the peer
		// SSH itself.
		if cfg.driver != "" {
			return runDriver(cfg, hosts)
		}
		runSweep(cfg, hosts)
		return nil
	}
	return fmt.Errorf("unknown command %q", cfg.cmd)
}

// runSweep runs every run of the sweep on hosts and writes the results below
// cfg.outDir.
func runSweep(cfg *config, hosts []string) {
	if err := os.MkdirAll(cfg.outDir, 0o755); err != nil {
		log.Fatalf("creating output directory: %v", err)
	}

	// Mirror orchestration log output to <outdir>/sweep.log so a failed sweep
	// can be diagnosed after the fact; the console alone is gone once the
	// terminal scrolls or closes. Per-node benchmark output does not go here:
	// each run streams it to <outdir>/logs/<base>.log instead (see newRunLogger),
	// keeping sweep.log a readable high-level narrative.
	sweepLogPath := filepath.Join(cfg.outDir, "sweep.log")
	logFile, err := os.Create(sweepLogPath)
	if err != nil {
		log.Fatalf("creating sweep log: %v", err)
	}
	defer logFile.Close()
	log.SetOutput(io.MultiWriter(os.Stderr, logFile))

	if err := writeRunPlan(cfg.outDir, newRunPlan(cfg.sweepLabel, cfg.sweep, len(hosts))); err != nil {
		log.Fatalf("writing run plan: %v", err)
	}

	// The replay script and stale-binary check are laptop-only: on the driver
	// os.Args is the driven command (not the user's) and there is no repo HEAD.
	// The launcher writes the replay script locally.
	if !cfg.driven {
		replayScriptPath, err := writeReplayScript(cfg.outDir, os.Args)
		if err != nil {
			log.Fatalf("creating replay script: %v", err)
		}
		log.Printf("replay script: %s", replayScriptPath)

		// Catch a sweep binary built before the latest commits: it silently runs
		// outdated code, so warn before doing any work.
		if isBenchkitModuleRoot(".") {
			warnIfStaleBinary(gitHeadSHA())
		}
	}

	logSweepEstimate(cfg.sweep, cfg.duration)

	// Build the benchmark binary if a pre-built path was not provided.
	// Precedence: -binary (prebuilt) > -build > the built-in gorums default.
	if cfg.binaryPath == "" {
		dir, err := os.MkdirTemp("", "sweep-build-")
		if err != nil {
			log.Fatalf("build dir: %v", err)
		}
		defer os.RemoveAll(dir)
		cfg.binaryPath = filepath.Join(dir, defaultBinaryName)
		if err := buildBenchmark(cfg.binaryPath, cfg.buildCmd); err != nil {
			log.Fatalf("build: %v", err)
		}
	}
	binAbs, err := filepath.Abs(cfg.binaryPath)
	if err != nil {
		log.Fatalf("binary path: %v", err)
	}
	build := readBinaryBuild(binAbs)

	// Limit connections to the physical hosts actually needed for this sweep.
	maxPhysical := 0
	for spec := range cfg.sweep.runSpecs() {
		maxPhysical = max(maxPhysical, min(spec.Nodes, len(hosts)))
	}
	if maxPhysical < len(hosts) {
		hosts = hosts[:maxPhysical]
	}

	log.Printf("connecting to %d host(s)...", len(hosts))
	sshConfigPath, err := resolveSSHConfigPath(cfg.sshConfig)
	if err != nil {
		log.Fatalf("SSH config path: %v", err)
	}
	sshConfig, err := iago.ParseSSHConfig(sshConfigPath)
	if err != nil {
		log.Fatalf("SSH config: %v", err)
	}
	group, err := iago.NewSSHGroup(hosts, cfg.sshConfig)
	if err != nil {
		log.Fatalf("SSH group: %v", err)
	}
	defer group.Close()

	// The peer dial above is the only time the driven sweep needs the laptop's
	// forwarded SSH agent (all later per-run work reuses these connections). A
	// -detach launcher watches for this marker to learn the dial succeeded, so
	// it can keep the laptop connected exactly until the forwarded agent is no
	// longer needed and then report that it is safe to disconnect.
	if cfg.readyMarker != "" {
		if err := os.WriteFile(cfg.readyMarker, []byte("dialed\n"), 0o644); err != nil {
			log.Printf("warning: could not write ready marker %s: %v", cfg.readyMarker, err)
		}
	}

	allHosts, err := resolvePeerHosts(group.Hosts, sshConfig.ConnectAddr)
	if err != nil {
		log.Fatalf("resolve peer hosts: %v", err)
	}
	log.Printf("resolved peer addresses: %s", peerHostSummary(allHosts))
	cfg.remoteDirs = make(map[string]string, len(group.Hosts))
	for _, host := range group.Hosts {
		namespace, err := ensureRemoteNamespace(context.Background(), host, cfg.remoteDir)
		if err != nil {
			log.Fatalf("remote storage: %v", err)
		}
		cfg.remoteDirs[host.Name()] = namespace
	}

	// A lossy link would not fail any run — TCP retransmits through it — but
	// it silently destroys the measurements, so probe every link before
	// spending minutes on the sweep.
	if cfg.netcheck {
		log.Println("checking link health (ping ring)...")
		if err := checkNetworkHealth(group, allHosts); err != nil {
			log.Fatalf("%v", err)
		}
	}

	// Kill any lingering processes and deploy a fresh binary.
	log.Println("killing lingering processes...")
	if err := killLingering(group, cfg.prog); err != nil {
		log.Printf("warning: kill: %v", err)
	}
	if err := upload(group, binAbs, cfg); err != nil {
		log.Fatalf("upload: %v", err)
	}
	log.Println("deployment complete")

	// Execute the sweep.
	total := countRuns(cfg.sweep)
	log.Printf("starting sweep: %d run(s), output → %s", total, displayPath(cfg.outDir))
	// The static estimate was printed before build and SSH setup. Progress below
	// recomputes the same lower/upper bounds from the remaining run count only.
	runNum := 0
	// remoteFiles tracks the result files this sweep creates per host so cleanup
	// removes only what it produced, not every result file on the cluster.
	remoteFiles := make(map[string][]string)
	// collectExts are the per-node artifacts downloaded after each run; profile
	// artifacts join the result file when -collect-profiles is set.
	collectExts := []string{resultExt}
	if cfg.collectProfiles {
		collectExts = append(collectExts, cpuProfExt, memProfExt)
	}
	var failedManifests, degradedManifests []string
	skippedRuns := 0
	finalizeRun := func(base string, nodes []nodeAssignment, o runOutcome) {
		if err := updateManifestOutcome(cfg.outDir, base, o); err != nil {
			log.Printf("  warning: manifest outcome: %v", err)
		}
		switch o.status {
		case runStatusFailed:
			failedManifests = append(failedManifests, manifestPath(cfg.outDir, base))
		case runStatusDegraded:
			degradedManifests = append(degradedManifests, manifestPath(cfg.outDir, base))
		case runStatusSkipped:
			skippedRuns++
		}
		// Post-incident health probe: the implicated host(s) are re-probed
		// immediately, while the evidence (load, retransmit counters) is
		// still fresh; see [runHealthProbe].
		if hosts := healthProbeHosts(o, base, nodes); len(hosts) > 0 {
			if path := runHealthProbe(group, allHosts, cfg.prog, cfg.port, hosts, cfg.outDir, base, cfg.remoteDir); path != "" {
				log.Printf("  health probe (%s): %s", strings.Join(hosts, ","), path)
			}
		}
	}
	for spec := range cfg.sweep.runSpecs() {
		runNum++
		base := runBase(cfg.sweepLabel, spec)
		nodes := buildNodeAssignments(allHosts, spec.Nodes, cfg.port)
		peers := buildPeerList(nodes)
		writeManifest(cfg.outDir, base, spec, nodes, cfg, build, binAbs)
		for _, n := range nodes {
			for _, ext := range collectExts {
				remoteFiles[n.host] = append(remoteFiles[n.host], filepath.Join(cfg.remoteDirs[n.host], resultFilename(base, n, ext)))
			}
		}

		numHosts := min(spec.Nodes, len(allHosts))
		sub := group
		sub.Hosts = group.Hosts[:numHosts]

		// Progress goes through log so each run is timestamped (stalls are then
		// visible in the log) and recorded in sweep.log.
		log.Printf("[%d/%d] %-8s  N=%-4d  workers=%-4d  payload=%-6d  rate=%-8d  stream=%-5s  bench=%s%s",
			runNum, total, cfg.sweepLabel,
			spec.Nodes, spec.Workers, spec.Payload, spec.Rate, spec.StreamMode, spec.Benchmark,
			customSummary(spec.Custom))
		// Refresh the completion range using only the static per-run bounds.
		if runNum > 1 {
			log.Print(sweepProgressLine(time.Now(), cfg.duration, runNum-1, total))
		}

		if err := killLingering(sub, cfg.prog); err != nil {
			log.Printf("  warning: kill: %v", err)
		}
		// A node that cannot bind its port stalls the whole run for the full
		// readiness deadline; skip the run immediately instead.
		if err := checkPortsFree(sub, nodes); err != nil {
			log.Printf("  error: %v — skipping run", err)
			collectFailureDiag(sub, nodes, cfg.prog, cfg.outDir, base)
			collected, missing := countResultFiles(cfg.outDir, base, nodes)
			finalizeRun(base, nodes, runOutcome{
				status: runStatusFailed, err: err, failurePhase: failurePhaseSetup,
				collectedFiles: collected, missingFiles: missing,
			})
			continue
		}
		// TCP counters are snapshotted around the run so the manifest records
		// each host's retransmission/timeout deltas — the evidence that points
		// at a lossy link when a run comes out degraded (see [captureTCPStats]).
		tcpBefore := captureTCPStats(sub)
		if err := launchAndWait(sub, nodes, peers, spec, base, cfg); err != nil {
			// A binary that rejects the combination exits with ExitSkip on every
			// node before dialing its peers, so sweep records the run as skipped
			// and goes on to the next run.
			if allNodesSkipped(err, len(nodes)) {
				log.Printf("  skipped: every node exited with status %d (the binary rejected this combination)", benchkit.ExitSkip)
				finalizeRun(base, nodes, runOutcome{status: runStatusSkipped})
				continue
			}
			log.Printf("  error: %v", err)
			// Snapshot host and socket state before collecting results: the
			// SSH round-trips for collection take seconds, during which
			// TIME_WAIT sockets and lingering processes decay.
			collectFailureDiag(sub, nodes, cfg.prog, cfg.outDir, base)
			tcpStats := diffTCPStats(tcpBefore, captureTCPStats(sub))
			if collectErr := collectRunArtifacts(sub, base, nodes, cfg, collectExts); collectErr != nil {
				log.Printf("  warning: partial result collection: %v", collectErr)
			}
			// Zero result files means the run never reached measurement (a
			// launch or awaitReady failure); a partial set means nodes ran but
			// some failed mid-benchmark.
			collected, missing := countResultFiles(cfg.outDir, base, nodes)
			phase := failurePhaseSetup
			if collected > 0 {
				phase = failurePhaseMeasurement
			}
			finalizeRun(base, nodes, runOutcome{
				status: runStatusFailed, err: err, failurePhase: phase,
				collectedFiles: collected, missingFiles: missing, tcpStats: tcpStats,
			})
			continue
		}
		tcpStats := diffTCPStats(tcpBefore, captureTCPStats(sub))
		if err := collectRunArtifacts(sub, base, nodes, cfg, collectExts); err != nil {
			log.Printf("  error collecting results: %v", err)
			collected, missing := countResultFiles(cfg.outDir, base, nodes)
			finalizeRun(base, nodes, runOutcome{
				status: runStatusFailed, err: err, failurePhase: failurePhaseCollection,
				collectedFiles: collected, missingFiles: missing, tcpStats: tcpStats,
			})
			continue
		}
		collected, missing := countResultFiles(cfg.outDir, base, nodes)
		outcome := runOutcome{
			status: runStatusSucceeded, collectedFiles: collected, missingFiles: missing,
			tcpStats: tcpStats,
		}
		// A run whose nodes all completed can still be worthless when one node's
		// measurement does not belong with its peers' — it ran far slower (a
		// lossy network link), reported far more work than a symmetric benchmark
		// allows, or "completed" calls faster than the network permits. Flag it
		// so the contaminated aggregate is not silently mixed into the results.
		measurements := collectNodeMeasurements(cfg.outDir, base, nodes, cfg.trim)
		if deg := findDegradedNodes(measurements, cfg.degradedBounds()); len(deg) > 0 {
			outcome.status = runStatusDegraded
			outcome.degraded = deg
			for _, d := range deg {
				log.Printf("  warning: degraded node %v%s", d, degradedTCPSummary(d.Host, tcpStats))
			}
		}
		finalizeRun(base, nodes, outcome)
	}

	// Remove the binary and result files from remote hosts.
	log.Println("cleaning up remote hosts...")
	if err := cleanup(group, cfg, remoteFiles); err != nil {
		log.Printf("warning: cleanup: %v", err)
	}

	if cfg.pgo {
		if err := mergeCPUProfiles(cfg.outDir); err != nil {
			log.Printf("warning: pgo merge: %v", err)
		} else {
			log.Printf("PGO profile written to %s", displayPath(filepath.Join(cfg.outDir, "default.pgo")))
		}
	}

	if cfg.driven {
		summary, err := prepareCompactTransfer(cfg.outDir, cfg.collectProfiles)
		if err != nil {
			log.Fatalf("compact plot data: %v", err)
		}
		logCompactTransfer(cfg.outDir, summary)
	}

	log.Printf("sweep complete — results in %s", displayPath(cfg.outDir))
	log.Printf("sweep log: %s", displayPath(sweepLogPath))
	log.Printf("per-run node logs: %s", displayPath(filepath.Join(cfg.outDir, logSubdir)))
	log.Printf("run manifests: %s", displayPath(filepath.Join(cfg.outDir, "*"+manifestSuffix)))
	if len(failedManifests) > 0 {
		log.Printf("failed run manifests:")
		for _, path := range failedManifests {
			printFailedRunArtifacts(cfg.outDir, path)
		}
		if !cfg.driven {
			logExplainHint(cfg.outDir)
		}
	}
	if skippedRuns > 0 {
		log.Printf("skipped runs: %d (the binary rejected the combination; see each manifest's status)", skippedRuns)
	}
	if len(degradedManifests) > 0 {
		log.Printf("degraded run manifests (a node's measurement did not belong with its peers'; see each manifest's degraded_nodes reason):")
		for _, path := range degradedManifests {
			printFailedRunArtifacts(cfg.outDir, path)
		}
	}
	// A driven sweep leaves report generation to the laptop that collects it;
	// a local sweep has its results in place, so build the report now.
	if !cfg.driven {
		autoReport(cfg)
	}
	if cfg.driven {
		if err := copyIfExists(sweepLogPath, filepath.Join(cfg.outDir, compactTransferDir, "sweep.log")); err != nil {
			log.Printf("warning: refresh compact sweep log: %v", err)
		}
	}
}

func collectRunArtifacts(g iago.Group, base string, nodes []nodeAssignment, cfg *config, collectExts []string) error {
	err := collectResults(g, base, nodes, cfg, collectExts)
	// Bridge collected binary files to protojson for local sweeps. Driven sweeps
	// keep the remote output compact by reducing successful runs to plot CSVs;
	// if the raw archive is collected later, [convertDirBinaryResults]
	// regenerates protojson on the laptop from the downloaded binpb files.
	if !cfg.driven {
		convertBinaryResults(cfg.outDir, base, nodes)
	}
	printRunSummary(cfg.outDir, base, nodes, cfg.trim)
	return err
}

// applyTestMode applies the -test N quick smoke workload to cfg: N nodes, one
// worker, empty payloads, and 5s runs. It keeps explicit -benchmarks, and keeps
// an explicit -sweep label; otherwise the label becomes "test". It returns
// whether the label now names the run directory, which a smoke run always
// does. A testN of 0 leaves cfg unchanged and returns sweepExplicit.
func applyTestMode(cfg *config, testN int, sweepExplicit, benchmarksExplicit bool) bool {
	if testN <= 0 {
		return sweepExplicit
	}
	cfg.sweep.numNodes = []int{testN}
	cfg.sweep.workers = []int{1}
	cfg.sweep.payloads = []int{0}
	if !benchmarksExplicit {
		cfg.sweep.benchmarks = []string{"SymmetricQuorumCall"}
	}
	cfg.duration = 5 * time.Second
	if !sweepExplicit {
		cfg.sweepLabel = "test"
	}
	return true
}

// customSummary renders custom dimension values for a progress line, as
// "  name=value" per dimension, or "" when there are none.
func customSummary(customDims benchkit.CustomDimensions) string {
	var b strings.Builder
	for name, value := range customDims.All() {
		fmt.Fprintf(&b, "  %s=%s", name, value)
	}
	return b.String()
}

func countRuns(sc sweepConfig) int {
	streamModes := sc.streamModes
	if len(streamModes) == 0 {
		streamModes = []string{"dual"}
	}
	runs := max(sc.reps, 1) * len(sc.numNodes) * len(sc.workers) * len(sc.payloads) *
		len(sc.rates) * len(queueValues(sc.sendQueues)) * len(queueValues(sc.recvQueues)) *
		len(sc.benchmarks) * len(streamModes)
	for _, dim := range sc.dims {
		runs *= len(dim.values)
	}
	return runs
}

// validateDistributedBenchmarks rejects built-in benchmarks that cannot run
// on a distributed symmetric target before any host is launched.
func validateDistributedBenchmarks(names []string) error {
	known := make(map[string]bool)
	for _, desc := range benchmark.Descriptions() {
		known[desc.Name] = false
	}
	for _, desc := range benchmark.DistributedDescriptions() {
		known[desc.Name] = true
	}
	for _, name := range names {
		available, exists := known[name]
		if !exists {
			return fmt.Errorf("unknown benchmark %q (see benchmark -list)", name)
		}
		if !available {
			return fmt.Errorf("%s requires coordinator mode; use a symmetric benchmark with -hosts", name)
		}
	}
	return nil
}

// validateStreamModes checks the swept stream modes. The baseline mode runs a
// prebuilt binary from before stream modes existed, so it requires -binary and
// cannot be mixed with dual or dedup in the same invocation, since one sweep
// deploys exactly one benchmark binary.
func validateStreamModes(modes []string, binaryPath string) error {
	if len(modes) == 0 {
		return nil
	}
	for _, mode := range modes {
		switch mode {
		case "dual", "dedup", "baseline":
		default:
			return fmt.Errorf("invalid %q (want: dual, dedup, or baseline)", mode)
		}
	}
	if slices.Contains(modes, "baseline") {
		if len(modes) != 1 {
			return fmt.Errorf("baseline cannot be mixed with other modes; run it as a separate sweep")
		}
		if binaryPath == "" {
			return fmt.Errorf("baseline requires -binary with a prebuilt benchmark binary")
		}
	}
	return nil
}
