package main

import (
	"bytes"
	"flag"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestUsageListsEveryFlagOnce checks that the help lists every flag in exactly
// one group, and hides the internal flags.
func TestUsageListsEveryFlagOnce(t *testing.T) {
	fs := flag.NewFlagSet("sweep", flag.ContinueOnError)
	defineFlags(fs)
	var buf bytes.Buffer
	if err := printUsage(&buf, fs); err != nil {
		t.Fatalf("printUsage: %v", err)
	}

	listed := make(map[string]int)
	for _, m := range regexp.MustCompile(`(?m)^  -([a-z][a-z-]*)`).FindAllStringSubmatch(buf.String(), -1) {
		listed[m[1]]++
	}
	fs.VisitAll(func(f *flag.Flag) {
		got := listed[f.Name]
		if slices.Contains(internalFlags, f.Name) {
			if got != 0 {
				t.Errorf("internal flag -%s listed %d times, want 0", f.Name, got)
			}
			return
		}
		if got != 1 {
			t.Errorf("flag -%s listed %d times, want 1", f.Name, got)
		}
	})
}

// TestUsageUnknownFlag checks that a group that names an unregistered flag
// fails instead of printing a partial help.
func TestUsageUnknownFlag(t *testing.T) {
	fs := flag.NewFlagSet("sweep", flag.ContinueOnError)
	if _, err := formatFlags(fs, "missing"); err == nil {
		t.Fatal("formatFlags(missing) = nil error, want error")
	}
}

func TestUsageFormatFlags(t *testing.T) {
	fs := flag.NewFlagSet("sweep", flag.ContinueOnError)
	fs.Int("port", 9000, "base `port` for benchmark nodes")
	fs.Bool("verbose", false, "pass -verbose to benchmark nodes")
	fs.String("outdir", "out", "root output directory for sweep runs")
	payloads := []int{0}
	fs.Var(intListFlag(&payloads), "payload", "comma-separated payload sizes in bytes to sweep")
	fs.Int("trim", 0, "drop samples before this offset")
	got, err := formatFlags(fs, "port", "verbose", "outdir", "payload", "trim")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"  -port port",
		"        base port for benchmark nodes (default 9000)",
		"  -verbose",
		"        pass -verbose to benchmark nodes",
		"  -outdir string",
		"        root output directory for sweep runs (default \"out\")",
		"  -payload value",
		"        comma-separated payload sizes in bytes to sweep (default 0)",
		"  -trim int",
		"        drop samples before this offset",
	}, "\n")
	if got != want {
		t.Errorf("formatFlags:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestUsageWrapsLongLines(t *testing.T) {
	fs := flag.NewFlagSet("sweep", flag.ContinueOnError)
	defineFlags(fs)
	var buf bytes.Buffer
	if err := printUsage(&buf, fs); err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(buf.String(), "\n") {
		if len([]rune(line)) > usageWidth {
			t.Errorf("line %d is %d runes, want at most %d: %q", i+1, len([]rune(line)), usageWidth, line)
		}
	}
}
