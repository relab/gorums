package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestUsageListsEveryFlagOnce checks that the help of each command lists
// every flag of the command exactly once, and hides the internal flags.
func TestUsageListsEveryFlagOnce(t *testing.T) {
	for _, cmd := range commands {
		t.Run(cmd.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := printCommandHelp(&buf, cmd); !errors.Is(err, errHelpShown) {
				t.Fatalf("printCommandHelp: %v", err)
			}
			listed := make(map[string]int)
			for _, m := range regexp.MustCompile(`(?m)^  -([a-z][a-z-]*)`).FindAllStringSubmatch(buf.String(), -1) {
				listed[m[1]]++
			}
			fs := newFlagSet(cmd, newConfig(), &inputs{})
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
		})
	}
}

// TestUsageTopics checks that every command and topic has a help file, and
// that 'sweep help' lists every command.
func TestUsageTopics(t *testing.T) {
	var buf bytes.Buffer
	if err := printHelp(&buf, nil); !errors.Is(err, errHelpShown) {
		t.Fatalf("printHelp: %v", err)
	}
	for _, cmd := range commands {
		if !strings.Contains(buf.String(), "  "+cmd.name+" ") {
			t.Errorf("sweep help does not list %s:\n%s", cmd.name, buf.String())
		}
	}
	for _, topic := range helpTopics {
		if err := printHelp(io.Discard, []string{topic}); !errors.Is(err, errHelpShown) {
			t.Errorf("sweep help %s: %v", topic, err)
		}
	}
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

// TestUsageWrapsLongLines checks that no help line is wider than usageWidth.
func TestUsageWrapsLongLines(t *testing.T) {
	topics := append([]string{"sweep"}, helpTopics...)
	for _, cmd := range commands {
		topics = append(topics, cmd.name)
	}
	for _, topic := range topics {
		var buf bytes.Buffer
		args := []string{topic}
		if topic == "sweep" {
			args = nil
		}
		if err := printHelp(&buf, args); !errors.Is(err, errHelpShown) {
			t.Fatalf("help %s: %v", topic, err)
		}
		for i, line := range strings.Split(buf.String(), "\n") {
			if len([]rune(line)) > usageWidth {
				t.Errorf("help %s: line %d is %d runes, want at most %d: %q", topic, i+1, len([]rune(line)), usageWidth, line)
			}
		}
	}
}
