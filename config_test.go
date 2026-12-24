package gorums_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
	"github.com/relab/gorums/gorumstest/certs"
	"github.com/relab/gorums/internal/testutils/mock"
	"github.com/relab/gorums/internal/testutils/mockcall"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

var (
	nodeList = []string{"127.0.0.1:9081", "127.0.0.1:9082", "127.0.0.1:9083"}
	nodeMap  = map[uint32]mock.NodeAddr{
		1: "127.0.0.1:9081",
		2: "127.0.0.1:9082",
		3: "127.0.0.1:9083",
		4: "127.0.0.1:9084",
	}
)

func TestNewConfig(t *testing.T) {
	tests := []struct {
		name     string
		nodes    gorums.NodeSource
		wantSize int
		wantErr  string
	}{
		{
			name:     "NodeList/Success",
			nodes:    gorums.NodeList(nodeList),
			wantSize: len(nodeList),
		},
		{
			name:     "NodeMap/Success",
			nodes:    gorums.NodeMap(nodeMap),
			wantSize: len(nodeMap),
		},
		{
			name:    "NodeList/Reject/EmptyNodeList",
			nodes:   gorums.NodeList([]string{}),
			wantErr: "gorums: missing required node addresses",
		},
		{
			name:    "NodeMap/Reject/EmptyNodeMap",
			nodes:   gorums.NodeMap(map[uint32]mock.NodeAddr{}),
			wantErr: "gorums: missing required node map",
		},
		{
			name: "NodeMap/Reject/ZeroID",
			nodes: gorums.NodeMap(map[uint32]mock.NodeAddr{
				0: "127.0.0.1:9080", // ID 0 should be rejected
				1: "127.0.0.1:9081",
			}),
			wantErr: "gorums: node 0 is reserved",
		},
		{
			name: "NodeMap/Reject/DuplicateAddress",
			nodes: gorums.NodeMap(map[uint32]mock.NodeAddr{
				1: "127.0.0.1:9081",
				2: "127.0.0.1:9081", // Duplicate address
			}),
			wantErr: `gorums: address "127.0.0.1:9081" already in use by node 1`,
		},
		{
			name: "NodeList/Reject/DuplicateAddress",
			nodes: gorums.NodeList([]string{
				"127.0.0.1:9081",
				"127.0.0.1:9081", // Duplicate address
			}),
			wantErr: `gorums: address "127.0.0.1:9081" already in use by node 1`,
		},
		{
			name: "NodeMap/Reject/ResolvedDuplicateAddress",
			nodes: gorums.NodeMap(map[uint32]mock.NodeAddr{
				1: "localhost:9081",
				2: "127.0.0.1:9081", // Same resolved address
			}),
			wantErr: `gorums: address "127.0.0.1:9081" already in use by node 1`,
		},
		{
			name: "NodeList/Reject/ResolvedDuplicateAddress",
			nodes: gorums.NodeList([]string{
				"localhost:9081",
				"127.0.0.1:9081", // Same resolved address
			}),
			wantErr: `gorums: address "127.0.0.1:9081" already in use by node 1`,
		},
		{
			name: "NodeList/Reject/DuplicateTarget",
			nodes: gorums.NodeList([]string{
				"unix:///run/node1.sock",
				"unix:///run/node1.sock", // Duplicate target
			}),
			wantErr: `gorums: address "unix:///run/node1.sock" already in use by node 1`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, closeFn, err := gorums.NewConfig(tt.nodes, gorumstest.InsecureDialOptions(t))
			if err == nil {
				t.Cleanup(closeFn)
			}
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("Error = nil, want %q", tt.wantErr)
				}
				if err.Error() != tt.wantErr {
					t.Errorf("Error = %q, want %q", err.Error(), tt.wantErr)
				}
				if cfg != nil || closeFn != nil {
					t.Errorf("NewConfig() on error = %v, %p; want nil, nil", cfg.NodeIDs(), closeFn)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Size() != tt.wantSize {
				t.Errorf("cfg.Size() = %d, want %d", cfg.Size(), tt.wantSize)
			}
		})
	}
}

// TestNewConfigWithBackChannel verifies that NewConfig accepts a handler-only
// back-channel server and rejects a nil server or a server configured with
// WithPeers.
func TestNewConfigWithBackChannel(t *testing.T) {
	tests := []struct {
		name    string
		srv     func(t *testing.T) *gorums.Server
		wantErr string
	}{
		{
			name: "Accept/HandlerOnlyServer",
			srv:  func(*testing.T) *gorums.Server { return gorums.NewServer() },
		},
		{
			name:    "Reject/NilServer",
			srv:     func(*testing.T) *gorums.Server { return nil },
			wantErr: "gorums: WithBackChannel requires a non-nil server",
		},
		{
			name: "Reject/PeerServer",
			srv: func(t *testing.T) *gorums.Server {
				return gorums.NewServer(gorums.WithPeers(
					nodeList[0], gorums.NodeList(nodeList), gorumstest.InsecureDialOptions(t),
				))
			},
			wantErr: "gorums: WithBackChannel server must not be configured with WithPeers",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := tt.srv(t)
			if srv != nil {
				t.Cleanup(srv.Stop)
			}
			cfg, closeFn, err := gorums.NewConfig(
				gorums.NodeList(nodeList),
				gorums.WithBackChannel(srv),
				gorumstest.InsecureDialOptions(t),
			)
			if err == nil {
				t.Cleanup(closeFn)
			}
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("Error = nil, want %q", tt.wantErr)
				}
				if err.Error() != tt.wantErr {
					t.Errorf("Error = %q, want %q", err.Error(), tt.wantErr)
				}
				if cfg != nil || closeFn != nil {
					t.Errorf("NewConfig() on error = %v, %p; want nil, nil", cfg.NodeIDs(), closeFn)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Size() != len(nodeList) {
				t.Errorf("cfg.Size() = %d, want %d", cfg.Size(), len(nodeList))
			}
		})
	}
}

func TestEmptyConfiguration(t *testing.T) {
	var empty gorums.Config
	populated := gorumstest.UnreachableConfig(t, nodeList...)

	t.Run("ExtendReturnsError", func(t *testing.T) {
		got, err := empty.Extend(nil)
		if err == nil {
			t.Fatal("empty.Extend(nil) error = nil, want non-nil")
		}
		wantErr := "gorums: cannot extend empty configuration"
		if err.Error() != wantErr {
			t.Fatalf("empty.Extend(nil) error = %q, want %q", err.Error(), wantErr)
		}
		if got != nil {
			t.Fatalf("empty.Extend(nil) cfg = %v, want nil", got)
		}
	})

	t.Run("NodeIDsEmpty", func(t *testing.T) {
		got := empty.NodeIDs()
		if len(got) != 0 {
			t.Fatalf("len(empty.NodeIDs()) = %d, want 0", len(got))
		}
		if got == nil {
			t.Fatal("empty.NodeIDs() = nil, want empty slice")
		}
	})

	t.Run("NodesNil", func(t *testing.T) {
		if got := empty.Nodes(); got != nil {
			t.Fatalf("empty.Nodes() = %v, want nil", got)
		}
	})

	t.Run("SizeZero", func(t *testing.T) {
		if got := empty.Size(); got != 0 {
			t.Fatalf("empty.Size() = %d, want 0", got)
		}
	})

	t.Run("Equal", func(t *testing.T) {
		var otherEmpty gorums.Config
		if !empty.Equal(otherEmpty) {
			t.Fatal("empty.Equal(otherEmpty) = false, want true")
		}
		if empty.Equal(populated) {
			t.Fatal("empty.Equal(populated) = true, want false")
		}
	})

	t.Run("ContainsFalse", func(t *testing.T) {
		if empty.Contains(1) {
			t.Fatal("empty.Contains(1) = true, want false")
		}
	})

	t.Run("AddNil", func(t *testing.T) {
		if got := empty.Add(1, 2, 3); got != nil {
			t.Fatalf("empty.Add(...) = %v, want nil", got)
		}
	})

	t.Run("UnionWithEmptyNil", func(t *testing.T) {
		var otherEmpty gorums.Config
		if got := empty.Union(otherEmpty); got != nil {
			t.Fatalf("empty.Union(otherEmpty) = %v, want nil", got)
		}
	})

	t.Run("UnionWithNonEmptyClonesOther", func(t *testing.T) {
		got := empty.Union(populated)
		if !got.Equal(populated) {
			t.Fatal("empty.Union(populated) != populated")
		}
		gotNodes := got.Nodes()
		populatedNodes := populated.Nodes()
		if len(gotNodes) == 0 {
			t.Fatal("empty.Union(populated) returned empty configuration")
		}
		if &gotNodes[0] == &populatedNodes[0] {
			t.Fatal("empty.Union(populated) shares backing array with populated")
		}
	})

	t.Run("RemoveNil", func(t *testing.T) {
		if got := empty.Remove(1, 2, 3); got != nil {
			t.Fatalf("empty.Remove(...) = %v, want nil", got)
		}
	})

	t.Run("DifferenceNil", func(t *testing.T) {
		if got := empty.Difference(populated); got != nil {
			t.Fatalf("empty.Difference(populated) = %v, want nil", got)
		}
	})

	t.Run("WithoutErrorsNil", func(t *testing.T) {
		qcErr := gorumstest.QuorumCallError(map[uint32]error{1: errors.New("boom")})
		if got := empty.WithoutErrors(qcErr); got != nil {
			t.Fatalf("empty.WithoutErrors(...) = %v, want nil", got)
		}
	})
}

// assertPanic fails the test unless fn panics with a message that starts
// with wantPrefix.
func assertPanic(t *testing.T, wantPrefix string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic %q, got no panic", wantPrefix)
		}
		if got := fmt.Sprint(r); !strings.HasPrefix(got, wantPrefix) {
			t.Fatalf("panic = %q, want prefix %q", got, wantPrefix)
		}
	}()
	fn()
}

func TestConfigExtend(t *testing.T) {
	initialNodes := gorums.NodeList(nodeList[:2]) // {1,2}

	tests := []struct {
		name         string
		initialNodes gorums.NodeSource
		extendNodes  gorums.NodeSource
		wantSize     int
		wantErr      string
	}{
		{
			name:         "WithNil/Success",
			initialNodes: initialNodes,
			extendNodes:  nil,
			wantSize:     2,
		},
		{
			name:         "NodeList/Success",
			initialNodes: initialNodes,
			extendNodes:  gorums.NodeList(nodeList[2:]),
			wantSize:     len(nodeList),
		},
		{
			name:         "NodeMap/Success",
			initialNodes: initialNodes,
			extendNodes: gorums.NodeMap(map[uint32]mock.NodeAddr{
				10: "127.0.0.1:9090",
				11: "127.0.0.1:9091",
			}),
			wantSize: 4, // 2 initial + 2 new
		},
		{
			name:         "NodeMap/Reject/ZeroID",
			initialNodes: initialNodes,
			extendNodes: gorums.NodeMap(map[uint32]mock.NodeAddr{
				0: "127.0.0.1:9090", // ID 0 should be rejected
			}),
			wantErr: "gorums: node 0 is reserved",
		},
		{
			name:         "NodeMap/Reject/IDConflict",
			initialNodes: initialNodes,
			extendNodes: gorums.NodeMap(map[uint32]mock.NodeAddr{
				2: "127.0.0.1:9090", // ID 2 already exists, rejected
			}),
			wantErr: `gorums: node 2 already in use by "127.0.0.1:9082"`,
		},
		{
			name:         "NodeMap/Reject/AddressConflict",
			initialNodes: initialNodes,
			extendNodes: gorums.NodeMap(map[uint32]mock.NodeAddr{
				3: "127.0.0.1:9081", // Same address as ID 1
			}),
			wantErr: `gorums: address "127.0.0.1:9081" already in use by node 1`,
		},
		{
			name:         "NodeMap/Reject/ResolvedAddressConflict",
			initialNodes: initialNodes,
			extendNodes: gorums.NodeMap(map[uint32]mock.NodeAddr{
				3: "localhost:9081", // Resolves to same as existing node 1
			}),
			wantErr: `gorums: address "127.0.0.1:9081" already in use by node 1`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, closeFn, err := gorums.NewConfig(tt.initialNodes, gorumstest.InsecureDialOptions(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeFn)

			c2, err := c.Extend(tt.extendNodes)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("Error = nil, want %q", tt.wantErr)
				}
				if err.Error() != tt.wantErr {
					t.Errorf("Error = %q, want %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c2.Size() != tt.wantSize {
				t.Errorf("c2.Size() = %d, want %d", c2.Size(), tt.wantSize)
			}
		})
	}
}

// TestConfigExtendKeepsIDs verifies that a node keeps its ID for the life of
// the connection pool. Extend numbers the addresses of a NodeList after the
// highest ID in the pool, also an address that sorts between existing ones,
// and the pool keeps a node that Remove dropped, so its ID is not reused.
func TestConfigExtendKeepsIDs(t *testing.T) {
	c, closeFn, err := gorums.NewConfig(gorums.NodeList([]string{"127.0.0.1:9083", "127.0.0.1:9081"}), gorumstest.InsecureDialOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFn)

	c2, err := c.Remove(2).Extend(gorums.NodeList([]string{"127.0.0.1:9082"}))
	if err != nil {
		t.Fatal(err)
	}
	want := map[gorums.ID]string{1: "127.0.0.1:9081", 3: "127.0.0.1:9082"}
	if got := c2.NodeIDs(); !slices.Equal(got, []gorums.ID{1, 3}) {
		t.Fatalf("NodeIDs() = %v, want [1 3]", got)
	}
	for id, addr := range want {
		if got := c2.Node(id).Address(); got != addr {
			t.Errorf("node %d address = %q, want %q", id, got, addr)
		}
	}
	if got := c.Node(2).Address(); got != "127.0.0.1:9083" {
		t.Errorf("node 2 address = %q after Extend, want %q", got, "127.0.0.1:9083")
	}
}

func TestConfigExtendConcurrent(t *testing.T) {
	addrs := gorumstest.Servers(t, 6, func(_ int) gorumstest.ServerIface { return gorums.NewServer() })

	// Create base configuration so that concurrent Extend operations share the
	// same node registry.
	cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs[0:1]), gorumstest.DialOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFn)

	// Create multiple node maps to extend with, each containing a unique new node.
	// These maps will be used concurrently to verify that Extend can safely mutate
	// the shared node registry under concurrent use (race-free configuration creation).
	nodeMaps := []map[uint32]mock.NodeAddr{
		{2: mock.NodeAddr(addrs[1])},
		{3: mock.NodeAddr(addrs[2])},
		{4: mock.NodeAddr(addrs[3])},
		{5: mock.NodeAddr(addrs[4])},
		{6: mock.NodeAddr(addrs[5])},
	}

	errCh := make(chan error, len(nodeMaps))
	var wg sync.WaitGroup
	for i := range nodeMaps {
		wg.Go(func() {
			// Exercise concurrent configuration creation against the same node registry.
			c, err := cfg.Extend(gorums.NodeMap(nodeMaps[i]))
			if err != nil {
				errCh <- err
				return
			}
			if c.Size() != 2 {
				errCh <- fmt.Errorf("c.Size() = %d, want 2", c.Size())
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

// TestConfigClose verifies that the close function returned by NewConfig
// closes every node in the pool, including nodes that Extend added, that it is
// idempotent and safe for concurrent use, and that it leaves no live node
// behind when Extend runs after or concurrently with it.
func TestConfigClose(t *testing.T) {
	call := func(t *testing.T, node *gorums.Node) error {
		t.Helper()
		ctx := gorumstest.Context(t, 5*time.Second)
		_, err := mockcall.RemoteCall(ctx, node, "x")
		return err
	}
	wantClosed := func(t *testing.T, node *gorums.Node) {
		t.Helper()
		err := call(t, node)
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "node closed") {
			t.Errorf("call on node %d after close: err = %v, want Unavailable node closed", node.ID(), err)
		}
	}

	t.Run("ClosesExtendedNodes", func(t *testing.T) {
		addrs := gorumstest.Servers(t, 2, nil)
		cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs[:1]), gorumstest.DialOptions(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeFn)
		ext, err := cfg.Extend(gorums.NodeList(addrs[1:]))
		if err != nil {
			t.Fatal(err)
		}
		for _, node := range ext {
			if err := call(t, node); err != nil {
				t.Fatalf("call on node %d before close: %v", node.ID(), err)
			}
		}
		closeFn()
		for _, node := range ext {
			wantClosed(t, node)
		}
	})

	t.Run("Idempotent", func(t *testing.T) {
		addrs := gorumstest.Servers(t, 1, nil)
		cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs), gorumstest.DialOptions(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeFn)
		node := cfg.Nodes()[0]
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				closeFn()
				// Every call returns only after the nodes are closed.
				wantClosed(t, node)
			})
		}
		wg.Wait()
	})

	t.Run("ExtendAfterClose", func(t *testing.T) {
		addrs := gorumstest.Servers(t, 2, nil)
		tests := []struct {
			name  string
			nodes gorums.NodeSource
		}{
			{name: "NewNode", nodes: gorums.NodeList(addrs[1:])},
			{name: "ExistingNode", nodes: gorums.NodeMap(map[uint32]mock.NodeAddr{1: mock.NodeAddr(addrs[0])})},
			{name: "NilNodeSource", nodes: nil},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs[:1]), gorumstest.DialOptions(t))
				if err != nil {
					t.Fatal(err)
				}
				closeFn()

				ext, err := cfg.Extend(tt.nodes)
				if err == nil {
					t.Fatalf("cfg.Extend() after close = %v, nil; want error", ext.NodeIDs())
				}
				if ext != nil {
					t.Errorf("cfg.Extend() after close = %v, want nil configuration", ext.NodeIDs())
				}
			})
		}
	})

	t.Run("NewConfigError", func(t *testing.T) {
		addrs := gorumstest.Servers(t, 1, nil)
		// NewConfig builds node 1 before it rejects the duplicate address, so
		// it must close node 1 itself; goleak checks that at cleanup.
		cfg, closeFn, err := gorums.NewConfig(gorums.NodeList([]string{addrs[0], addrs[0]}), gorumstest.DialOptions(t))
		if err == nil {
			closeFn()
			t.Fatalf("NewConfig() with a duplicate address = %v, nil; want error", cfg.NodeIDs())
		}
		if cfg != nil || closeFn != nil {
			t.Errorf("NewConfig() on error = %v, %p; want nil, nil", cfg.NodeIDs(), closeFn)
		}
	})

	t.Run("ConcurrentExtend", func(t *testing.T) {
		addrs := gorumstest.Servers(t, 2, nil)
		for range 10 {
			cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs[:1]), gorumstest.DialOptions(t))
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			wg.Go(closeFn)
			wg.Go(func() {
				// Extend either joins the pool before close takes its snapshot
				// and is closed with it, or it fails. Neither outcome may leave
				// a live node behind; goleak checks that at cleanup.
				_, _ = cfg.Extend(gorums.NodeList(addrs[1:]))
			})
			wg.Wait()
		}
	})
}

func TestConfigAdd(t *testing.T) {
	c1 := gorumstest.UnreachableConfig(t, nodeList...) // c1 = {1, 2, 3}
	if c1.Size() != len(nodeList) {
		t.Errorf("c1.Size() = %d, want %d", c1.Size(), len(nodeList))
	}

	// Add existing c1 IDs (should return same configuration)
	nodeIDs := c1.NodeIDs()
	c2 := c1.Add(nodeIDs...) // c2 = {1, 2, 3}
	if c2.Size() != len(nodeList) {
		t.Errorf("c2.Size() = %d, want %d", c2.Size(), len(nodeList))
	}
	if !c1.Equal(c2) {
		t.Errorf("c1.Equal(c2) = false, want true")
	}

	// Add non-existent ID (should be ignored)
	c3 := c1.Add(999) // c3 = {1, 2, 3}
	if c3.Size() != len(nodeList) {
		t.Errorf("c3.Size() = %d, want %d", c3.Size(), len(nodeList))
	}
}

func TestConfigUnion(t *testing.T) {
	c1 := gorumstest.UnreachableConfig(t, nodeList...) // c1 = {1, 2, 3}

	// Add newNodes to c1 using Extend (gets IDs 4, 5)
	newNodes := []string{"127.0.0.1:9084", "127.0.0.1:9085"}
	c3, err := c1.Extend(gorums.NodeList(newNodes)) // c3 = {1, 2, 3, 4, 5}
	if err != nil {
		t.Fatal(err)
	}
	if c3.Size() != len(nodeList)+len(newNodes) {
		t.Errorf("c3.Size() = %d, want %d", c3.Size(), len(nodeList)+len(newNodes))
	}

	// Create c2 as a subset of c1 (first two nodes)
	c2 := c1.Remove(c1[2].ID()) // c2 = {1, 2}
	if c2.Size() != 2 {
		t.Errorf("c2.Size() = %d, want 2", c2.Size())
	}

	// Union c1 with c2 should equal c1 (since c2 is a subset)
	c4 := c1.Union(c2) // c4 = {1, 2, 3}
	if c4.Size() != c1.Size() {
		t.Errorf("c4.Size() = %d, want %d", c4.Size(), c1.Size())
	}
	if !c1.Equal(c4) {
		t.Errorf("c1.Equal(c4) = false, want true")
	}

	// Union c2 with c3 should include all 5 nodes
	c5 := c2.Union(c3)          // c5 = {1, 2, 3, 4, 5}
	if c5.Size() != c3.Size() { // c3 already has IDs 1,2,3,4,5
		t.Errorf("c5.Size() = %d, want %d", c5.Size(), c3.Size())
	}
	if !c5.Equal(c3) {
		t.Errorf("c5.Equal(c3) = false, want true")
	}
}

func TestConfigRemove(t *testing.T) {
	c1 := gorumstest.UnreachableConfig(t, nodeList...) // c1 = {1, 2, 3}

	// Remove one node using Remove
	c2 := c1.Remove(c1[0].ID()) // c2 = {2, 3}
	if c2.Size() != c1.Size()-1 {
		t.Errorf("c2.Size() = %d, want %d", c2.Size(), c1.Size()-1)
	}
}

func TestConfigDifference(t *testing.T) {
	c1 := gorumstest.UnreachableConfig(t, nodeList...) // c1 = {1, 2, 3}

	newNodes := []string{"127.0.0.1:9084", "127.0.0.1:9085"}
	c3, err := c1.Extend(gorums.NodeList(newNodes)) // c3 = {1, 2, 3, 4, 5}
	if err != nil {
		t.Fatal(err)
	}

	// c4 = c3 - c1 (should be just the new nodes)
	c4 := c3.Difference(c1) // c4 = {4, 5}
	if c4.Size() != c3.Size()-c1.Size() {
		t.Errorf("c4.Size() = %d, want %d", c4.Size(), c3.Size()-c1.Size())
	}
}

func TestConfigAddDuplicateIDs(t *testing.T) {
	c2 := gorumstest.UnreachableConfig(t, nodeList...) // c2 = {1, 2, 3}
	// Create c1 by removing node 3
	c1 := c2.Remove(3) // c1 = {1, 2}

	// Test Add with the same ID passed multiple times
	// c1 = {1, 2}, we add ID 3 three times - should result in {1, 2, 3} not {1, 2, 3, 3, 3}
	c3 := c1.Add(3, 3, 3)
	if c3.Size() != 3 {
		t.Errorf("c3.Size() = %d, want 3 (duplicates should be ignored)", c3.Size())
	}

	// Verify c2 and c3 have the same IDs
	if !c2.Equal(c3) {
		t.Errorf("c2.Equal(c3) = false, want true")
	}
}

func TestConfigUnionDuplicateNodes(t *testing.T) {
	c1 := gorumstest.UnreachableConfig(t, nodeList...) // c1 = {1, 2, 3}

	// Create subset configurations
	c2 := c1.Remove(2, 3) // c2 = {1}
	c3 := c1.Remove(2, 3) // c3 = {1}

	// Union c2 with c3 - since both contain only node 1, result should be {1}
	c4 := c2.Union(c3)
	if c4.Size() != 1 {
		t.Errorf("c4.Size() = %d, want 1", c4.Size())
	}

	// Test Union with overlapping nodes
	c5 := c1.Remove(3) // c5 = {1, 2}
	c6 := c1.Remove(1) // c6 = {2, 3}

	// Union should give {1, 2, 3} - no duplicates
	c7 := c5.Union(c6)
	if c7.Size() != 3 {
		t.Errorf("c7.Size() = %d, want 3", c7.Size())
	}
}

func TestConfigImmutability(t *testing.T) {
	c1 := gorumstest.UnreachableConfig(t, nodeList...) // c1 = {1, 2, 3}

	// Test Union with empty returns a clone, not the original
	var emptyConfig gorums.Config
	c2 := c1.Union(emptyConfig)
	if !c1.Equal(c2) {
		t.Errorf("c1.Equal(c2) = false, want true")
	}

	// Check that the slices don't share the same backing array
	c1Slice := c1.Nodes()
	c2Slice := c2.Nodes()
	if &c1Slice[0] == &c2Slice[0] {
		t.Error("Union(empty) returns same backing array - violates immutability")
	}

	// Test Extend with nil opt returns a clone, not the original
	c3, err := c1.Extend(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !c1.Equal(c3) {
		t.Errorf("c1.Equal(c3) = false, want true")
	}

	// Check that the slices don't share the same backing array
	c3Slice := c3.Nodes()
	if &c1Slice[0] == &c3Slice[0] {
		t.Error("Extend(nil) returns same backing array - violates immutability")
	}
}

func TestConfigWithoutErrors(t *testing.T) {
	cfg, closeFn, err := gorums.NewConfig(gorums.NodeMap(nodeMap), gorumstest.InsecureDialOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFn)

	timeoutErr := errors.New("timeout")
	connRefusedErr := errors.New("connection refused")
	otherErr := errors.New("other error")
	differentErr := errors.New("different error")

	tests := []struct {
		name         string
		qcErr        gorums.QuorumCallError
		errorTypes   []error
		wantExcluded []uint32
	}{
		{
			name:         "ExcludeAllFailedNodes",
			qcErr:        gorumstest.QuorumCallError(map[uint32]error{1: timeoutErr, 2: connRefusedErr}),
			errorTypes:   nil,
			wantExcluded: []uint32{1, 2},
		},
		{
			name:         "ExcludeNodesWithSpecificError",
			qcErr:        gorumstest.QuorumCallError(map[uint32]error{1: timeoutErr, 2: connRefusedErr, 3: otherErr}),
			errorTypes:   []error{timeoutErr},
			wantExcluded: []uint32{1},
		},
		{
			name:         "ExcludeNodesWithMultipleErrorTypes",
			qcErr:        gorumstest.QuorumCallError(map[uint32]error{1: timeoutErr, 2: connRefusedErr, 3: otherErr}),
			errorTypes:   []error{timeoutErr, connRefusedErr},
			wantExcluded: []uint32{1, 2},
		},
		{
			name:         "NoMatchingErrors",
			qcErr:        gorumstest.QuorumCallError(map[uint32]error{1: timeoutErr, 2: connRefusedErr}),
			errorTypes:   []error{differentErr},
			wantExcluded: []uint32{},
		},
		{
			name:         "EmptyErrors",
			qcErr:        gorumstest.QuorumCallError(map[uint32]error{}),
			errorTypes:   nil,
			wantExcluded: []uint32{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newCfg := cfg.WithoutErrors(tt.qcErr, tt.errorTypes...)
			// Check that excluded nodes are not in the new configuration
			for _, excludedID := range tt.wantExcluded {
				if newCfg.Contains(excludedID) {
					t.Errorf("newCfg.Contains(%d) = true, want false", excludedID)
				}
			}
			// Check that all other nodes are still in the configuration
			wantSize := cfg.Size() - len(tt.wantExcluded)
			if newCfg.Size() != wantSize {
				t.Errorf("newCfg.Size() = %d, want %d", newCfg.Size(), wantSize)
			}
		})
	}
}

// TestConfigNodeAddress verifies that nodes keep the configured address
// instead of the resolved IP.
func TestConfigNodeAddress(t *testing.T) {
	const addr = "localhost:9081"
	cfg, closeFn, err := gorums.NewConfig(gorums.NodeList([]string{addr}), gorumstest.InsecureDialOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFn)
	if got := cfg[0].Address(); got != addr {
		t.Errorf("Address() = %q, want %q", got, addr)
	}
}

// unixListener returns a listener on a Unix socket and the gRPC target that
// dials the listener. The socket is not in t.TempDir, because the path of a
// Unix socket is limited to about 100 bytes.
func unixListener(t *testing.T) (lis net.Listener, target string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "gorums")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "node.sock")
	lis, err = net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	return lis, "unix://" + path
}

// TestConfigTarget verifies that calls reach nodes with gRPC targets as
// addresses, and that a custom dialer receives the whole endpoint of a
// passthrough target. The dialer can thus tell apart two URLs on one host.
// gRPC decodes the path of a target and drops its query, so an endpoint with a
// query or an escaped character arrives unchanged only if it is escaped.
func TestConfigTarget(t *testing.T) {
	lis, unixTarget := unixListener(t)
	srv := gorums.NewServer()
	srv.RegisterHandler(mock.TestMethod, gorumstest.EchoHandler("echo"))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	var dialed sync.Map // endpoint -> true
	dial := func(ctx context.Context, endpoint string) (net.Conn, error) {
		dialed.Store(endpoint, true)
		return new(net.Dialer).DialContext(ctx, "unix", lis.Addr().String())
	}
	escaped := func(endpoint string) string { return "passthrough:///" + url.PathEscape(endpoint) }
	tests := []struct {
		name       string
		targets    []string // in sorted order, as in the configuration
		opts       []grpc.DialOption
		wantDialed []string
	}{
		{name: "Unix", targets: []string{unixTarget}},
		{
			name:       "Passthrough",
			targets:    []string{"passthrough:///wss://example.org/a", "passthrough:///wss://example.org/b"},
			opts:       []grpc.DialOption{grpc.WithContextDialer(dial)},
			wantDialed: []string{"wss://example.org/a", "wss://example.org/b"},
		},
		{
			name: "PassthroughEscaped",
			targets: []string{
				escaped("wss://example.org/a%2Fb"),
				escaped("wss://example.org/ws?node=a"),
				escaped("wss://example.org/ws?node=b"),
			},
			opts:       []grpc.DialOption{grpc.WithContextDialer(dial)},
			wantDialed: []string{"wss://example.org/a%2Fb", "wss://example.org/ws?node=a", "wss://example.org/ws?node=b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, closeFn, err := gorums.NewConfig(
				gorums.NodeList(tt.targets),
				gorumstest.InsecureDialOptions(t),
				gorums.WithGRPCDialOptions(tt.opts...),
			)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeFn)
			for i, node := range cfg {
				if got := node.Address(); got != tt.targets[i] {
					t.Errorf("Address() = %q, want %q", got, tt.targets[i])
				}
				resp, err := mockcall.RemoteCall(gorumstest.Context(t, 5*time.Second), node, "x")
				if err != nil {
					t.Fatalf("RemoteCall to %s: %v", node.Address(), err)
				}
				if got, want := resp.GetValue(), "echo: x"; got != want {
					t.Errorf("response = %q, want %q", got, want)
				}
			}
			for _, endpoint := range tt.wantDialed {
				if _, ok := dialed.Load(endpoint); !ok {
					t.Errorf("dialer did not receive endpoint %q", endpoint)
				}
			}
		})
	}
}

// TestConfigHostnameTLS verifies that a node configured with a hostname dials
// the hostname, so TLS verifies a DNS-only certificate against it.
func TestConfigHostnameTLS(t *testing.T) {
	cert := certs.Localhost(t)
	tlsCert, pool := cert.TLS(), cert.Pool()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := gorums.NewServer(gorums.WithGRPCServerOptions(
		grpc.Creds(credentials.NewServerTLSFromCert(&tlsCert)),
	))
	srv.RegisterHandler(mock.TestMethod, gorumstest.EchoHandler("echo"))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	_, port, _ := net.SplitHostPort(lis.Addr().String())
	addr := fmt.Sprintf("localhost:%s", port)
	cfg, closeFn, err := gorums.NewConfig(
		gorums.NodeList([]string{addr}),
		gorums.WithGRPCDialOptions(grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: pool}))),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFn)

	node := cfg[0]
	if got := node.Address(); got != addr {
		t.Errorf("Address() = %q, want %q", got, addr)
	}
	ctx := gorumstest.Context(t, 5*time.Second)
	resp, err := mockcall.RemoteCall(ctx, node, "x")
	if err != nil {
		t.Fatalf("RemoteCall over TLS to %s: %v", addr, err)
	}
	if got, want := resp.GetValue(), "echo: x"; got != want {
		t.Errorf("response = %q, want %q", got, want)
	}
}
