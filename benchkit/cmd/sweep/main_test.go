package main

import (
	"bytes"
	"errors"
	"io"
	"os"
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

// TestMainParseArgs checks the command line parser: the arguments that each
// command takes, the flag combinations it rejects, and the values it resolves.
func TestMainParseArgs(t *testing.T) {
	bb12 := []string{"bb1", "bb2"}
	tests := []struct {
		name                                 string
		args                                 []string
		saved                                bool
		driver, collect, collectNow, wantErr string
		explainDir, explainWorkDir           string
		hosts                                []string
		list                                 bool
		label                                string // "" = not checked
		verifyHosts                          int
		emptyOutdir                          bool // the parser leaves -outdir empty
	}{
		// export compact needs no -hosts and creates no run directory.
		{name: "ExportCompact", args: []string{"export", "compact", "-profiles", "/remote/work"}, emptyOutdir: true},
		{name: "ExportCSVProfiles", args: []string{"export", "csv", "-profiles", "/run"}, wantErr: "-profiles applies only to export compact"},
		{name: "ExportUnknownKind", args: []string{"export", "json", "/run"}, wantErr: `unknown export kind "json"`},
		{name: "ExportMissingDir", args: []string{"export", "csv"}, wantErr: "missing argument"},
		// verify needs no -hosts; -test N sets the expected host count, and an
		// explicit -sweep label is kept, so the verifier finds the run's files.
		{name: "Verify", args: []string{"verify", "-test", "9", "-sweep", "release-smoke", "/collected/run"}, label: "release-smoke", verifyHosts: 9},
		{name: "VerifyDefaultTestLabel", args: []string{"verify", "-test", "3", "/collected/run"}, label: "test", verifyHosts: 3},
		{name: "FlagAfterArgument", args: []string{"plot", "/run", "-include-degraded"}, wantErr: "flags go before the arguments"},
		{name: "PlotMissingDir", args: []string{"plot"}, wantErr: "missing argument"},
		{name: "Run", args: []string{"run", "-hosts", "bb1,bb2"}, hosts: bb12},
		{name: "RunWithoutHosts", args: []string{"run"}, wantErr: "-hosts is required"},
		{name: "RunArgument", args: []string{"run", "-hosts", "bb1,bb2", "extra"}, wantErr: "unexpected argument(s): extra"},
		{name: "CoordinatorBenchmarkRejected", args: []string{"run", "-hosts", "bb1,bb2", "-benchmarks", "QuorumCall"}, wantErr: "QuorumCall requires coordinator mode"},
		{name: "CustomBinaryNamesAllowed", args: []string{"run", "-hosts", "bb1,bb2", "-binary", "/tmp/custom-benchmark", "-benchmarks", "QuorumCall"}, hosts: bb12},
		{name: "CustomBuildNamesAllowed", args: []string{"run", "-hosts", "bb1,bb2", "-build", "go build ./cmd/custom", "-benchmarks", "QuorumCall"}, hosts: bb12},
		// The parser keeps the driver in hosts; runDriver removes it from the pool.
		{name: "BareDetach", args: []string{"run", "-hosts", "bb1,bb2", "-detach"}, driver: "bb1", hosts: bb12},
		{name: "ExplicitDetach", args: []string{"run", "-detach", "head", "-hosts", "bb1,bb2"}, driver: "head", hosts: bb12},
		{name: "EqualsDetach", args: []string{"run", "-hosts", "bb1,bb2", "-detach=head"}, driver: "head"},
		{name: "DoubleDashDetach", args: []string{"run", "--detach", "head", "-hosts", "bb1,bb2"}, driver: "head"},
		{name: "FirstDetach", args: []string{"run", "-detach=first", "-hosts", "bb1,bb2"}, driver: "bb1"},
		{name: "EmptyDetach", args: []string{"run", "-detach=", "-hosts", "bb1,bb2"}, wantErr: "invalid boolean value"},
		{name: "BooleanFalse", args: []string{"run", "-detach=false", "-hosts", "bb1,bb2"}, wantErr: "invalid boolean value"},
		{name: "DrivenDetach", args: []string{"run", "-driven", "-detach=head", "-hosts", "bb1,bb2"}, wantErr: "-detach cannot be combined with -driven"},
		{name: "CollectExplicit", args: []string{"collect", "head:/remote/run"}, driver: "head", collect: "/remote/run"},
		{name: "SnapshotExplicit", args: []string{"collect", "-now", "head:/remote/run"}, driver: "head", collectNow: "/remote/run"},
		{name: "CollectLatest", args: []string{"collect"}, saved: true, driver: "head", collect: "/remote/saved"},
		{name: "SnapshotLatest", args: []string{"collect", "--now"}, saved: true, driver: "head", collectNow: "/remote/saved"},
		{name: "CollectNowWait", args: []string{"collect", "-now", "-wait"}, wantErr: "-now and -wait cannot be combined"},
		{name: "CollectWithoutHost", args: []string{"collect", "/remote/run"}, wantErr: "want <host>:<remote-work-dir>"},
		{name: "CollectRelativePath", args: []string{"collect", "head:remote/run"}, wantErr: "want <host>:<remote-work-dir>"},
		{name: "CollectDetach", args: []string{"collect", "-detach", "head:/remote/run"}, wantErr: "flag provided but not defined: -detach"},
		{name: "ListLatest", args: []string{"list"}, saved: true, driver: "head", list: true},
		{name: "ListExplicit", args: []string{"list", "other"}, driver: "other", list: true},
		{name: "ListExplicitIgnoresSaved", args: []string{"list", "other"}, saved: true, driver: "other", list: true},
		{name: "Check", args: []string{"check", "-hosts", "bb1,bb2"}, hosts: bb12},
		{name: "CheckFirst", args: []string{"check", "-detach", "-hosts", "bb1,bb2"}, driver: "bb1"},
		{name: "CheckExplicit", args: []string{"check", "-detach=head", "-hosts", "bb1,bb2"}, driver: "head"},
		{name: "CheckWithoutHosts", args: []string{"check"}, wantErr: "-hosts is required"},
		{name: "Explain", args: []string{"explain", "-model", "test", "."}, explainDir: ".", emptyOutdir: true},
		{name: "ExplainMissingDir", args: []string{"explain", "-model", "test", "./nonexistent"}, wantErr: "./nonexistent: not a directory"},
		{name: "ExplainRelativeRemote", args: []string{"explain", "-model", "test", "head:relative/run"}, wantErr: "want <host>:<remote-work-dir>"},
		{name: "ExplainWithoutModel", args: []string{"explain", "/run"}, wantErr: "-model is required"},
		{name: "ExplainRemote", args: []string{"explain", "-model", "test", "head:/remote/run"}, driver: "head", explainWorkDir: "/remote/run"},
		{name: "ExplainLatest", args: []string{"explain", "-model", "test"}, saved: true, driver: "head", explainWorkDir: "/remote/saved"},
		{name: "ExplainLatestUnsaved", args: []string{"explain", "-model", "test"}, wantErr: "no previous driver run"},
		{name: "ExplainCheckIgnoresSaved", args: []string{"explain", "-check", "-model", "test"}, saved: true},
		{name: "ExplainCheckLocal", args: []string{"explain", "-check", "-model", "test"}},
		{name: "ExplainCheckRemote", args: []string{"explain", "-check", "-model", "test", "head"}, driver: "head"},
		{name: "OldFlagForm", args: []string{"-hosts", "bb1,bb2"}, wantErr: "sweep takes a command first"},
		{name: "UnknownCommand", args: []string{"sweeps"}, wantErr: `unknown command "sweeps"`},
		{name: "NoCommand", args: nil, wantErr: "missing command"},
		{name: "CustomDimensions", args: []string{"run", "-hosts", "bb1,bb2", "-binary", "/tmp/custom", "-dim", "d=20,22", "-dim", "ready=all,tree"}, hosts: bb12},
		{name: "CustomDimensionReserved", args: []string{"run", "-hosts", "bb1,bb2", "-dim", "workers=1,2"}, wantErr: `name "workers" is reserved`},
		{name: "CustomDimensionInExtraArgs", args: []string{"run", "-hosts", "bb1,bb2", "-binary", "/tmp/custom", "-dim", "d=20", "-extra-args", "-d=22"}, wantErr: "-dim d: also given in -extra-args"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OLLAMA_API_KEY", "test")
			root := t.TempDir()
			state := lastRunState{Driver: "head", RemoteWorkDir: "/remote/saved", LocalRunDir: filepath.Join(root, "saved"), SSHConfig: filepath.Join(root, "ssh.config"), TransferMode: "sftp"}
			if tt.saved {
				if err := writeLastRunState(root, state); err != nil {
					t.Fatal(err)
				}
			}
			args := slices.Clone(tt.args)
			// Pass -outdir to the commands that take it, before any argument.
			if len(args) > 0 {
				if cmd, ok := lookupCommand(args[0]); ok && newFlagSet(cmd, newConfig(), &inputs{}).Lookup("outdir") != nil {
					args = slices.Insert(args, 1, "-outdir", root)
				}
			}
			cfg, hosts, err := parseArgs(io.Discard, args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseArgs(%q) error = %v, want %q", args, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseArgs(%q) error = %v", args, err)
			}
			if cfg.driver != tt.driver || cfg.collect != tt.collect || cfg.collectNow != tt.collectNow || (cfg.list != "") != tt.list {
				t.Fatalf("driver, collect, snapshot, list = %q, %q, %q, %v; want %q, %q, %q, %v",
					cfg.driver, cfg.collect, cfg.collectNow, cfg.list != "", tt.driver, tt.collect, tt.collectNow, tt.list)
			}
			if cfg.explainDir != tt.explainDir || cfg.explainWorkDir != tt.explainWorkDir {
				t.Fatalf("explain dir, work dir = %q, %q; want %q, %q", cfg.explainDir, cfg.explainWorkDir, tt.explainDir, tt.explainWorkDir)
			}
			if tt.hosts != nil && !slices.Equal(hosts, tt.hosts) {
				t.Fatalf("hosts = %v, want %v", hosts, tt.hosts)
			}
			if tt.saved && tt.driver == state.Driver && (cfg.outDir != state.LocalRunDir || cfg.sshConfig != state.SSHConfig || cfg.transferMode != state.TransferMode) {
				t.Fatalf("saved recovery settings not restored: outdir %q, config %q, transfer %q", cfg.outDir, cfg.sshConfig, cfg.transferMode)
			}
			if tt.emptyOutdir {
				if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
					t.Fatalf("-outdir entries = %v, %v; want none", entries, err)
				}
			}
			if tt.label != "" && (cfg.sweepLabel != tt.label || cfg.verifyHosts != tt.verifyHosts) {
				t.Fatalf("label, verify hosts = %q, %d; want %q, %d", cfg.sweepLabel, cfg.verifyHosts, tt.label, tt.verifyHosts)
			}
		})
	}
}

// TestMainHelp checks the help that each help request prints, and that a
// command line error is a usage error that names the help to read.
func TestMainHelp(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    string
		wantCmd string // the command whose help a usage error names
		wantErr bool
	}{
		{name: "Help", args: []string{"help"}, want: "Commands:"},
		{name: "DashH", args: []string{"-h"}, want: "Commands:"},
		{name: "HelpRun", args: []string{"help", "run"}, want: "Sweep dimensions:"},
		{name: "RunDashH", args: []string{"run", "-h"}, want: "Sweep dimensions:"},
		{name: "ExportDashH", args: []string{"export", "-h"}, want: "sweep export compact"},
		{name: "ExportCompactDashH", args: []string{"export", "compact", "-h"}, want: "-profiles"},
		{name: "HelpBinary", args: []string{"help", "binary"}, want: "-remotes=addr"},
		{name: "HelpHosts", args: []string{"help", "hosts"}, want: "PREFIX[lo-hi]SUFFIX"},
		{name: "HelpUnknown", args: []string{"help", "nosuch"}, wantErr: true},
		{name: "UnknownFlag", args: []string{"plot", "-nosuch", "/run"}, wantCmd: "plot", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			_, _, err := parseArgs(&buf, tt.args)
			if tt.wantErr {
				ue, ok := errors.AsType[usageError](err)
				if !ok || ue.cmd != tt.wantCmd {
					t.Fatalf("parseArgs(%q) error = %#v, want a usage error for %q", tt.args, err, tt.wantCmd)
				}
				return
			}
			if !errors.Is(err, errHelpShown) {
				t.Fatalf("parseArgs(%q) error = %v, want errHelpShown", tt.args, err)
			}
			if !strings.Contains(buf.String(), tt.want) {
				t.Errorf("help for %q lacks %q:\n%s", tt.args, tt.want, buf.String())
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
