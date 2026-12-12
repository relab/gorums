package main

import (
	"flag"
	"slices"
	"testing"
)

func TestNormalizeOptionalArgs(t *testing.T) {
	fs := flag.NewFlagSet("sweep", flag.ContinueOnError)
	var detach, outDir string
	fs.Var(optionalValueFlag{&detach, "first"}, "detach", "")
	fs.StringVar(&outDir, "outdir", "", "")

	tests := []struct {
		name string
		args []string
		want []string
	}{
		{"Value", []string{"sweep", "-detach", "bb1 x", "-outdir", "out"}, []string{"sweep", "-detach=bb1 x", "-outdir", "out"}},
		{"Bare", []string{"sweep", "-detach", "-outdir", "out"}, []string{"sweep", "-detach", "-outdir", "out"}},
		// The flag package treats "--name" like "-name"; without the same
		// rewrite, "--detach <host>" would parse <host> as a stray positional.
		{"DoubleDash", []string{"sweep", "--detach", "bb1"}, []string{"sweep", "--detach=bb1"}},
		{"AlreadyJoined", []string{"sweep", "-detach=bb1", "x"}, []string{"sweep", "-detach=bb1", "x"}},
		{"OtherFlag", []string{"sweep", "-outdir", "out"}, []string{"sweep", "-outdir", "out"}},
		{"Positional", []string{"sweep", "detach", "bb1"}, []string{"sweep", "detach", "bb1"}},
		{"Terminator", []string{"sweep", "--", "-detach", "bb1"}, []string{"sweep", "--", "-detach", "bb1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeOptionalArgs(fs, tt.args); !slices.Equal(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestOptionalValueFlagSet(t *testing.T) {
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{in: "true", want: "first"},
		{in: "bb1", want: "bb1"},
		{in: "", wantErr: true},
		{in: "false", wantErr: true},
	}
	for _, tt := range tests {
		var got string
		err := optionalValueFlag{&got, "first"}.Set(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("Set(%q) = %q, %v; want %q, error %v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestSplitRemoteRun(t *testing.T) {
	host, wd, err := splitRemoteRun("bb1:/tmp/sweep-me/sweep-driver-e1-x")
	if err != nil || host != "bb1" || wd != "/tmp/sweep-me/sweep-driver-e1-x" {
		t.Errorf("got %q, %q, %v", host, wd, err)
	}
	for _, bad := range []string{"/tmp/run", "bb1:", ":/tmp/run", "bb1:tmp/run"} {
		if _, _, err := splitRemoteRun(bad); err == nil {
			t.Errorf("splitRemoteRun(%q) succeeded, want error", bad)
		}
	}
}
