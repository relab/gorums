package ordering

import (
	"errors"
	"flag"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
)

// stressMode controls whether tests run in stress mode (time-based) or normal
// mode (iteration-based). Enable it with go test -stress.
var stressMode = flag.Bool("stress", false, "run the ordering tests for a fixed duration instead of a fixed number of iterations")

// testIterations is the number of iterations for ordering tests in normal mode.
const testIterations = 100

// stressDuration is the duration for stress tests when stressMode is true.
const stressDuration = 5 * time.Second

// iterations returns an iterator that yields sequential integers starting from 1.
// In normal mode, it yields testIterations values.
// In stress mode, it yields values for stressDuration.
func iterations() iter.Seq[int] {
	if *stressMode {
		return func(yield func(int) bool) {
			stopTime := time.Now().Add(stressDuration)
			for i := 1; time.Now().Before(stopTime); i++ {
				if !yield(i) {
					return
				}
			}
		}
	}
	return func(yield func(int) bool) {
		for i := range testIterations {
			if !yield(i + 1) {
				return
			}
		}
	}
}

type testSrv struct {
	sync.Mutex
	lastNum uint64
}

type blockingOrderSrv struct {
	firstStarted  chan struct{}
	secondStarted chan struct{}
	releaseFirst  chan struct{}
}

func newBlockingOrderSrv() *blockingOrderSrv {
	return &blockingOrderSrv{
		firstStarted:  make(chan struct{}),
		secondStarted: make(chan struct{}),
		releaseFirst:  make(chan struct{}),
	}
}

func (s *blockingOrderSrv) handle(req *Request) (*Response, error) {
	switch req.GetNum() {
	case 1:
		close(s.firstStarted)
		<-s.releaseFirst
	case 2:
		close(s.secondStarted)
	}
	return Response_builder{InOrder: true}.Build(), nil
}

func (s *blockingOrderSrv) QuorumCall(_ gorums.ServerContext, req *Request) (*Response, error) {
	return s.handle(req)
}

func (s *blockingOrderSrv) UnaryRPC(_ gorums.ServerContext, req *Request) (*Response, error) {
	return s.handle(req)
}

func (s *testSrv) isInOrder(num uint64) bool {
	s.Lock()
	defer s.Unlock()
	if num > s.lastNum {
		s.lastNum = num
		return true
	}
	return false
}

func (s *testSrv) QuorumCall(_ gorums.ServerContext, req *Request) (resp *Response, err error) {
	return Response_builder{
		InOrder: s.isInOrder(req.GetNum()),
	}.Build(), nil
}

func (s *testSrv) UnaryRPC(_ gorums.ServerContext, req *Request) (resp *Response, err error) {
	return Response_builder{
		InOrder: s.isInOrder(req.GetNum()),
	}.Build(), nil
}

// serverFn creates a new server with an independent testSrv instance.
// Each server needs its own testSrv to track ordering independently.
func serverFn(_ int) gorumstest.ServerIface {
	srv := gorums.NewServer()
	RegisterOrderingServer(srv, &testSrv{})
	return srv
}

func TestUnaryRPCOrdering(t *testing.T) {
	node := gorumstest.Node(t, serverFn)

	for i := range iterations() {
		resp, err := NewOrderingNodeClient(node).UnaryRPC(t.Context(), Request_builder{Num: uint64(i)}.Build())
		if err != nil {
			t.Fatalf("RPC error: %v", err)
		}
		if resp == nil {
			t.Fatal("Got nil response")
		}
		if !resp.GetInOrder() {
			t.Fatalf("Message received out of order.")
		}
	}
}

func TestQuorumCallOrdering(t *testing.T) {
	config := gorumstest.Config(t, 4, serverFn)
	client := NewOrderingClient(config)

	for i := range iterations() {
		// Wait for every reply and check that each server saw the request in order.
		responses := client.QuorumCall(t.Context(), Request_builder{Num: uint64(i)}.Build())
		replies := 0
		for reply := range responses.Results().IgnoreErrors() {
			replies++
			if !reply.Value.GetInOrder() {
				t.Fatalf("Message received out of order.")
			}
		}
		if replies < config.Size() {
			t.Fatalf("incomplete call: %d replies", replies)
		}
	}
}

func TestQuorumCallAsyncOrdering(t *testing.T) {
	client := NewOrderingClient(gorumstest.Config(t, 4, serverFn))

	// Wait for every replica between batches so even the slowest stream
	// has at most batchSize requests outstanding.
	const batchSize = 32
	var wg sync.WaitGroup
	for i := range iterations() {
		// Async sends the request before it returns, so the calls go out in
		// loop order although their replies are collected concurrently.
		responses := client.QuorumCall(t.Context(), Request_builder{Num: uint64(i)}.Build()).Async()
		wg.Go(func() {
			var replies int
			for reply := range responses.Results() {
				replies++
				if reply.Err != nil {
					t.Errorf("request %d to node %d: %v", i, reply.NodeID, reply.Err)
				} else if !reply.Value.GetInOrder() {
					t.Errorf("node %d received request %d out of order", reply.NodeID, i)
				}
			}
			if replies != responses.Size() {
				t.Errorf("request %d: got %d replies, want %d", i, replies, responses.Size())
			}
		})
		if i%batchSize == 0 {
			wg.Wait()
		}
	}
	wg.Wait()
}

func TestMixedOrdering(t *testing.T) {
	config := gorumstest.Config(t, 4, serverFn)
	client := NewOrderingClient(config)

	for i := range iterations() {
		// Wait for every reply and check that each server saw the request in order.
		responses := client.QuorumCall(t.Context(), Request_builder{Num: uint64(2*i - 1)}.Build())
		replies := 0
		for reply := range responses.Results().IgnoreErrors() {
			replies++
			if !reply.Value.GetInOrder() {
				t.Fatalf("Message received out of order.")
			}
		}
		if replies < config.Size() {
			t.Fatalf("incomplete call: %d replies", replies)
		}
		var wg sync.WaitGroup
		for _, node := range config.Nodes() {
			wg.Go(func() {
				resp, err := NewOrderingNodeClient(node).UnaryRPC(t.Context(), Request_builder{Num: uint64(2 * i)}.Build())
				if err != nil {
					t.Errorf("RPC error: %v", err)
					return
				}
				if resp == nil {
					t.Error("Got nil response")
				}
				if !resp.GetInOrder() {
					t.Errorf("Message received out of order.")
					return
				}
			})
		}
		wg.Wait()
	}
}

func TestDedupBackChannelOrdering(t *testing.T) {
	servers := gorumstest.LocalServers(t, 2, gorums.WithStreamDedup())
	handler := newBlockingOrderSrv()
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(handler.releaseFirst) }) }
	t.Cleanup(releaseFirst)
	RegisterOrderingServer(servers[0], handler)

	ctx := gorumstest.Context(t, 10*time.Second)
	for _, srv := range servers {
		if err := srv.WaitForPeers(ctx, srv.AllPeersConnected); err != nil {
			t.Fatalf("WaitForPeers: %v", err)
		}
	}

	target := gorumstest.PeerNode(t, servers[1].PeerConfig(), 1)
	if !target.IsShared() {
		t.Fatal("node 1 is not using the deduplicated stream")
	}

	call := func(num uint64, done chan<- error) {
		resp, err := NewOrderingNodeClient(target).UnaryRPC(ctx, Request_builder{Num: num}.Build())
		if err == nil && !resp.GetInOrder() {
			err = errors.New("handler reported an out-of-order request")
		}
		done <- err
	}
	firstDone := make(chan error, 1)
	secondDone := make(chan error, 1)
	go call(1, firstDone)
	select {
	case <-handler.firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first handler did not start")
	}

	go call(2, secondDone)
	select {
	case <-handler.secondStarted:
		t.Fatal("second handler started before first handler released")
	case <-time.After(50 * time.Millisecond):
	}

	releaseFirst()
	select {
	case <-handler.secondStarted:
	case <-time.After(time.Second):
		t.Fatal("second handler did not start after first handler released")
	}
	for i, done := range []<-chan error{firstDone, secondDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("call %d failed: %v", i+1, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("call %d did not complete", i+1)
		}
	}
}
