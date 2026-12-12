package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestValidateStreamModes(t *testing.T) {
	tests := []struct {
		name    string
		modes   []string
		binary  string
		wantErr bool
	}{
		{name: "Empty", modes: nil},
		{name: "Dual", modes: []string{"dual"}},
		{name: "DualAndDedup", modes: []string{"dual", "dedup"}},
		{name: "Invalid", modes: []string{"bogus"}, wantErr: true},
		{name: "BaselineWithBinary", modes: []string{"baseline"}, binary: "/tmp/bench"},
		{name: "BaselineWithoutBinary", modes: []string{"baseline"}, wantErr: true},
		{name: "BaselineMixed", modes: []string{"baseline", "dual"}, binary: "/tmp/bench", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateStreamModes(tt.modes, tt.binary)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateStreamModes(%v, %q) = %v, wantErr %v", tt.modes, tt.binary, err, tt.wantErr)
			}
		})
	}
}

func TestValidateDistributedBenchmarks(t *testing.T) {
	tests := []struct {
		name    string
		benches []string
		wantErr string
	}{
		{name: "Symmetric", benches: []string{"SymmetricQuorumCall", "SymmetricMulticast"}},
		{name: "Coordinator", benches: []string{"QuorumCall"}, wantErr: "requires coordinator mode"},
		{name: "Mixed", benches: []string{"SymmetricQuorumCall", "Multicast"}, wantErr: "Multicast requires coordinator mode"},
		{name: "Unknown", benches: []string{"Missing"}, wantErr: "unknown benchmark"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateDistributedBenchmarks(tt.benches)
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("validateDistributedBenchmarks(%v) = %v, want %q", tt.benches, err, tt.wantErr)
			}
		})
	}
}

// TestMainParseFlags exercises the actual CLI parser in a child process because
// invalid flags and validation failures exit the process.
func TestMainParseFlags(t *testing.T) {
	type parsed struct {
		Driver, Collect, CollectNow, OutDir, SSHConfig, Transfer string
		Hosts                                                    []string
		Check, List, ExplainCheck                                bool
		Label, VerifyDir                                         string
		VerifyHosts                                              int
	}
	if os.Getenv("SWEEP_TEST_PARSE_FLAGS") == "1" {
		i := slices.Index(os.Args, "--")
		os.Args = append([]string{"sweep"}, os.Args[i+1:]...)
		flag.CommandLine = flag.NewFlagSet("sweep", flag.ExitOnError)
		cfg, hosts := parseFlags()
		if err := json.NewEncoder(os.Stdout).Encode(parsed{
			Driver: cfg.driver, Collect: cfg.collect, CollectNow: cfg.collectNow,
			OutDir: cfg.outDir, SSHConfig: cfg.sshConfig, Transfer: cfg.transferMode,
			Hosts: hosts, Check: cfg.check, List: cfg.list != "", ExplainCheck: cfg.explainCheck,
			Label: cfg.sweepLabel, VerifyDir: cfg.verifyDir, VerifyHosts: cfg.verifyHosts,
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bb12 := []string{"bb1", "bb2"}
	tests := []struct {
		name                                 string
		args                                 []string
		saved                                bool
		driver, collect, collectNow, wantErr string
		hosts                                []string
		check, list, explainCheck            bool
		label                                string // "" = not checked
		verifyHosts                          int
		emptyOutdir                          bool // the parser leaves -outdir empty
	}{
		// -export-compact needs no -hosts and creates no run directory.
		{name: "ExportCompactWithoutHosts", args: []string{"-export-compact", "/remote/work"}, emptyOutdir: true},
		// -verify needs no -hosts; -test N sets the expected host count, and an
		// explicit -sweep label is kept, so the verifier finds the run's files.
		{name: "VerifyWithoutHosts", args: []string{"-verify", "/collected/run", "-test", "9", "-sweep", "release-smoke"}, label: "release-smoke", verifyHosts: 9},
		{name: "VerifyDefaultTestLabel", args: []string{"-verify", "/collected/run", "-test", "3"}, label: "test", verifyHosts: 3},
		{name: "Local", args: []string{"-hosts", "bb1,bb2"}, hosts: bb12},
		{name: "CoordinatorBenchmarkRejected", args: []string{"-hosts", "bb1,bb2", "-benchmarks", "QuorumCall"}, wantErr: "QuorumCall requires coordinator mode"},
		{name: "CustomBinaryNamesAllowed", args: []string{"-hosts", "bb1,bb2", "-binary", "/tmp/custom-benchmark", "-benchmarks", "QuorumCall"}, hosts: bb12},
		{name: "CustomBuildNamesAllowed", args: []string{"-hosts", "bb1,bb2", "-build", "go build ./cmd/custom", "-benchmarks", "QuorumCall"}, hosts: bb12},
		// parseFlags keeps the driver in hosts; runDriver removes it from the pool.
		{name: "BareDetach", args: []string{"-hosts", "bb1,bb2", "-detach"}, driver: "bb1", hosts: bb12},
		{name: "ExplicitDetach", args: []string{"-detach", "head", "-hosts", "bb1,bb2"}, driver: "head", hosts: bb12},
		{name: "EqualsDetach", args: []string{"-hosts", "bb1,bb2", "-detach=head"}, driver: "head"},
		{name: "DoubleDashDetach", args: []string{"--detach", "head", "-hosts", "bb1,bb2"}, driver: "head"},
		{name: "FirstDetach", args: []string{"-detach=first", "-hosts", "bb1,bb2"}, driver: "bb1"},
		{name: "CollectExplicit", args: []string{"-collect", "head:/remote/run"}, driver: "head", collect: "/remote/run"},
		{name: "SnapshotExplicit", args: []string{"-collect-now=head:/remote/run"}, driver: "head", collectNow: "/remote/run"},
		{name: "CollectLatest", args: []string{"-collect"}, saved: true, driver: "head", collect: "/remote/saved"},
		{name: "SnapshotLatest", args: []string{"--collect-now"}, saved: true, driver: "head", collectNow: "/remote/saved"},
		{name: "ListLatest", args: []string{"-list"}, saved: true, driver: "head", list: true},
		{name: "ListExplicit", args: []string{"-list", "other"}, driver: "other", list: true},
		{name: "ListExplicitIgnoresSaved", args: []string{"-list=other"}, saved: true, driver: "other", list: true},
		{name: "CheckFirst", args: []string{"-detach", "-hosts", "bb1,bb2", "-check"}, driver: "bb1", check: true},
		{name: "CheckExplicit", args: []string{"-detach=head", "-hosts", "bb1,bb2", "-check"}, driver: "head", check: true},
		{name: "ExplainCheck", args: []string{"-detach=head", "-explain-check", "-explain-model", "test"}, driver: "head", explainCheck: true},
		{name: "MissingDefaultHost", args: []string{"-detach", "-explain-check", "-explain-model", "test"}, wantErr: "-detach without a hostname requires -hosts"},
		{name: "CollectWithoutHost", args: []string{"-collect=/remote/run"}, wantErr: "want <host>:<remote-work-dir>"},
		{name: "CollectRelativePath", args: []string{"-collect", "head:remote/run"}, wantErr: "want <host>:<remote-work-dir>"},
		{name: "DetachCollect", args: []string{"-detach", "head", "-collect", "head:/remote/run"}, wantErr: "-detach launches a run"},
		{name: "DetachList", args: []string{"-detach=head", "-list"}, wantErr: "-detach launches a run"},
		{name: "RemovedDriver", args: []string{"-driver=head", "-hosts", "bb1,bb2"}, wantErr: "-driver was removed"},
		{name: "EmptyDetach", args: []string{"-detach=", "-hosts", "bb1,bb2"}, wantErr: "invalid boolean value"},
		{name: "BooleanFalse", args: []string{"-detach=false", "-hosts", "bb1,bb2"}, wantErr: "invalid boolean value"},
		{name: "DrivenDetach", args: []string{"-driven", "-detach=head", "-hosts", "bb1,bb2"}, wantErr: "-detach cannot be combined with -driven"},
		{name: "CustomDimensions", args: []string{"-hosts", "bb1,bb2", "-binary", "/tmp/custom", "-dim", "d=20,22", "-dim", "ready=all,tree"}, hosts: bb12},
		{name: "CustomDimensionReserved", args: []string{"-hosts", "bb1,bb2", "-dim", "workers=1,2"}, wantErr: `name "workers" is reserved`},
		{name: "CustomDimensionInExtraArgs", args: []string{"-hosts", "bb1,bb2", "-binary", "/tmp/custom", "-dim", "d=20", "-extra-args", "-d=22"}, wantErr: "-dim d: also given in -extra-args"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			state := lastRunState{Driver: "head", RemoteWorkDir: "/remote/saved", LocalRunDir: filepath.Join(root, "saved"), SSHConfig: filepath.Join(root, "ssh.config"), TransferMode: "sftp"}
			if tt.saved {
				if err := writeLastRunState(root, state); err != nil {
					t.Fatal(err)
				}
			}
			args := append([]string{"-test.run=^TestMainParseFlags$", "--", "-outdir", root}, tt.args...)
			cmd := exec.Command(exe, args...)
			cmd.Env = append(os.Environ(), "SWEEP_TEST_PARSE_FLAGS=1", "OLLAMA_API_KEY=test")
			// Keep stderr apart, so a log line can never precede the JSON on stdout.
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(stderr.String(), tt.wantErr) {
					t.Fatalf("got %v, %s; want %q", err, stderr.String(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse flags: %v\n%s", err, stderr.String())
			}
			var got parsed
			if err := json.NewDecoder(bytes.NewReader(out)).Decode(&got); err != nil {
				t.Fatalf("decode: %v\n%s", err, out)
			}
			if got.Driver != tt.driver || got.Collect != tt.collect || got.CollectNow != tt.collectNow || got.Check != tt.check || got.List != tt.list || got.ExplainCheck != tt.explainCheck {
				t.Fatalf("got %+v; want driver=%q collect=%q snapshot=%q check=%v list=%v explain-check=%v", got, tt.driver, tt.collect, tt.collectNow, tt.check, tt.list, tt.explainCheck)
			}
			if tt.hosts != nil && !slices.Equal(got.Hosts, tt.hosts) {
				t.Fatalf("hosts = %v, want %v", got.Hosts, tt.hosts)
			}
			if tt.saved && tt.driver == state.Driver && (got.OutDir != state.LocalRunDir || got.SSHConfig != state.SSHConfig || got.Transfer != state.TransferMode) {
				t.Fatalf("saved recovery settings not restored: %+v", got)
			}
			if tt.emptyOutdir {
				if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
					t.Fatalf("-outdir entries = %v, %v; want none", entries, err)
				}
			}
			if tt.label != "" && (got.Label != tt.label || got.VerifyHosts != tt.verifyHosts) {
				t.Fatalf("label, verify hosts = %q, %d; want %q, %d", got.Label, got.VerifyHosts, tt.label, tt.verifyHosts)
			}
		})
	}
}

// TestMainUsage checks the help paths of the CLI parser in a child process:
// -h prints the full help and exits 0, and an unknown flag prints only the
// one-line synopsis and exits 2.
func TestMainUsage(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		arg      string
		wantCode int
		want     string
		wantFull bool
	}{
		{name: "Help", arg: "-h", wantCode: 0, want: "Sweep dimensions:", wantFull: true},
		{name: "UnknownFlag", arg: "-nosuch", wantCode: 2, want: "run 'sweep -h' for help"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(exe, "-test.run=^TestMainParseFlags$", "--", tt.arg)
			cmd.Env = append(os.Environ(), "SWEEP_TEST_PARSE_FLAGS=1")
			var stderr strings.Builder
			cmd.Stderr = &stderr
			err := cmd.Run()
			if code := cmd.ProcessState.ExitCode(); code != tt.wantCode {
				t.Fatalf("exit code = %d (%v), want %d\n%s", code, err, tt.wantCode, stderr.String())
			}
			out := stderr.String()
			if !strings.Contains(out, tt.want) {
				t.Errorf("stderr lacks %q:\n%s", tt.want, out)
			}
			if full := strings.Contains(out, "Detached runs:"); full != tt.wantFull {
				t.Errorf("full help printed = %v, want %v:\n%s", full, tt.wantFull, out)
			}
		})
	}
}

func TestMainApplyTestMode(t *testing.T) {
	newCfg := func(label string, benchmarks ...string) *config {
		return &config{
			sweepLabel: label,
			duration:   10 * time.Second,
			sweep: sweepConfig{
				numNodes:   []int{3, 5},
				workers:    []int{4},
				payloads:   []int{1024},
				benchmarks: benchmarks,
			},
		}
	}
	tests := []struct {
		name               string
		label              string
		sweepExplicit      bool
		benchmarks         []string
		benchmarksExplicit bool
		wantLabel          string
		wantBenchmarks     []string
	}{
		{
			name: "DefaultLabelBecomesTest", label: "run",
			benchmarks: []string{"SymmetricMulticast"},
			wantLabel:  "test", wantBenchmarks: []string{"SymmetricQuorumCall"},
		},
		{
			name: "ExplicitLabelKept", label: "release-smoke", sweepExplicit: true,
			benchmarks: []string{"SymmetricQuorumCall"},
			wantLabel:  "release-smoke", wantBenchmarks: []string{"SymmetricQuorumCall"},
		},
		{
			name: "ExplicitBenchmarksKept", label: "run",
			benchmarks: []string{"SymmetricQuorumCall", "SymmetricMulticast"}, benchmarksExplicit: true,
			wantLabel: "test", wantBenchmarks: []string{"SymmetricQuorumCall", "SymmetricMulticast"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newCfg(tt.label, tt.benchmarks...)
			if got := applyTestMode(cfg, 9, tt.sweepExplicit, tt.benchmarksExplicit); !got {
				t.Errorf("applyTestMode() = false, want true")
			}
			if cfg.sweepLabel != tt.wantLabel {
				t.Errorf("sweepLabel = %q, want %q", cfg.sweepLabel, tt.wantLabel)
			}
			if !slices.Equal(cfg.sweep.benchmarks, tt.wantBenchmarks) {
				t.Errorf("benchmarks = %v, want %v", cfg.sweep.benchmarks, tt.wantBenchmarks)
			}
			if !slices.Equal(cfg.sweep.numNodes, []int{9}) {
				t.Errorf("numNodes = %v, want [9]", cfg.sweep.numNodes)
			}
			if !slices.Equal(cfg.sweep.workers, []int{1}) || !slices.Equal(cfg.sweep.payloads, []int{0}) {
				t.Errorf("workers, payloads = %v, %v; want [1], [0]", cfg.sweep.workers, cfg.sweep.payloads)
			}
			if cfg.duration != 5*time.Second {
				t.Errorf("duration = %v, want 5s", cfg.duration)
			}
		})
	}

	t.Run("ZeroLeavesConfigUnchanged", func(t *testing.T) {
		cfg := newCfg("run", "SymmetricMulticast")
		want := newCfg("run", "SymmetricMulticast")
		if got := applyTestMode(cfg, 0, false, false); got {
			t.Errorf("applyTestMode() = true, want the input sweepExplicit (false)")
		}
		if !reflect.DeepEqual(cfg, want) {
			t.Errorf("config changed: got %+v, want %+v", cfg, want)
		}
	})
}
