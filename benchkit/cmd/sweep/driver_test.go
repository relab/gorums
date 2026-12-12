package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/exp/collection/set"
)

func TestRsyncLogWriterPreservesProgress(t *testing.T) {
	var out bytes.Buffer
	w := &rsyncLogWriter{out: &out, lineStart: true}
	for _, part := range []string{"sending incre", "mental file list\n  10% 1MB/s\r", "  20% 2MB/s\n"} {
		if _, err := w.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	got := out.String()
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} \[rsync\] `).MatchString(got) {
		t.Errorf("rsync output lacks a time.DateTime prefix: %q", got)
	}
	for _, want := range []string{"[rsync] sending incremental file list\n", "[rsync]   10% 1MB/s\r", "[rsync]   20% 2MB/s\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q does not contain %q", got, want)
		}
	}
}

func TestResolveDriver(t *testing.T) {
	tests := []struct {
		name       string
		driver     string
		hosts      []string
		wantDriver string
		wantBench  []string
		wantErr    bool
	}{
		{name: "off", driver: "", hosts: []string{"bb1", "bb2"}, wantDriver: "", wantBench: []string{"bb1", "bb2"}},
		{name: "first", driver: "first", hosts: []string{"bb1", "bb2", "bb3"}, wantDriver: "bb1", wantBench: []string{"bb2", "bb3"}},
		{name: "explicit in hosts", driver: "bb2", hosts: []string{"bb1", "bb2", "bb3"}, wantDriver: "bb2", wantBench: []string{"bb1", "bb3"}},
		{name: "explicit outside hosts", driver: "driver", hosts: []string{"bb1", "bb2"}, wantDriver: "driver", wantBench: []string{"bb1", "bb2"}},
		{name: "first with no hosts", driver: "first", hosts: nil, wantErr: true},
		{name: "drains pool", driver: "bb1", hosts: []string{"bb1"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver, bench, err := resolveDriver(tt.driver, tt.hosts)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if driver != tt.wantDriver {
				t.Errorf("driver = %q, want %q", driver, tt.wantDriver)
			}
			if !slices.Equal(bench, tt.wantBench) {
				t.Errorf("bench = %v, want %v", bench, tt.wantBench)
			}
		})
	}
}

// TestResolveDriverHost verifies that the host-only resolver selects hosts[0]
// for "first", returns an explicit alias unchanged (even outside hosts), and
// rejects "first" with no hosts. Unlike resolveDriver it never drains a pool,
// since the explain check needs only the driver host.
func TestResolveDriverHost(t *testing.T) {
	tests := []struct {
		name    string
		driver  string
		hosts   []string
		want    string
		wantErr bool
	}{
		{name: "first", driver: "first", hosts: []string{"bb1", "bb2"}, want: "bb1"},
		{name: "explicit", driver: "bb2", hosts: []string{"bb1", "bb2"}, want: "bb2"},
		{name: "explicit single host", driver: "bb1", hosts: []string{"bb1"}, want: "bb1"},
		{name: "outside hosts", driver: "driver", hosts: []string{"bb1"}, want: "driver"},
		{name: "first with no hosts", driver: "first", hosts: nil, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveDriverHost(tt.driver, tt.hosts)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("driver = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestExplainCheckScript verifies the remote check script exports the forwarded
// key and invokes explain -check with the provider and model, so the key reaches
// the binary without appearing in its argv.
func TestExplainCheckScript(t *testing.T) {
	script := explainCheckScript("/tmp/sweep-explain-check-x", "OLLAMA_API_KEY='secret'", "local", "llama3.3")
	for _, want := range []string{
		"export OLLAMA_API_KEY='secret'",
		"cd '/tmp/sweep-explain-check-x'",
		"./sweep explain -check",
		"-provider 'local'",
		"-model 'llama3.3'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "secret ./sweep") {
		t.Error("key must not be passed on the command line")
	}
	// bash -s reads its script from stdin, which iago closes only after the
	// command returns; without an explicit exit, a successful check blocks
	// waiting for stdin EOF. The trailing exit must be present.
	if !strings.Contains(script, "\nexit 0") {
		t.Errorf("script must end with an explicit exit to avoid a stdin-EOF hang:\n%s", script)
	}
}

func TestDriverCheckScript(t *testing.T) {
	script := driverCheckScript("/tmp/sweep-driver-check-x", "bb1,bb2,bb3", 9000, "", "bb1", "/local", false)
	for _, want := range []string{
		"cd '/tmp/sweep-driver-check-x'",
		"./sweep check",
		"-hosts 'bb1,bb2,bb3'",
		"-config '/tmp/sweep-driver-check-x'/ssh.config",
		"-port 9000",
		// The driver forwards its own alias so the check probes it locally
		// instead of SSHing to itself (which fails the loopback handshake).
		"-self-host 'bb1'",
		"-remote-dir '/local'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}
	// With no -binary, the driver-side default matches the deployed benchmark;
	// the flag must be omitted rather than passed empty.
	if strings.Contains(script, "-binary") {
		t.Errorf("script must omit -binary when none is set:\n%s", script)
	}
	if strings.Contains(script, "-strict") {
		t.Errorf("script must omit -strict when not set:\n%s", script)
	}
	// bash -s reads its script from stdin, which iago closes only after the
	// command returns; without an explicit exit, a successful check blocks
	// waiting for stdin EOF. The trailing exit must be present.
	if !strings.Contains(script, "\nexit 0") {
		t.Errorf("script must end with an explicit exit to avoid a stdin-EOF hang:\n%s", script)
	}
}

func TestDriverCheckScriptBinary(t *testing.T) {
	script := driverCheckScript("/tmp/wd", "bb1", 9000, "./cmd/otherproto/bench", "bb1", "/tmp", false)
	if !strings.Contains(script, "-binary './cmd/otherproto/bench'") {
		t.Errorf("script must forward -binary when set:\n%s", script)
	}
}

// TestDriverCheckScriptStrict checks that a driver-routed check -strict runs
// the strict check on the driver, so busy hosts fail the launcher too.
func TestDriverCheckScriptStrict(t *testing.T) {
	script := driverCheckScript("/tmp/wd", "bb1", 9000, "", "bb1", "/tmp", true)
	if !strings.Contains(script, " -strict") {
		t.Errorf("script must forward -strict when set:\n%s", script)
	}
}

// TestDriverExplainScript checks that the driver-side explain exports the
// forwarded key and triages the run directory with the cached binary, and
// keeps the key out of the argv.
func TestDriverExplainScript(t *testing.T) {
	cfg := &config{explainProvider: "local", explainModel: "llama3.3", explainMaxLog: 4096}
	script := driverExplainScript("/tmp/sweep-me/cache", "/tmp/sweep-me/wd", "/tmp/sweep-me/wd/out/e1", "OLLAMA_API_KEY='secret'", cfg)
	for _, want := range []string{
		"export OLLAMA_API_KEY='secret'\n",
		"'/tmp/sweep-me/cache'/sweep explain -provider 'local' -model 'llama3.3' -max-log 4096 '/tmp/sweep-me/wd/out/e1' || status=$?",
		`exit "$status"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}
	if strings.Count(script, "secret") != 1 {
		t.Errorf("key must appear only in the export:\n%s", script)
	}
}

// TestDriverExplainScriptRuns runs the driver-side explain script with bash,
// a stand-in sweep binary, and a stand-in cp. The manifests reach the explained
// directory and the compact transfer even when explain fails; an empty run
// copies nothing; and a failed copy fails the script.
func TestDriverExplainScriptRuns(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	tests := []struct {
		name       string
		explainOK  bool
		manifests  bool
		cpFails    bool
		wantStatus int
		wantCopies bool
	}{
		{name: "Diagnosed", explainOK: true, manifests: true, wantCopies: true},
		{name: "ExplainFails", manifests: true, wantStatus: 1, wantCopies: true},
		{name: "NoManifests", explainOK: true},
		{name: "CopyFails", explainOK: true, manifests: true, cpFails: true, wantStatus: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			cache, wd, bin := filepath.Join(root, "cache"), filepath.Join(root, "wd"), filepath.Join(root, "bin")
			runDir := filepath.Join(wd, "out", "e1")
			for _, dir := range []string{cache, bin, filepath.Join(runDir, compactTransferDir)} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			sweepStatus := map[bool]string{true: "0", false: "1"}[tt.explainOK]
			writeScript(t, filepath.Join(cache, "sweep"), "exit "+sweepStatus)
			if tt.cpFails {
				writeScript(t, filepath.Join(bin, "cp"), "exit 1")
			}
			if tt.manifests {
				if err := os.WriteFile(manifestPath(runDir, "e1_r1"), []byte("{}"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &config{explainProvider: "local", explainModel: "m", explainMaxLog: 1}
			cmd := exec.Command(bash, "-s")
			cmd.Stdin = strings.NewReader(driverExplainScript(cache, wd, runDir, "KEY=x", cfg))
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if got := cmd.ProcessState.ExitCode(); got != tt.wantStatus {
				t.Fatalf("exit status = %d (%v), want %d\n%s", got, err, tt.wantStatus, out)
			}
			for _, dir := range []string{filepath.Join(wd, explainedDir), filepath.Join(runDir, compactTransferDir)} {
				_, statErr := os.Stat(manifestPath(dir, "e1_r1"))
				if copied := statErr == nil; copied != tt.wantCopies {
					t.Errorf("manifest in %s = %v, want %v", dir, copied, tt.wantCopies)
				}
			}
		})
	}
}

// writeScript writes an executable shell script with the given body.
func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestCheckLocalRunDir checks that a driver-side explain writes into a local
// run directory only when it holds the files of the same run, or no manifests.
func TestCheckLocalRunDir(t *testing.T) {
	const ref = "head:/tmp/sweep-me/sweep-driver-test-20261213_100000"
	tests := []struct {
		name      string
		recorded  string // "" = no driver-run file
		manifests bool
		wantErr   string
	}{
		{name: "SameRun", recorded: ref, manifests: true},
		{name: "Empty"},
		{name: "OtherRun", recorded: "head:/tmp/sweep-me/sweep-driver-test-20261213_120000", manifests: true, wantErr: "holds the files of run"},
		{name: "UnknownManifests", manifests: true, wantErr: "holds the manifests of another run"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.recorded != "" {
				if err := writeDriverRunFile(dir, tt.recorded); err != nil {
					t.Fatal(err)
				}
			}
			if tt.manifests {
				if err := os.WriteFile(manifestPath(dir, "test_r1"), []byte("{}"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			err := checkLocalRunDir(dir, ref)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("checkLocalRunDir = %v, want nil", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("checkLocalRunDir = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestRemoteSweepCommand(t *testing.T) {
	cfg := &config{
		port:          9000,
		duration:      10 * time.Second,
		trim:          time.Second,
		sweepLabel:    "e1",
		verbose:       true,
		interval:      "250ms",
		statsMode:     "hdr",
		rateStep:      1000,
		rateStepMax:   8000,
		extraArgs:     "-fault-kill-after=5s",
		pgo:           true,
		degradedBelow: 0.5,
		netcheck:      true,
		sweep: sweepConfig{
			numNodes:    []int{3, 5, 9},
			workers:     []int{1, 4},
			payloads:    []int{0},
			rates:       []int{0},
			benchmarks:  []string{"SymmetricQuorumCall", "QuorumCall"},
			streamModes: []string{"dual", "dedup"},
			reps:        3,
		},
	}
	cmd := remoteSweepCommand(cfg, "/tmp/sweep-driver-e1-x", "/tmp/sweep-driver-cache", "bb2,bb3")

	mustContain := []string{
		// The sweep executable, -binary, and -config come from binDir (the
		// driver's persistent binary cache), decoupled from wd (the run's own,
		// timestamped work directory used only for -outdir and the ready marker).
		"/tmp/sweep-driver-cache/sweep' run '-driven'",
		"'-hosts=bb2,bb3'",
		"'-binary=/tmp/sweep-driver-cache/benchmark'",
		"'-config=/tmp/sweep-driver-cache/ssh.config'",
		"'-outdir=/tmp/sweep-driver-e1-x/out'",
		// The ready marker is per-run state, so it lives under wd, not binDir.
		"'-ready-marker=/tmp/sweep-driver-e1-x/" + readyMarkerName + "'",
		"'-port=9000'",
		"'-duration=10s'",
		"'-trim=1s'",
		"'-sweep=e1'",
		"'-n=3,5,9'",
		"'-workers=1,4'",
		"'-payload=0'",
		"'-rate=0'",
		"'-benchmarks=SymmetricQuorumCall,QuorumCall'",
		"'-stream-mode=dual,dedup'",
		"'-reps=3'",
		"'-verbose'",
		"'-interval=250ms'",
		"'-stats-mode=hdr'",
		"'-rate-step=1000'",
		"'-rate-step-max=8000'",
		"'-extra-args=-fault-kill-after=5s'",
		"'-pgo'",
		"'-degraded-below=0.5'",
		"'-netcheck=true'",
	}
	for _, want := range mustContain {
		if !strings.Contains(cmd, want) {
			t.Errorf("command missing %q\ngot: %s", want, cmd)
		}
	}
	// -detach/-test/-build must never reach the driven sweep.
	for _, bad := range []string{"-detach", "-collect", "-test", "-build", "-collect-profiles"} {
		if strings.Contains(cmd, bad) {
			t.Errorf("command should not contain %q\ngot: %s", bad, cmd)
		}
	}
}

func TestRemoteSweepCommandProfilesWithoutPGO(t *testing.T) {
	cfg := &config{
		port: 9000, duration: time.Second, sweepLabel: "p", collectProfiles: true,
		sweep: sweepConfig{numNodes: []int{3}, workers: []int{1}, payloads: []int{0}, rates: []int{0}, benchmarks: []string{"QuorumCall"}, reps: 1},
	}
	cmd := remoteSweepCommand(cfg, "/tmp/wd", "/tmp/wd", "bb1")
	if !strings.Contains(cmd, "'-collect-profiles'") {
		t.Errorf("expected -collect-profiles\ngot: %s", cmd)
	}
	if strings.Contains(cmd, "'-pgo'") {
		t.Errorf("did not expect -pgo\ngot: %s", cmd)
	}
}

func TestRemoteSweepCommandOmitsDefaultStreamMode(t *testing.T) {
	cfg := &config{
		port: 9000, duration: time.Second, sweepLabel: "p",
		sweep: sweepConfig{
			numNodes: []int{3}, workers: []int{1}, payloads: []int{0},
			rates: []int{0}, benchmarks: []string{"QuorumCall"}, streamModes: []string{"dual"}, reps: 1,
		},
	}
	cmd := remoteSweepCommand(cfg, "/tmp/wd", "/tmp/wd", "bb1")
	if strings.Contains(cmd, "-stream-mode") {
		t.Errorf("default-only stream mode should be omitted\ngot: %s", cmd)
	}
}

func TestDriverLLMEnv(t *testing.T) {
	t.Run("key present", func(t *testing.T) {
		t.Setenv(envLocalKey, "3secret3")
		got := driverLLMEnv(&config{explainProvider: providerLocal})
		if got != envLocalKey+"='3secret3'" {
			t.Errorf("driverLLMEnv = %q, want %s='3secret3'", got, envLocalKey)
		}
	})
	t.Run("key missing", func(t *testing.T) {
		t.Setenv(envLocalKey, "")
		if got := driverLLMEnv(&config{explainProvider: providerLocal}); got != "" {
			t.Errorf("driverLLMEnv = %q, want empty when key unset", got)
		}
	})
}

func TestRsyncArgs(t *testing.T) {
	tests := []struct {
		name      string
		sshConfig string
		want      []string
	}{
		{
			name:      "no ssh config",
			sshConfig: "",
			want:      []string{"-azs", "--partial", "--progress"},
		},
		{
			name:      "custom ssh config",
			sshConfig: "/home/me/.ssh/cluster",
			want:      []string{"-azs", "--partial", "--progress", "-e", "ssh -F '/home/me/.ssh/cluster'"},
		},
		{
			name:      "ssh config with spaces",
			sshConfig: "/home/me/SSH configs/cluster",
			want:      []string{"-azs", "--partial", "--progress", "-e", "ssh -F '/home/me/SSH configs/cluster'"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rsyncArgs(tt.sshConfig)
			if !slices.Equal(got, tt.want) {
				t.Errorf("rsyncArgs(%q) = %v, want %v", tt.sshConfig, got, tt.want)
			}
		})
	}
}

func TestRsyncRemoteSpecPreservesPath(t *testing.T) {
	tests := []struct {
		name   string
		driver string
		path   string
		want   string
	}{
		{"Simple", "driver", "/tmp/results", "driver:/tmp/results"},
		{"Spaces", "driver", "/scratch/team data/results", "driver:/scratch/team data/results"},
		{"SingleQuote", "driver", "/scratch/team's/results", "driver:/scratch/team's/results"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rsyncRemoteSpec(tt.driver, tt.path); got != tt.want {
				t.Errorf("rsyncRemoteSpec(%q, %q) = %q, want %q", tt.driver, tt.path, got, tt.want)
			}
		})
	}
}

func TestMaxNodeCount(t *testing.T) {
	if got := maxNodeCount(sweepConfig{numNodes: []int{3, 17, 9}}); got != 17 {
		t.Errorf("maxNodeCount = %d, want 17", got)
	}
}

func TestJoinInts(t *testing.T) {
	if got := joinInts([]int{1, 4, 16}); got != "1,4,16" {
		t.Errorf("joinInts = %q, want %q", got, "1,4,16")
	}
	if got := joinInts([]int{7}); got != "7" {
		t.Errorf("joinInts = %q, want %q", got, "7")
	}
}

func TestGeneratedSSHConfig(t *testing.T) {
	cfg := generatedSSHConfig()
	for _, want := range []string{"Host *", "StrictHostKeyChecking no"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("generated ssh config missing %q", want)
		}
	}
}

// TestChooseCollectMode verifies the collect decision: a prior compact
// collection (the marker) means the full raw archive is wanted; otherwise a
// present compact transfer is downloaded; and a missing compact transfer (the
// driven sweep aborted before exporting, e.g. a netcheck failure) falls back
// to salvaging partial output instead of failing with a raw rsync error.
func TestChooseCollectMode(t *testing.T) {
	tests := []struct {
		name           string
		marked, exists bool
		want           collectMode
	}{
		{name: "first collect", marked: false, exists: true, want: collectCompact},
		{name: "second collect archives raw", marked: true, exists: true, want: collectFull},
		{name: "aborted before export", marked: false, exists: false, want: collectSalvage},
		{name: "marked but transfer gone", marked: true, exists: false, want: collectFull},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := chooseCollectMode(tt.marked, tt.exists); got != tt.want {
				t.Errorf("chooseCollectMode(%v, %v) = %v, want %v", tt.marked, tt.exists, got, tt.want)
			}
		})
	}
}

func TestDriverCompactMarkerPath(t *testing.T) {
	if got := driverCompactMarkerPath("/tmp/sweep-driver-e1"); got != "/tmp/sweep-driver-e1/compact.collected" {
		t.Fatalf("driverCompactMarkerPath = %q", got)
	}
}

func TestDriverSSHCommand(t *testing.T) {
	cmd := driverSSHCommand("bb1", "/home/me/ssh.config", "rm -rf '/tmp/sweep-driver-e1'")
	for _, want := range []string{"ssh", "-F", "/home/me/ssh.config", "bb1", "rm -rf"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("cleanup command missing %q\ngot: %s", want, cmd)
		}
	}
	if want := "'/tmp/sweep-driver-e1'"; !strings.Contains(cmd, want) {
		t.Errorf("cleanup command missing quoted work dir %q\ngot: %s", want, cmd)
	}
	if strings.Contains(cmd, "'ssh'") || strings.Contains(cmd, "'bb1'") {
		t.Errorf("cleanup command should not quote plain tokens\ngot: %s", cmd)
	}
}

// pollTestWindow and pollTestInterval keep the poll-logic tests fast and
// deterministic (real time.Sleep, but on the order of milliseconds).
const (
	pollTestWindow   = 60 * time.Millisecond
	pollTestInterval = 10 * time.Millisecond
)

// pollCheck helpers build the dialed/crashed closures the tests inject.
func constCheck(v bool) func() (bool, error) { return func() (bool, error) { return v, nil } }

func errCheck() func() (bool, error) {
	return func() (bool, error) { return false, errors.New("transient session error") }
}

// TestPollDetachedStartupDialed: once the peer-dial marker appears, the wait
// ends cleanly (safe to disconnect).
func TestPollDetachedStartupDialed(t *testing.T) {
	err := pollDetachedStartup(constCheck(true), constCheck(false), func() string { return "" }, "bb1", "/tmp/wd", pollTestWindow, pollTestInterval)
	if err != nil {
		t.Fatalf("expected a safe verdict once dialed, got error: %v", err)
	}
}

// TestPollDetachedStartupCrash: exit.code without the dial marker is a setup
// failure and must be reported with the console tail.
func TestPollDetachedStartupCrash(t *testing.T) {
	err := pollDetachedStartup(constCheck(false), constCheck(true), func() string { return "boom" }, "bb1", "/tmp/wd", pollTestWindow, pollTestInterval)
	if err == nil {
		t.Fatal("expected an error for a crash before dialing, got nil")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("expected error to include the console tail\ngot: %v", err)
	}
}

// TestPollDetachedStartupDialedBeatsCrash: if both the marker and exit.code
// exist (a run that dialed and then finished), the dial marker wins — it is a
// success, not a setup crash. Guards against a false crash report on a run
// that completed within the window.
func TestPollDetachedStartupDialedBeatsCrash(t *testing.T) {
	err := pollDetachedStartup(constCheck(true), constCheck(true), func() string { return "done" }, "bb1", "/tmp/wd", pollTestWindow, pollTestInterval)
	if err != nil {
		t.Fatalf("a run that dialed then exited is not a setup crash: %v", err)
	}
}

// TestPollDetachedStartupDialsAfterWaiting: the marker appearing on a later
// poll (slow setup) still resolves to a safe verdict.
func TestPollDetachedStartupDialsAfterWaiting(t *testing.T) {
	calls := 0
	dialed := func() (bool, error) { calls++; return calls >= 2, nil }
	err := pollDetachedStartup(dialed, constCheck(false), func() string { return "" }, "bb1", "/tmp/wd", pollTestWindow, pollTestInterval)
	if err != nil {
		t.Fatalf("expected a safe verdict once the marker appears: %v", err)
	}
	if calls < 2 {
		t.Errorf("expected the wait to poll until the marker appeared, got %d call(s)", calls)
	}
}

// TestPollDetachedStartupDetectsCrashAfterTransientError guards against the
// bug where a single poll error (a flaky SSH session, exactly what this wait
// exists to route around) made the launcher stop early: a crash discovered on
// a later poll must still be reported.
func TestPollDetachedStartupDetectsCrashAfterTransientError(t *testing.T) {
	calls := 0
	crashed := func() (bool, error) {
		calls++
		if calls == 1 {
			return false, errors.New("transient session error")
		}
		return true, nil
	}
	err := pollDetachedStartup(constCheck(false), crashed, func() string { return "crashed" }, "bb1", "/tmp/wd", pollTestWindow, pollTestInterval)
	if err == nil {
		t.Fatal("expected the crash discovered after the transient error to be reported")
	}
}

// TestPollDetachedStartupAllPollsFail confirms that persistent poll failures
// across the whole window are treated as inconclusive (not a crash), since a
// broken wait says nothing about whether the detached run is fine.
func TestPollDetachedStartupAllPollsFail(t *testing.T) {
	err := pollDetachedStartup(errCheck(), errCheck(), func() string { return "" }, "bb1", "/tmp/wd", pollTestWindow, pollTestInterval)
	if err != nil {
		t.Fatalf("persistent poll failures should be inconclusive, not a reported crash: %v", err)
	}
}

func TestEarlyExitMessage(t *testing.T) {
	msg := earlyExitMessage("bb1", "/tmp/wd", "")
	for _, want := range []string{"bb1", "/tmp/wd", "not a normal completion"} {
		if !strings.Contains(msg, want) {
			t.Errorf("early exit message missing %q\ngot: %s", want, msg)
		}
	}
	if strings.Contains(msg, "last console output") {
		t.Errorf("early exit message should not mention console output with an empty tail\ngot: %s", msg)
	}

	withTail := earlyExitMessage("bb1", "/tmp/wd", "connecting to 25 host(s)...\nno valid authentication methods found for bb2")
	if !strings.Contains(withTail, "no valid authentication methods found for bb2") {
		t.Errorf("early exit message missing console tail\ngot: %s", withTail)
	}
}

func TestDetachBootstrapScript(t *testing.T) {
	s := detachBootstrapScript("/tmp/wd", "'/tmp/wd/sweep' '-driven'", 65536)
	for _, want := range []string{"setsid", "run.sh", "exit.code", "date '+%Y-%m-%d %H:%M:%S'", "[driver] detached sweep started in $WD", "WD='/tmp/wd'", "exec '/tmp/wd/sweep' '-driven'"} {
		if !strings.Contains(s, want) {
			t.Errorf("detach bootstrap script missing %q\ngot:\n%s", want, s)
		}
	}
	for _, notWant := range []string{"tail -n +1 -F console.log", "while [ ! -f exit.code ]"} {
		if strings.Contains(s, notWant) {
			t.Errorf("detach bootstrap script should not wait on the run, found %q\ngot:\n%s", notWant, s)
		}
	}
	if strings.Contains(s, "export ") {
		t.Errorf("detach bootstrap script exports env:\n%s", s)
	}
}

func TestDetachBootstrapScriptFdLimit(t *testing.T) {
	tests := []struct {
		fdLimit int
		want    bool
	}{
		{fdLimit: 65536, want: true},
		{fdLimit: 0, want: false},
	}
	for _, tt := range tests {
		s := detachBootstrapScript("/tmp/wd", "'/tmp/wd/sweep' '-driven'", tt.fdLimit)
		if got := strings.Contains(s, fmt.Sprintf("ulimit -Sn %d 2>/dev/null", tt.fdLimit)); got != tt.want {
			t.Errorf("fdLimit=%d: raises fd limit = %v, want %v\ngot:\n%s", tt.fdLimit, got, tt.want, s)
		}
		if !tt.want && strings.Contains(s, "ulimit") {
			t.Errorf("fdLimit=0 raised the fd limit\ngot:\n%s", s)
		}
	}
}

// TestFileSHA256 guards the content hash cachedUpload relies on to decide
// whether a binary needs re-uploading: identical bytes must hash identically
// regardless of file name or path, and different bytes must hash differently,
// or a stale binary could be mistaken for a current one (or vice versa).
func TestFileSHA256(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a")
	pathB := filepath.Join(dir, "b")
	pathC := filepath.Join(dir, "c")
	if err := os.WriteFile(pathA, []byte("same content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathB, []byte("same content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathC, []byte("different content"), 0o644); err != nil {
		t.Fatal(err)
	}

	hashA, err := fileSHA256(pathA)
	if err != nil {
		t.Fatalf("fileSHA256(a): %v", err)
	}
	hashB, err := fileSHA256(pathB)
	if err != nil {
		t.Fatalf("fileSHA256(b): %v", err)
	}
	hashC, err := fileSHA256(pathC)
	if err != nil {
		t.Fatalf("fileSHA256(c): %v", err)
	}

	if hashA != hashB {
		t.Errorf("identical content hashed differently: %q vs %q", hashA, hashB)
	}
	if hashA == hashC {
		t.Errorf("different content hashed identically: %q", hashA)
	}
	if _, err := fileSHA256(filepath.Join(dir, "missing")); err == nil {
		t.Error("expected an error hashing a missing file")
	}
}

// TestDriverWaitForExit checks that collect -wait polls until the run has
// finished, gives up at the timeout, and reports a probe error at once.
func TestDriverWaitForExit(t *testing.T) {
	errProbe := errors.New("probe failed")
	tests := []struct {
		name      string
		finished  func(call int) (bool, error)
		timeout   time.Duration
		wantErr   error
		wantCalls int // 0 = at least one call, count not checked
	}{
		{
			name:      "FinishesOnThirdPoll",
			finished:  func(call int) (bool, error) { return call == 3, nil },
			timeout:   time.Second,
			wantCalls: 3,
		},
		{
			name:     "NeverFinishes",
			finished: func(int) (bool, error) { return false, nil },
			timeout:  10 * time.Millisecond,
			wantErr:  errWaitTimeout,
		},
		{
			name:      "ProbeError",
			finished:  func(int) (bool, error) { return false, errProbe },
			timeout:   time.Second,
			wantErr:   errProbe,
			wantCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			probe := func(context.Context) (bool, error) {
				calls++
				return tt.finished(calls)
			}
			err := waitForExit(t.Context(), probe, time.Millisecond, tt.timeout)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("waitForExit() = %v, want %v", err, tt.wantErr)
			}
			if tt.wantCalls > 0 && calls != tt.wantCalls {
				t.Errorf("probe called %d times, want %d", calls, tt.wantCalls)
			}
		})
	}
}

// TestDriverRunFinishedProbe checks the collect -wait probe: it reports a run
// as finished once exit.code exists, keeps waiting while the run directory
// exists, and stops with errRunDirGone once the directory is gone, for example
// after an earlier collection archived it or when the path is mistyped.
func TestDriverRunFinishedProbe(t *testing.T) {
	errSSH := errors.New("ssh failed")
	const wd = "/tmp/sweep-ci/sweep-driver-1"
	tests := []struct {
		name     string
		paths    set.Set[string] // paths that exist
		probeErr error
		want     bool
		wantErr  error
	}{
		{"Finished", set.Of(wd, wd+"/exit.code"), nil, true, nil},
		{"Running", set.Of(wd), nil, false, nil},
		{"DirectoryGone", nil, nil, false, errRunDirGone},
		{"ProbeError", nil, errSSH, false, errSSH},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exists := func(_ context.Context, path string) (bool, error) {
				return tt.paths.Contains(path), tt.probeErr
			}
			got, err := runFinishedProbe(wd, exists, exists)(t.Context())
			if got != tt.want || !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
				t.Errorf("runFinishedProbe() = %v, %v; want %v, %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

// TestDriverBuildSweepBinaryOutsideModuleRoot builds sweep from a directory
// outside the benchkit module, as -detach does in a foreign module.
func TestDriverBuildSweepBinaryOutsideModuleRoot(t *testing.T) {
	chdirOutsideBenchkit(t)
	bin := filepath.Join(t.TempDir(), "sweep")
	if err := buildSweepBinary(bin); err != nil {
		t.Fatalf("buildSweepBinary: %v", err)
	}
	if b := readBinaryBuild(bin); b == nil || b.Path != sweepPackage {
		t.Errorf("readBinaryBuild() = %+v, want path %s", b, sweepPackage)
	}
}

// TestRemoteSweepCommandCustomDimensions verifies that the driven sweep gets
// every -dim flag, so it runs the same product as the launcher.
func TestRemoteSweepCommandCustomDimensions(t *testing.T) {
	cfg := &config{sweep: sweepConfig{
		numNodes: []int{3}, workers: []int{1}, payloads: []int{0}, rates: []int{0},
		benchmarks: []string{"Idea0"},
		dims: []dimDecl{
			{name: "d", values: []string{"20", "22"}},
			{name: "ready", values: []string{"all", "tree"}},
		},
	}}
	cmd := remoteSweepCommand(cfg, "/tmp/wd", "/tmp/bin", "bb2,bb3")
	for _, want := range []string{"'-dim=d=20,22'", "'-dim=ready=all,tree'"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command missing %q\ngot: %s", want, cmd)
		}
	}
	cfg.sweep.dims = nil
	if cmd := remoteSweepCommand(cfg, "/tmp/wd", "/tmp/bin", "bb2,bb3"); strings.Contains(cmd, "-dim") {
		t.Errorf("command without custom dimensions has -dim: %s", cmd)
	}
}
