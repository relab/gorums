package benchkit

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
)

// TestControlStartHonorsStatsMode verifies that the Start RPC builds the server's
// aggregate store in the mode carried by StartRequest, so a server-measured HDR
// run returns a histogram from Stop, and that a later Start with a different mode
// reconfigures the same Control.
func TestControlStartHonorsStatsMode(t *testing.T) {
	ctrl := NewControl()

	if _, err := ctrl.Start(gorums.ServerContext{}, StartRequest_builder{StatsMode: StatsMode_HDR}.Build()); err != nil {
		t.Fatalf("Start(HDR): %v", err)
	}
	ctrl.Stats().AddLatency(5 * time.Microsecond)
	r, err := ctrl.Stop(gorums.ServerContext{}, &StopRequest{})
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := r.GetLatencies(); got != nil {
		t.Errorf("Latencies in HDR mode = %v, want nil", got)
	}
	if r.GetHistogram() == nil {
		t.Error("Histogram in HDR mode = nil, want non-nil")
	}

	// The zero-value StartRequest selects StatsMode_EXACT, reconfiguring the
	// same Control back to raw-sample storage.
	if _, err := ctrl.Start(gorums.ServerContext{}, &StartRequest{}); err != nil {
		t.Fatalf("Start(EXACT): %v", err)
	}
	ctrl.Stats().AddLatency(5 * time.Microsecond)
	r2, err := ctrl.Stop(gorums.ServerContext{}, &StopRequest{})
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := r2.GetLatencies(); len(got) != 1 {
		t.Errorf("Latencies after EXACT restart = %v, want one sample", got)
	}
	if r2.GetHistogram() != nil {
		t.Error("Histogram after EXACT restart != nil, want nil")
	}
}

// TestControlDoneWithoutPeers verifies that Done returns an error at once on a
// server without configured peers, and that DoneCount stays 0.
func TestControlDoneWithoutPeers(t *testing.T) {
	ctrl := NewControl()
	if _, err := ctrl.Done(gorumstest.ServerContext(t, 1), DoneRequest_builder{Barrier: 0, Round: 0}.Build()); err == nil {
		t.Error("Done without peers = nil error, want error")
	}
	if got := ctrl.DoneCount(); got != 0 {
		t.Errorf("DoneCount = %d, want 0", got)
	}
}

// TestControlPeerViewWithoutPeers verifies that PeerView returns an error on
// a server without configured peers.
func TestControlPeerViewWithoutPeers(t *testing.T) {
	if _, err := NewControl().PeerView(gorumstest.ServerContext(t, 1), &PeerViewRequest{}); err == nil {
		t.Error("PeerView without peers = nil error, want error")
	}
}

// TestControlDoneCountFinalBarrierOnly verifies that DoneCount counts only the
// peers that wait in the final barrier, the barrier with an empty next name:
// a peer that waits in a barrier before a benchmark still serves its peers.
func TestControlDoneCountFinalBarrierOnly(t *testing.T) {
	peers := meshPeers(meshServers(t, 3, nil, nil))
	ctx := gorumstest.Context(t, 10*time.Second)
	if err := peers[0].AwaitReady(ctx); err != nil {
		t.Fatalf("AwaitReady: %v", err)
	}
	for _, tc := range []struct {
		barrier uint32
		next    string
		want    int
	}{
		{barrier: 0, next: "A", want: 0},
		{barrier: 1, next: "", want: 2},
	} {
		barrierCtx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for _, p := range peers[1:] {
			wg.Go(func() { _ = p.Barrier(barrierCtx, tc.barrier, tc.next, 0) })
		}
		cfg := peers[0].Server().PeerConfig()
		arrived := func() bool { return len(peers[0].ctrl.missingDone(tc.barrier, 0, cfg)) == 1 }
		if !gorumstest.WaitUntil(t, 5*time.Second, arrived) {
			t.Errorf("barrier %d: the Done calls of nodes 2 and 3 did not reach node 1", tc.barrier)
		}
		if got := peers[0].Control().DoneCount(); got != tc.want {
			t.Errorf("barrier %d (next %q): DoneCount = %d, want %d", tc.barrier, tc.next, got, tc.want)
		}
		cancel()
		wg.Wait()
	}
}
