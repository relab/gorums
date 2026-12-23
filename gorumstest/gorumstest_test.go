package gorumstest_test

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
	"github.com/relab/gorums/internal/testutils/mock"
	"github.com/relab/gorums/internal/testutils/servers"
	"golang.org/x/exp/collection/set"
	"google.golang.org/grpc/metadata"
	pb "google.golang.org/protobuf/types/known/wrapperspb"
)

// fatalRecorder is a [testing.TB] that records Fatalf instead of stopping
// the test, so a test can check that a helper fails the test.
type fatalRecorder struct {
	testing.TB
	msg string
}

func (*fatalRecorder) Helper() {}

func (f *fatalRecorder) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
}

// TestGorumstestPeerNode verifies that PeerNode returns the node with the
// given ID, and fails the test when no such node exists.
func TestGorumstestPeerNode(t *testing.T) {
	cfg := gorumstest.Config(t, 3, nil)
	for _, id := range cfg.NodeIDs() {
		if got := gorumstest.PeerNode(t, cfg, id); got.ID() != id {
			t.Errorf("PeerNode(cfg, %d).ID() = %d, want %d", id, got.ID(), id)
		}
	}

	rec := &fatalRecorder{TB: t}
	if got := gorumstest.PeerNode(rec, cfg, 4); got != nil {
		t.Errorf("PeerNode(cfg, 4) = node %d, want nil", got.ID())
	}
	if rec.msg == "" {
		t.Error("PeerNode(cfg, 4) did not fail the test")
	}
}

// TestGorumstestSkipIntegration verifies that SkipIntegration skips the test
// under the integration build tag and returns in the default build.
func TestGorumstestSkipIntegration(t *testing.T) {
	ran := false
	t.Run("Sub", func(t *testing.T) {
		gorumstest.SkipIntegration(t)
		ran = true
	})
	if want := !servers.Integration; ran != want {
		t.Errorf("test ran = %v, want %v", ran, want)
	}
}

func TestGorumstestCollect(t *testing.T) {
	tests := []struct {
		name  string
		send  []int
		want  int
		close bool
		got   []int
	}{
		{
			name:  "ClosedShort",
			send:  []int{1, 2},
			want:  3,
			close: true,
			got:   []int{1, 2},
		},
		{
			name:  "ClosedExact",
			send:  []int{1, 2},
			want:  2,
			close: true,
			got:   []int{1, 2},
		},
		{
			name:  "OpenExact",
			send:  []int{1, 2},
			want:  2,
			close: false,
			got:   []int{1, 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch := make(chan int, len(tt.send))
			for _, v := range tt.send {
				ch <- v
			}
			if tt.close {
				close(ch)
			}
			got := gorumstest.Collect(t, time.Second, tt.want, ch)
			if !slices.Equal(got, tt.got) {
				t.Errorf("Collect() = %v, want %v", got, tt.got)
			}
		})
	}
}

// TestGorumstestListenFunc verifies that servers on listeners from ListenFunc
// are reachable with DialOptions.
func TestGorumstestListenFunc(t *testing.T) {
	const n = 3
	srvs, stop, err := gorums.NewLocalServers(n,
		gorums.WithLocalListeners(gorumstest.ListenFunc(t)),
		gorums.WithLocalOptions(gorumstest.DialOptions(t)),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	addrs := set.Set[string]{}
	for _, srv := range srvs {
		addrs.Insert(srv.Addr())
		go srv.ListenAndServe()
	}
	if len(addrs) != n {
		t.Errorf("listeners have %d distinct addresses; want %d", len(addrs), n)
	}
	gorumstest.WaitForPeers(t, srvs)
}

// TestGorumstestListenFuncClosesListener verifies that a listener from
// ListenFunc is closed when its test finishes.
func TestGorumstestListenFuncClosesListener(t *testing.T) {
	var lis net.Listener
	t.Run("Sub", func(t *testing.T) {
		var err error
		if lis, err = gorumstest.ListenFunc(t)(); err != nil {
			t.Fatal(err)
		}
	})
	errs := make(chan error, 1)
	go func() {
		_, err := lis.Accept()
		errs <- err
	}()
	if got := gorumstest.Collect(t, time.Second, 1, errs); len(got) != 1 || got[0] == nil {
		_ = lis.Close()
		t.Errorf("Accept after the test finished = %v; want one error from a closed listener", got)
	}
}

// linuxEphemeralStart is the lower bound of the default ephemeral port range
// on Linux. The macOS and IANA ranges start higher, at 49152, so a port below
// this value is outside every one of those ranges.
const linuxEphemeralStart = 32768

func TestGorumstestUnreachableConfigSentinelOutsideEphemeralRange(t *testing.T) {
	cfg := gorumstest.UnreachableConfig(t)
	nodes := cfg.Nodes()
	if len(nodes) != 1 {
		t.Fatalf("Nodes() = %d nodes, want 1", len(nodes))
	}
	host, portStr, err := net.SplitHostPort(nodes[0].Address())
	if err != nil {
		t.Fatalf("Address() = %q: %v", nodes[0].Address(), err)
	}
	if host != "127.0.0.1" {
		t.Errorf("sentinel host = %q, want 127.0.0.1", host)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("sentinel port %q: %v", portStr, err)
	}
	if port == 0 || port >= linuxEphemeralStart {
		t.Errorf("sentinel port %d is inside an ephemeral range", port)
	}
}

// TestGorumstestServerContext verifies that ServerContext returns a context
// that reports the requested sender ID and carries the test's context.
func TestGorumstestServerContext(t *testing.T) {
	tests := []struct {
		name     string
		senderID gorums.ID
	}{
		{name: "regular client", senderID: 0},
		{name: "peer", senderID: 1},
		{name: "large ID", senderID: 4000000000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := gorumstest.ServerContext(t, tt.senderID)
			if got := ctx.SenderID(); got != tt.senderID {
				t.Errorf("SenderID() = %d, want %d", got, tt.senderID)
			}
			if ctx.Context == nil {
				t.Fatal("ServerContext().Context is nil, want the test's context")
			}
			if err := ctx.Err(); err != nil {
				t.Errorf("ctx.Err() = %v, want nil while the test runs", err)
			}
		})
	}
}

// TestGorumstestRequest checks that Request returns the method, message, payload,
// and metadata that a client sends in a call.
func TestGorumstestRequest(t *testing.T) {
	ctx := metadata.AppendToOutgoingContext(t.Context(), "k", "v")
	msg := pb.String("x")
	req := gorumstest.Request(t, ctx, mock.TestMethod, msg)
	if got := req.GetMethod(); got != mock.TestMethod {
		t.Errorf("method = %q, want %q", got, mock.TestMethod)
	}
	if req.Proto != msg {
		t.Errorf("Proto = %v, want the message passed in", req.Proto)
	}
	if len(req.GetPayload()) == 0 {
		t.Error("payload is empty, want the marshaled message")
	}
	entries := req.GetEntry()
	if len(entries) != 1 || entries[0].GetKey() != "k" || entries[0].GetValue() != "v" {
		t.Errorf("metadata entries = %v, want one entry k=v", entries)
	}
}
