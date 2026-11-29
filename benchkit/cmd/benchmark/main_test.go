package main

import (
	"testing"

	"github.com/relab/gorums"
)

// TestQuorumSize verifies that an unset -quorum-size resolves to a majority of
// the configuration, and that an explicit value is honored but clamped to the
// configuration size.
//
// The majority matters beyond arithmetic: the threshold counts the local node's
// in-process reply, so a sub-majority threshold lets a call complete without
// contacting any peer, which makes the benchmark measure local dispatch.
func TestQuorumSize(t *testing.T) {
	tests := []struct {
		name     string
		qSize    int
		numNodes int
		want     int
	}{
		{"UnsetOneNode", 0, 1, 1},
		{"UnsetThreeNodes", 0, 3, 2},
		{"UnsetFourNodes", 0, 4, 3},
		{"UnsetFiveNodes", 0, 5, 3},
		{"UnsetSevenNodes", 0, 7, 4},
		{"NegativeTreatedAsUnset", -1, 5, 3},
		{"ExplicitBelowMajority", 2, 7, 2},
		{"ExplicitAboveMajority", 6, 7, 6},
		{"ExplicitClampedToNodes", 9, 7, 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &flags{qSize: tt.qSize}
			if got := f.quorumSize(tt.numNodes); got != tt.want {
				t.Errorf("quorumSize(%d) with -quorum-size=%d = %d, want %d",
					tt.numNodes, tt.qSize, got, tt.want)
			}
		})
	}
}

// TestQuorumSizeExceedsLocalReply verifies the property the default exists for:
// a majority always needs at least one reply beyond the local node's, so the
// benchmark cannot be satisfied by in-process dispatch alone.
func TestQuorumSizeExceedsLocalReply(t *testing.T) {
	f := &flags{}
	for numNodes := 2; numNodes <= 33; numNodes++ {
		if got := f.quorumSize(numNodes); got < 2 {
			t.Errorf("quorumSize(%d) = %d, want at least 2 so a peer reply is required", numNodes, got)
		}
	}
}

// TestCheckQueueSizes verifies that the queue-size flags must be positive, so
// a zero size is a usage error instead of a panic in the Gorums options.
func TestCheckQueueSizes(t *testing.T) {
	tests := []struct {
		name       string
		sendBuffer uint
		recvBuffer uint
		wantErr    bool
	}{
		{"Defaults", gorums.DefaultSendQueueSize, gorums.DefaultRecvQueueSize, false},
		{"Explicit", 64, 16, false},
		{"ZeroSend", 0, gorums.DefaultRecvQueueSize, true},
		{"ZeroRecv", gorums.DefaultSendQueueSize, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &flags{sendBuffer: tt.sendBuffer, recvBuffer: tt.recvBuffer}
			if err := f.checkQueueSizes(); (err != nil) != tt.wantErr {
				t.Errorf("checkQueueSizes() = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// TestNormalizeStreamMode verifies -stream-mode's validation and default:
// an unset value normalizes to "dual", "dedup" passes through, and any other
// value is rejected instead of silently falling back to a mode the user did
// not choose.
func TestNormalizeStreamMode(t *testing.T) {
	tests := []struct {
		name    string
		mode    string
		want    string
		wantErr bool
	}{
		{"UnsetDefaultsToDual", "", "dual", false},
		{"ExplicitDual", "dual", "dual", false},
		{"ExplicitDedup", "dedup", "dedup", false},
		{"InvalidRejected", "bogus", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeStreamMode(tt.mode)
			if (err != nil) != tt.wantErr {
				t.Fatalf("normalizeStreamMode(%q) error = %v, wantErr %v", tt.mode, err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("normalizeStreamMode(%q) = %q, want %q", tt.mode, got, tt.want)
			}
		})
	}
}
