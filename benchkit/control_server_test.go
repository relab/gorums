package benchkit

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
	"github.com/relab/gorums/internal/testutils/mock"
	"github.com/relab/gorums/internal/testutils/mockcall"
	"github.com/relab/gorums/runtime/gorumsimpl"
	"google.golang.org/protobuf/proto"
	pb "google.golang.org/protobuf/types/known/wrapperspb"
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

// TestControlBarrierWithoutPeers verifies that Barrier returns an error at once
// on a server without configured peers, and that FinishedPeers stays 0.
func TestControlBarrierWithoutPeers(t *testing.T) {
	ctrl := NewControl()
	if _, err := ctrl.Barrier(gorumstest.ServerContext(t, 1), BarrierRequest_builder{Rounds: 1}.Build()); err == nil {
		t.Error("Barrier without peers = nil error, want error")
	}
	if got := ctrl.FinishedPeers(); got != 0 {
		t.Errorf("FinishedPeers = %d, want 0", got)
	}
}

// TestControlPeerViewWithoutPeers verifies that PeerView returns an error on
// a server without configured peers.
func TestControlPeerViewWithoutPeers(t *testing.T) {
	if _, err := NewControl().PeerView(gorumstest.ServerContext(t, 1), &PeerViewRequest{}); err == nil {
		t.Error("PeerView without peers = nil error, want error")
	}
}

// TestControlFinishedPeersFinalBarrierOnly verifies that FinishedPeers counts
// only the peers in the final barrier, the barrier after the last benchmark: a
// peer that waits in a barrier before a benchmark still serves its peers.
func TestControlFinishedPeersFinalBarrierOnly(t *testing.T) {
	peers := meshPeers(meshServers(t, 3, nil, nil))
	ctx := gorumstest.Context(t, 10*time.Second)
	if err := peers[0].AwaitReady(ctx); err != nil {
		t.Fatalf("AwaitReady: %v", err)
	}
	schedule := []string{"A"}
	for _, tc := range []struct {
		barrier uint32
		want    int
	}{
		{barrier: 0, want: 0}, // before benchmark A
		{barrier: 1, want: 2}, // the final barrier
	} {
		barrierCtx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for _, p := range peers[1:] {
			wg.Go(func() { _ = p.barrier(barrierCtx, barrierRequest(tc.barrier, schedule, 1)) })
		}
		cfg := peers[0].Server().PeerConfig()
		arrived := func() bool { return len(peers[0].ctrl.missingCallers(tc.barrier, 0, cfg)) == 1 }
		if !gorumstest.WaitUntil(t, 5*time.Second, arrived) {
			t.Errorf("barrier %d: the Barrier calls of nodes 2 and 3 did not reach node 1", tc.barrier)
		}
		if got := peers[0].Control().FinishedPeers(); got != tc.want {
			t.Errorf("barrier %d: FinishedPeers = %d, want %d", tc.barrier, got, tc.want)
		}
		cancel()
		wg.Wait()
	}
}

// TestControlBarrierAllocatesRoundsOnDemand verifies that the first call of a
// barrier allocates the state of its own round only, so a large round count
// costs memory only for the rounds that the peers reach.
func TestControlBarrierAllocatesRoundsOnDemand(t *testing.T) {
	const rounds = 1 << 16
	ctrl := NewControl()
	var barrier uint32
	allocs := testing.AllocsPerRun(10, func() {
		req := BarrierRequest_builder{Barrier: barrier, Rounds: rounds}.Build()
		if _, _, err := ctrl.join(req, 1, 2); err != nil {
			t.Fatalf("join: %v", err)
		}
		barrier++
	})
	if allocs > 100 {
		t.Errorf("the first call of a barrier with %d rounds made %.0f allocations, want at most 100", rounds, allocs)
	}
}

// TestControlMissingCallers verifies that missingCallers names the peers whose
// call for a round has not arrived, and that it names no peer for a barrier
// that a later barrier has replaced: the server holds no record of its calls.
func TestControlMissingCallers(t *testing.T) {
	cfg := meshServers(t, 2, nil, nil)[0].PeerConfig()
	ctrl := NewControl()
	join := func(barrier uint32, caller gorums.ID) {
		t.Helper()
		req := BarrierRequest_builder{Barrier: barrier, Rounds: 1}.Build()
		if _, _, err := ctrl.join(req, caller, cfg.Size()); err != nil {
			t.Fatalf("join(barrier %d, node %d): %v", barrier, caller, err)
		}
	}
	check := func(barrier uint32, want []ID) {
		t.Helper()
		if got := ctrl.missingCallers(barrier, 0, cfg); !slices.Equal(got, want) {
			t.Errorf("missingCallers(barrier %d) = %v, want %v", barrier, got, want)
		}
	}
	check(0, []ID{1, 2})
	join(0, 1)
	check(0, []ID{2})
	join(0, 2)
	check(0, nil)
	join(1, 1) // node 1 has left barrier 0; the server now holds barrier 1
	check(0, nil)
	check(1, []ID{2})
}

// TestControlJoinCopiesFirstRequest verifies that the barrier keeps its own
// copy of the first request: a change to that request, as a server
// interceptor can make, does not change what later calls must agree with.
func TestControlJoinCopiesFirstRequest(t *testing.T) {
	ctrl := NewControl()
	first := BarrierRequest_builder{Barrier: 0, Rounds: 2, Schedule: []string{"A"}}.Build()
	if _, _, err := ctrl.join(first, 1, 2); err != nil {
		t.Fatalf("join first call: %v", err)
	}
	first.SetRounds(0)
	first.SetSchedule(nil)
	second := BarrierRequest_builder{Barrier: 0, Round: 1, Rounds: 2, Schedule: []string{"A"}}.Build()
	if _, _, err := ctrl.join(second, 2, 2); err != nil {
		t.Errorf("join second call after the first request changed: %v", err)
	}
}

// TestControlTimingInterceptor verifies that the interceptor records a pair of
// series for each workload method, named by the lowercase method name, and
// skips control-plane calls. The two Test requests sleep one after the other,
// so one of them waits about one sleep in the receive queue.
func TestControlTimingInterceptor(t *testing.T) {
	const sleep = 30 * time.Millisecond
	ctrl := NewControl()
	ctrl.Reset(StatsMode_EXACT)
	node := gorumstest.Node(t, func(int) gorumstest.ServerIface {
		srv := gorums.NewServer(gorums.WithServerInterceptors(ctrl.TimingInterceptor))
		RegisterControlServer(srv, ctrl)
		srv.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
			time.Sleep(sleep)
			send(gorums.AsProto[*pb.StringValue](in))
			return nil
		})
		srv.RegisterHandler(mock.GetValueMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
			send(gorums.AsProto[*pb.Int32Value](in))
			return nil
		})
		return srv
	})
	ctx := gorumstest.Context(t, 5*time.Second)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { mockcall.RemoteCall(ctx, node, "x") })
	}
	wg.Wait()
	if _, err := gorumsimpl.RemoteCall[*pb.Int32Value, *pb.Int32Value](ctx, node, pb.Int32(1), mock.GetValueMethod); err != nil {
		t.Fatal(err)
	}
	if _, err := NewControlClient(gorums.Config{node}).ClockSync(ctx, &ClockSyncRequest{}).All(); err != nil {
		t.Fatal(err)
	}
	r := ctrl.Stats().GetResult()
	var names []string
	for _, m := range r.GetMetrics() {
		names = append(names, m.GetName())
	}
	wantNames := []string{"server_recv_queue_getvalue", "server_recv_queue_test", "server_work_getvalue", "server_work_test"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("metrics = %v, want %v", names, wantNames)
	}
	samples := func(name string, n int) []int64 {
		got := slices.Clone(metricByName(r, name).GetDistribution().GetSamples())
		slices.Sort(got)
		if len(got) != n {
			t.Fatalf("%s has %d samples, want %d", name, len(got), n)
		}
		return got
	}
	for _, w := range samples("server_work_test", 2) {
		if w < sleep.Nanoseconds() {
			t.Errorf("server_work_test = %v, want at least %v", time.Duration(w), sleep)
		}
	}
	if w := samples("server_work_getvalue", 1)[0]; w >= sleep.Nanoseconds() {
		t.Errorf("server_work_getvalue = %v, want less than %v", time.Duration(w), sleep)
	}
	samples("server_recv_queue_getvalue", 1)
	recv := samples("server_recv_queue_test", 2)
	if recv[0] >= sleep.Nanoseconds()/2 || recv[1] < sleep.Nanoseconds()*2/3 {
		t.Errorf("server_recv_queue_test = %v, want one short wait and one of about %v", recv, sleep)
	}
}
