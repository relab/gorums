package gorums

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relab/gorums/internal/conn"
	"github.com/relab/gorums/internal/impl"
	"github.com/relab/gorums/internal/stream"
	"github.com/relab/gorums/internal/testutils/mock"
	"github.com/relab/gorums/internal/testutils/servers"
	"go.uber.org/goleak"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	pb "google.golang.org/protobuf/types/known/wrapperspb"
)

// This file tests unexported gorums internals (withServer, srv.im, ...)
// directly, so it must stay in package gorums rather than an external
// gorums_test package. That means it cannot import the gorumstest package built
// on top of the root gorums package: doing so would create an import cycle
// (building package gorums's tests would require gorumstest, which requires
// gorums). The helpers below build the server and dial-option setup this file
// needs directly on top of the gorums-independent internal/testutils/servers
// package instead of gorumstest.Servers, gorumstest.DialOptions, and
// gorumstest.Context, so this file has no dependency on gorumstest.

// testStartServers starts numServers servers via srvFn and stops them, and
// verifies no goroutines were leaked, when the test finishes.
func testStartServers(t testing.TB, numServers int, srvFn func(i int) servers.ServerIface) []string {
	t.Helper()
	if _, ok := t.(*testing.B); !ok {
		t.Cleanup(func() { goleak.VerifyNone(t) })
	}
	addrs, stopFn := servers.Start(t, numServers, srvFn)
	t.Cleanup(func() { stopFn() })
	return addrs
}

// testDialOptions returns a DialOption for connecting to servers started by
// testStartServers.
func testDialOptions(t testing.TB) DialOption {
	return WithGRPCDialOptions(servers.DialOptions(t)...)
}

// testTimeoutContext creates a context with timeout, using t.Context() as the
// parent, that automatically cancels on cleanup.
func testTimeoutContext(t testing.TB, timeout time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	return ctx
}

// inboundCtx returns a context carrying nodeID metadata, rooted at parent.
func inboundCtx(parent context.Context, id uint32) context.Context {
	return metadata.NewIncomingContext(parent, conn.MetadataWithNodeID(id))
}

// inboundPeers returns the server's inbound peer [Config]: the known peers with
// an inbound stream open to this server, plus the local node. Test-only.
func inboundPeers(srv *Server) Config {
	return srv.im.InboundPeers()
}

// mustWaitForInbound blocks until cond returns true for srv's inbound peer
// Config, or fails the test after a 2-second timeout.
func mustWaitForInbound(t *testing.T, srv *Server, cond func(Config) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := srv.im.WaitForInbound(ctx, cond); err != nil {
		t.Fatalf("WaitForInbound: %v", err)
	}
}

// mustWaitForClients blocks until cond returns true for srv's client-peer
// Config, or fails the test after a 2-second timeout.
func mustWaitForClients(t *testing.T, srv *Server, cond func(Config) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := srv.WaitForClients(ctx, cond); err != nil {
		t.Fatalf("WaitForClients: %v", err)
	}
}

// testPeerServer creates a Server with WithPeers("127.0.0.1:9001", peerNodes()), starts it
// via testStartServers, and returns the server and its addresses.
func testPeerServer(t *testing.T) (*Server, []string) {
	t.Helper()
	insecureDialOpts := WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials()))
	var srv *Server
	addrs := testStartServers(t, 1, func(_ int) servers.ServerIface {
		srv = NewServer(WithPeers("127.0.0.1:9001", peerNodes(), insecureDialOpts))
		return srv
	})
	return srv, addrs
}

func equalNodeIDs(ids []uint32) func(Config) bool {
	return func(cfg Config) bool {
		return slices.Equal(cfg.NodeIDs(), ids)
	}
}

// peerNodes creates the peer NodeSource used by the E2E tests.
func peerNodes() NodeSource {
	return NodeMap(map[uint32]mock.NodeAddr{
		1: "127.0.0.1:9001",
		2: "127.0.0.1:9002",
	})
}

// connectAsPeer creates a Config that identifies itself as peerID by sending
// gorums-node-id metadata, connects to addrs, and returns the configuration
// and its close function. The close function is registered via t.Cleanup;
// callers may also call it explicitly (e.g., to test disconnect), since it is
// idempotent.
func connectAsPeer(t *testing.T, peerID uint32, addrs []string) (Config, func()) {
	t.Helper()
	peerMD := conn.MetadataWithNodeID(peerID)
	cfg, closeFn, err := NewConfig(NodeList(addrs), testDialOptions(t), WithMetadata(peerMD))
	if err != nil {
		t.Fatalf("NewConfig() error: %v", err)
	}
	t.Cleanup(closeFn)
	return cfg, closeFn
}

// TestConfigExtendUsesKnownDedupPeer verifies that extending a dedup
// configuration with a lower-ID peer from the server's peer configuration
// yields a born-shared node whether or not that peer is currently connected:
// the node borrows the peer's inbound channel slot and never dials. A
// connected peer backs the shared node with its live inbound stream; a
// disconnected peer leaves it without a channel until the peer connects.
func TestConfigExtendUsesKnownDedupPeer(t *testing.T) {
	peers := map[uint32]mock.NodeAddr{
		1: "127.0.0.1:9081",
		2: "127.0.0.1:9082",
	}
	tests := []struct {
		name      string
		connected bool
	}{
		{name: "ConnectedInbound", connected: true},
		{name: "DisconnectedInbound"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			insecureDialOpts := WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials()))
			srv := NewServer(WithPeers(peers[2].Addr(), NodeMap(peers), insecureDialOpts), WithStreamDedup())
			t.Cleanup(srv.Stop)
			if tt.connected {
				peerStream := mock.NewBidiStream[*stream.Message]()
				t.Cleanup(peerStream.Close)
				_, cleanup, err := srv.im.AcceptPeer(inboundCtx(t.Context(), 1), peerStream)
				if err != nil {
					t.Fatalf("AcceptPeer: %v", err)
				}
				t.Cleanup(cleanup)
			}

			initial, closeFn, err := NewConfig(NodeMap(map[uint32]mock.NodeAddr{2: peers[2]}), insecureDialOpts, withServer(srv), conn.WithStreamDedup())
			if err != nil {
				t.Fatalf("initial configuration: %v", err)
			}
			t.Cleanup(closeFn)

			extended, err := initial.Extend(NodeMap(map[uint32]mock.NodeAddr{1: peers[1]}))
			if err != nil {
				t.Fatalf("Extend: %v", err)
			}
			var added *Node
			for _, node := range extended {
				if node.ID() == 1 {
					added = node
					break
				}
			}
			if added == nil {
				t.Fatal("extended configuration does not contain node 1")
			}
			if !added.IsShared() {
				t.Fatal("node 1 IsShared = false, want born-shared node for known lower-ID peer")
			}
			if added.IsOutbound() {
				t.Fatal("born-shared node created a redundant outbound channel")
			}
			if got := added.IsInbound(); got != tt.connected {
				t.Fatalf("node 1 IsInbound = %t, want %t", got, tt.connected)
			}
		})
	}
}

// TestStreamDedupBorrowValidatesPeerAddress verifies that building a
// deduplicated outbound node fails when the lower-ID node it would borrow from
// is not a configured peer, or is a configured peer at a different address.
// The check keeps a dedup node's calls on a peer channel that reaches the
// process the node addresses.
func TestStreamDedupBorrowValidatesPeerAddress(t *testing.T) {
	peers := map[uint32]mock.NodeAddr{
		2: "127.0.0.1:9082",
		3: "127.0.0.1:9083", // self (localID 3)
	}
	insecureDialOpts := WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials()))
	srv := NewServer(WithPeers(peers[3].Addr(), NodeMap(peers), insecureDialOpts), WithStreamDedup())
	t.Cleanup(srv.Stop)

	tests := []struct {
		name    string
		nodes   map[uint32]mock.NodeAddr
		wantErr string
	}{
		{
			name:    "AddressMismatch",
			nodes:   map[uint32]mock.NodeAddr{2: "127.0.0.1:9999"},
			wantErr: "does not match peer address",
		},
		{
			name:    "MissingPeer",
			nodes:   map[uint32]mock.NodeAddr{1: "127.0.0.1:9081"},
			wantErr: "is not a configured peer",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, closeFn, err := NewConfig(NodeMap(tt.nodes), insecureDialOpts, withServer(srv), conn.WithStreamDedup())
			if err == nil {
				t.Cleanup(closeFn)
				t.Fatalf("newConfig succeeded; want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("newConfig error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// TestSelfNodeIDStreamRejectedEndToEnd verifies that a client presenting the
// server's own node ID has its stream rejected end to end: the RPC terminates,
// the server never dispatches an application handler for it, and the server's
// in-process self-node channel is left intact.
func TestSelfNodeIDStreamRejectedEndToEnd(t *testing.T) {
	insecureDialOpts := WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials()))
	var handlerCalls atomic.Int32
	var srv *Server
	addrs := testStartServers(t, 1, func(_ int) servers.ServerIface {
		srv = NewServer(WithPeers("127.0.0.1:9001", peerNodes(), insecureDialOpts))
		srv.RegisterHandler(mock.TestMethod, func(_ ServerContext, in *Message, send func(proto.Message)) error {
			handlerCalls.Add(1)
			req := in.As[*pb.StringValue]()
			send(pb.String("echo: " + req.GetValue()))
			return nil
		})
		return srv
	})

	// The client claims the server's own node ID (1). Its stream is rejected
	// with codes.InvalidArgument, and the call fails with that refusal.
	cfg, _ := connectAsPeer(t, 1, addrs)
	node := cfg.Nodes()[0]

	// Bound the request by more than the wait below, so that the call fails
	// with the refusal, not with its deadline.
	reqCtx := testTimeoutContext(t, 5*time.Second)
	reqMsg, err := stream.NewRequest(reqCtx, conn.NodeTransport(node).NextMsgID(), mock.TestMethod, pb.String("hello"))
	if err != nil {
		t.Fatalf("NewRequest() error: %v", err)
	}
	responseChan := make(chan NodeResponse[*stream.Message], 1)
	conn.NodeTransport(node).Enqueue(stream.NodeRequest{Ctx: reqCtx, Msg: reqMsg, ResponseChan: responseChan})

	select {
	case resp := <-responseChan:
		if got := status.Code(resp.Err); got != codes.InvalidArgument {
			t.Fatalf("call over a self-ID stream: err = %v; want code %v", resp.Err, codes.InvalidArgument)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("call over a self-ID stream neither failed nor completed")
	}

	if got := handlerCalls.Load(); got != 0 {
		t.Errorf("server dispatched %d handler calls for a rejected self-ID stream; want 0", got)
	}

	// The server's self-node must still dispatch in-process: rejecting the
	// network stream must not have displaced its local channel.
	var self *Node
	for _, n := range srv.im.Nodes() {
		if n.ID() == 1 {
			self = n
			break
		}
	}
	if self == nil {
		t.Fatal("self-node missing from known peers")
	}
	if self.IsInbound() || self.IsOutbound() {
		t.Fatalf("self-node channel is no longer local (inbound=%t outbound=%t)", self.IsInbound(), self.IsOutbound())
	}
	if ch := conn.NodeTransport(self).LoadChannel(); ch == nil || !ch.StreamUp() {
		t.Fatal("self-node channel is not up; local dispatch broken")
	}
}

// TestKnownPeerConnects verifies the end-to-end path:
// a client that sends gorums-node-id metadata connects to a gorums Server
// with WithPeers; NodeStream calls AcceptPeer; the peer appears in
// Config alongside the self-node.
func TestKnownPeerConnects(t *testing.T) {
	srv, addrs := testPeerServer(t)

	mock.CheckNodeIDs(t, inboundPeers(srv), []uint32{1}, "before connect")

	connectAsPeer(t, 2, addrs)

	mustWaitForInbound(t, srv, equalNodeIDs([]uint32{1, 2}))
	mock.CheckNodeIDs(t, inboundPeers(srv), []uint32{1, 2}, "after connect")
}

// TestKnownPeerDisconnects verifies that when a peer closes its
// connection the cleanup deferred in NodeStream fires and removes the peer
// from Config.
func TestKnownPeerDisconnects(t *testing.T) {
	srv, addrs := testPeerServer(t)

	_, closeFn := connectAsPeer(t, 2, addrs)
	mustWaitForInbound(t, srv, equalNodeIDs([]uint32{1, 2}))

	// Close the configuration to trigger disconnect; the close function is
	// idempotent, so t.Cleanup (registered by connectAsPeer) is harmless.
	closeFn()
	mustWaitForInbound(t, srv, equalNodeIDs([]uint32{1}))
	mock.CheckNodeIDs(t, inboundPeers(srv), []uint32{1}, "after disconnect")
}

// TestUnknownPeerIgnored verifies that a client sending an
// unknown or zero node ID does not affect Config.
func TestUnknownPeerIgnored(t *testing.T) {
	srv, addrs := testPeerServer(t)

	// Connect without metadata (external client) and with an unknown ID.
	_, closeFn, err := NewConfig(NodeList(addrs), testDialOptions(t))
	if err != nil {
		t.Fatalf("NewConfig() error: %v", err)
	}
	t.Cleanup(closeFn)

	connectAsPeer(t, 99, addrs) // ID 99 not in known set

	// Give the server time to process both connections.
	time.Sleep(50 * time.Millisecond)
	mock.CheckNodeIDs(t, inboundPeers(srv), []uint32{1}, "external and unknown peers must not appear")
}

// TestKnownPeerServerCallsClient verifies the full symmetric communication path:
// server sends a request to a connected client via an inbound channel,
// the client's Channel.receiver dispatches to a registered handler,
// the handler responds, and the server receives the response via RouteResponse.
func TestKnownPeerServerCallsClient(t *testing.T) {
	srv, addrs := testPeerServer(t)

	// Client connects as peer 2 with handlers registered on a server via withServer.
	clientSrv := NewServer()
	clientSrv.RegisterHandler(mock.TestMethod, func(_ ServerContext, in *Message, send func(proto.Message)) error {
		req := in.As[*pb.StringValue]()
		send(pb.String("echo: " + req.GetValue()))
		return nil
	})
	peerMD := conn.MetadataWithNodeID(2)
	_, closeFn, err := NewConfig(NodeList(addrs), testDialOptions(t), WithMetadata(peerMD), withServer(clientSrv))
	if err != nil {
		t.Fatalf("NewConfig() error: %v", err)
	}
	t.Cleanup(closeFn)

	// Wait for the peer to appear in the inbound config.
	mustWaitForInbound(t, srv, equalNodeIDs([]uint32{1, 2}))

	// Server sends a request to the client via the inbound node.
	inboundCfg := inboundPeers(srv)
	var pNode *Node
	for _, n := range inboundCfg.Nodes() {
		if n.ID() == 2 {
			pNode = n
			break
		}
	}
	if pNode == nil {
		t.Fatal("peer node 2 not found in inbound config")
	}

	// Create the request message.
	ctx := testTimeoutContext(t, 5*time.Second)
	reqMsg, err := stream.NewRequest(ctx, conn.NodeTransport(pNode).NextMsgID(), mock.TestMethod, pb.String("hello"))
	if err != nil {
		t.Fatalf("NewRequest() error: %v", err)
	}
	responseChan := make(chan NodeResponse[*stream.Message], 1)

	// Send the request through the inbound channel.
	conn.NodeTransport(pNode).Enqueue(stream.NodeRequest{Ctx: ctx, Msg: reqMsg, ResponseChan: responseChan})

	// Wait for the response from the client handler.
	select {
	case resp := <-responseChan:
		if resp.Err != nil {
			t.Fatalf("response error: %v", resp.Err)
		}
		sv := &pb.StringValue{}
		if err := proto.Unmarshal(resp.Value.GetPayload(), sv); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if got, want := sv.GetValue(), "echo: hello"; got != want {
			t.Errorf("response = %q; want %q", got, want)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for response")
	}
}

// testClientServer creates a Server, starts it via testStartServers, and
// returns the server and its addresses. The server automatically accepts
// anonymous clients.
func testClientServer(t *testing.T) (*Server, []string) {
	t.Helper()
	var srv *Server
	addrs := testStartServers(t, 1, func(_ int) servers.ServerIface {
		srv = NewServer()
		return srv
	})
	return srv, addrs
}

// connectAsPeerClient creates a Config that advertises back-channel
// capability by sending the gorums-node-id key (via [withServer]),
// connects to addrs, and returns the configuration and its close function. The
// server will include it in ConnectedClients and may dispatch server-initiated
// calls to it.
func connectAsPeerClient(t *testing.T, addrs []string) (Config, func()) {
	t.Helper()
	cfg, closeFn, err := NewConfig(NodeList(addrs), testDialOptions(t), withServer(NewServer()))
	if err != nil {
		t.Fatalf("NewConfig() error: %v", err)
	}
	t.Cleanup(closeFn)
	return cfg, closeFn
}

// TestConnectedClientsConnects verifies that a server accepts a peer-capable
// client (with gorums-node-id: 0) and includes it in ConnectedClients.
func TestConnectedClientsConnects(t *testing.T) {
	srv, addrs := testClientServer(t)

	// Initially no peers (no self-node since myID == 0)
	mock.CheckNodeIDs(t, srv.ConnectedClients(), []uint32{}, "before connect")

	connectAsPeerClient(t, addrs)

	// Client peer should appear with auto-assigned ID >= clientIDStart.
	mustWaitForClients(t, srv, func(cfg Config) bool { return len(cfg) > 0 })
	cfg := srv.ConnectedClients()
	if len(cfg) != 1 {
		t.Fatalf("ConnectedClients has %d nodes; want 1", len(cfg))
	}
	if cfg[0].ID() < conn.ClientIDStart {
		t.Errorf("Client peer ID = %d; want >= %d", cfg[0].ID(), conn.ClientIDStart)
	}
}

// TestConnectedClientsAddExistingID verifies that Add skips an ID that the
// client configuration already holds. Client nodes have no outbound manager.
func TestConnectedClientsAddExistingID(t *testing.T) {
	srv, addrs := testClientServer(t)
	connectAsPeerClient(t, addrs)
	mustWaitForClients(t, srv, func(cfg Config) bool { return len(cfg) > 0 })

	cfg := srv.ConnectedClients()
	id := cfg[0].ID()
	mock.CheckNodeIDs(t, cfg.Add(id), []uint32{id}, "after Add")
}

// TestConnectedClientsDisconnects verifies that client peers are removed from
// ConnectedClients and the dynamic client map when they disconnect.
func TestConnectedClientsDisconnects(t *testing.T) {
	srv, addrs := testClientServer(t)

	_, closeFn := connectAsPeerClient(t, addrs)

	// Wait for the client peer to appear.
	mustWaitForClients(t, srv, func(cfg Config) bool { return len(cfg) > 0 })
	if len(srv.ConnectedClients()) != 1 {
		t.Fatalf("ConnectedClients has %d nodes; want 1", len(srv.ConnectedClients()))
	}

	// Disconnect the client peer.
	closeFn()

	// Wait for config to become empty.
	mustWaitForClients(t, srv, func(cfg Config) bool { return len(cfg) == 0 })
	mock.CheckNodeIDs(t, srv.ConnectedClients(), []uint32{}, "after disconnect")
}

// TestConnectedClientsMixedMode verifies that a server with both WithPeers and
// WithConnectedClients accepts known peers by ID and unknown clients dynamically.
func TestConnectedClientsMixedMode(t *testing.T) {
	srv, addrs := testPeerServer(t)

	// Self-node (ID 1) is present initially.
	mock.CheckNodeIDs(t, inboundPeers(srv), []uint32{1}, "before connect")

	// Connect known peer (ID 2).
	connectAsPeer(t, 2, addrs)
	mustWaitForInbound(t, srv, equalNodeIDs([]uint32{1, 2}))

	// Connect peer-capable anonymous client (dynamic peer).
	connectAsPeerClient(t, addrs)

	// Wait for 1 dynamic node.
	mustWaitForClients(t, srv, func(cfg Config) bool { return len(cfg) == 1 })
	dynCfg := srv.ConnectedClients()
	if len(dynCfg) != 1 {
		t.Fatalf("ConnectedClients has %d nodes; want 1", len(dynCfg))
	}
	if dynCfg[0].ID() < conn.ClientIDStart {
		t.Errorf("Client peer ID = %d; want >= %d", dynCfg[0].ID(), conn.ClientIDStart)
	}
	cfg := inboundPeers(srv)
	if len(cfg) != 2 {
		t.Fatalf("Config has %d nodes; want 2", len(cfg))
	}
	ids := cfg.NodeIDs()
	if ids[0] != 1 || ids[1] != 2 {
		t.Errorf("known IDs = %v; want [1, 2]", ids[:2])
	}
}

// TestConnectedClientsServerCallsClient verifies that a server dispatches a back-channel
// multicast to a connected client via [ServerContext.ConnectedClients].
func TestConnectedClientsServerCallsClient(t *testing.T) {
	// Register the server handler before starting so it is present before clients arrive.
	srv := NewServer()
	srv.RegisterHandler(mock.TestMethod, func(ctx ServerContext, _ *Message, _ func(proto.Message)) error {
		if cfg := ctx.ConnectedClients(); len(cfg) > 0 {
			// Release before the back-channel send: Wait blocks until every
			// client's send completes, and holding the dispatch lock across
			// that wait would stop this connection from reading further
			// inbound frames.
			ctx.Release()
			if err := impl.Multicast(ctx, cfg, pb.String("ping"), mock.StreamMethod).Send(); err != nil {
				t.Errorf("back-channel Multicast: %v", err)
			}
		}
		return nil // one-way
	})
	addrs := testStartServers(t, 1, func(_ int) servers.ServerIface { return srv })

	var wg sync.WaitGroup
	wg.Add(1)

	// Client: a Server whose back-channel mock.StreamMethod handler is wired in
	// via withServer.
	clientSrv := NewServer()
	clientSrv.RegisterHandler(mock.StreamMethod, func(_ ServerContext, _ *Message, _ func(proto.Message)) error {
		wg.Done()
		return nil
	})
	clientConfig, closeFn, err := NewConfig(NodeList(addrs), testDialOptions(t), withServer(clientSrv))
	if err != nil {
		t.Fatalf("NewConfig() error: %v", err)
	}
	t.Cleanup(closeFn)

	// Wait for the client to appear in the server's ConnectedClients.
	mustWaitForClients(t, srv, func(cfg Config) bool { return len(cfg) > 0 })

	// Trigger: client multicasts TestMethod to the server; server fans it back
	// via ConnectedClients.
	ctx := testTimeoutContext(t, 2*time.Second)
	if err := impl.Multicast(ctx, clientConfig, pb.String("trigger"), mock.TestMethod).Send(); err != nil {
		t.Fatalf("Multicast error: %v", err)
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timed out waiting for back-channel handler")
	}
}

// TestServerListenAddr verifies the host rule of ListenAndServe: an IP address
// or localhost binds as given, and any other host name binds its port on every
// interface, since the host may resolve its own name to a loopback address.
// A gRPC target has no address to bind.
func TestServerListenAddr(t *testing.T) {
	tests := []struct {
		self string
		want string
	}{
		{self: "", want: ""},
		{self: "10.0.0.5:9000", want: "10.0.0.5:9000"},
		{self: "127.0.0.1:9000", want: "127.0.0.1:9000"},
		{self: "[::1]:9000", want: "[::1]:9000"},
		{self: "[fe80::1%eth0]:9000", want: "[fe80::1%eth0]:9000"},
		{self: "localhost:9000", want: "localhost:9000"},
		{self: "LocalHost:9000", want: "LocalHost:9000"},
		{self: ":9000", want: ":9000"},
		{self: "node1:9000", want: ":9000"},
		{self: "node1.example.org:9000", want: ":9000"},
		{self: "dns:9000", want: ":9000"}, // also the name of a gRPC resolver
		{self: "unix:///run/node1.sock", want: ""},
		{self: "passthrough:///wss://example.org/node1", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.self, func(t *testing.T) {
			if got := listenAddr(tt.self); got != tt.want {
				t.Errorf("listenAddr(%q) = %q, want %q", tt.self, got, tt.want)
			}
		})
	}
}
