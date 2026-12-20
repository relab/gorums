package gorums_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
	"github.com/relab/gorums/internal/stream"
	"github.com/relab/gorums/internal/testutils/mock"
	"github.com/relab/gorums/internal/testutils/mockcall"
	gorumsimpl "github.com/relab/gorums/runtime/gorumsimpl"
	"go.uber.org/goleak"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	pb "google.golang.org/protobuf/types/known/wrapperspb"
)

// TestServerConnectCallback verifies that the connect callback receives the
// stream context carrying the metadata the client dialed with.
func TestServerConnectCallback(t *testing.T) {
	messages := make(chan string, 1)
	srvOption := gorums.WithConnectCallback(func(ctx context.Context) {
		if m, ok := metadata.FromIncomingContext(ctx); ok {
			messages <- m.Get("message")[0]
		}
	})
	dialOption := gorums.WithMetadata(metadata.New(map[string]string{"message": "hello"}))

	gorumstest.Node(t, nil, srvOption, dialOption)

	select {
	case message := <-messages:
		if message != "hello" {
			t.Errorf("connect callback message = %q, want %q", message, "hello")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connect callback was not called")
	}
}

func appendStringInterceptor(inStr, outStr string) gorums.ServerInterceptor {
	return func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
		req := in.As[*pb.StringValue]()
		// update the underlying request gorums.Message's message field
		// (pb.StringValue in this case)
		req.Value += inStr

		// We do not need to re-marshal into the payload here.
		// The next handler in the chain will access req via
		// in.As, which reads in.Proto.

		// Call the next handler with a send function that updates the
		// response (pb.StringValue in this case) before passing it on.
		// The server marshals the response before sending it on the wire.
		return next(ctx, in, func(out proto.Message) {
			resp := out.(*pb.StringValue)
			resp.Value += outStr
			send(resp)
		})
	}
}

type interceptorSrv struct{}

func (interceptorSrv) Test(_ gorums.ServerContext, req *pb.StringValue) (*pb.StringValue, error) {
	return pb.String(req.GetValue() + "server-"), nil
}

func TestServerInterceptorsChain(t *testing.T) {
	// set up a server with two interceptors: i1, i2
	interceptorServerFn := func(_ int) gorumstest.ServerIface {
		interceptorSrv := &interceptorSrv{}
		s := gorums.NewServer(gorums.WithServerInterceptors(
			appendStringInterceptor("i1in-", "i1out"),
			appendStringInterceptor("i2in-", "i2out-"),
		))
		// register final handler which appends "final-" to the request value
		s.RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
			req := in.As[*pb.StringValue]()
			resp, err := interceptorSrv.Test(ctx, req)
			if err != nil {
				return err
			}
			send(resp)
			return nil
		})
		return s
	}
	node := gorumstest.Node(t, interceptorServerFn)

	ctx := gorumstest.Context(t, 5*time.Second)
	res, err := mockcall.RemoteCall(ctx, node, "client-")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res == nil {
		t.Fatalf("unexpected nil response")
	}
	want := "client-i1in-i2in-server-i2out-i1out"
	if res.GetValue() != want {
		t.Fatalf("unexpected response value: got %q, want %q", res.GetValue(), want)
	}
}

// applyHandler is a mock.TestMethod handler that records the ServerContext and
// Message of each call, and replies with "handled-" and the request's value.
type applyHandler struct {
	mu  sync.Mutex
	ctx []gorums.ServerContext
	in  []*gorums.Message
}

func (h *applyHandler) handle(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
	h.mu.Lock()
	h.ctx = append(h.ctx, ctx)
	h.in = append(h.in, in)
	h.mu.Unlock()
	send(pb.String("handled-" + in.As[*pb.StringValue]().GetValue()))
	return nil
}

// last returns the ServerContext and Message of the last call.
func (h *applyHandler) last(t *testing.T) (gorums.ServerContext, *gorums.Message) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.in) == 0 {
		t.Fatal("the handler did not run")
	}
	return h.ctx[len(h.ctx)-1], h.in[len(h.in)-1]
}

// TestServerApply checks that Apply runs a request's handler without the
// server's interceptors, with the request's method and metadata, and returns
// the handler's response.
func TestServerApply(t *testing.T) {
	var intercepted atomic.Bool
	s := gorums.NewServer(gorums.WithServerInterceptors(
		func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
			intercepted.Store(true)
			return next(ctx, in, send)
		},
	))
	t.Cleanup(s.Stop)
	h := &applyHandler{}
	s.RegisterHandler(mock.TestMethod, h.handle)

	req, err := gorums.NewRequest(metadata.AppendToOutgoingContext(t.Context(), "k", "v"), mock.TestMethod, pb.String("x"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := s.Apply(t.Context(), req)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got, _ := resp.(*pb.StringValue); got.GetValue() != "handled-x" {
		t.Errorf("Apply returned %v, want %q", resp, "handled-x")
	}
	if intercepted.Load() {
		t.Error("the interceptor ran, want the handler without the server's interceptors")
	}
	ctx, in := h.last(t)
	if got := in.GetMethod(); got != mock.TestMethod {
		t.Errorf("handler: method = %q, want %q", got, mock.TestMethod)
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if got := md.Get("k"); len(got) != 1 || got[0] != "v" {
		t.Errorf("handler: incoming metadata k = %v, want [v]", got)
	}
	if id := ctx.SenderID(); id != 0 {
		t.Errorf("handler: SenderID = %d, want 0 for a request built with NewRequest", id)
	}
	if ctx.ReceivedAt().IsZero() {
		t.Error("handler: ReceivedAt is zero, want the time of the call to Apply")
	}
	ctx.Release() // must not panic
}

// TestServerApplyUnknownMethod checks that Apply rejects a request for a
// method without a handler, as a server does for a call.
func TestServerApplyUnknownMethod(t *testing.T) {
	s := gorums.NewServer()
	t.Cleanup(s.Stop)
	req, err := gorums.NewRequest(t.Context(), "unknown.Service.Method", pb.String("x"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if _, err := s.Apply(t.Context(), req); status.Code(err) != codes.Unimplemented {
		t.Errorf("Apply: error = %v, want code %v", err, codes.Unimplemented)
	}
}

// TestServerApplyErrorAfterResponse checks that Apply follows the server's
// reply rules: an error that a handler returns after its response is a
// programming error, which the server logs, and the response stands.
func TestServerApplyErrorAfterResponse(t *testing.T) {
	var logged strings.Builder
	s := gorums.NewServer(gorums.WithServerLogger(log.New(&logged, "", 0)))
	t.Cleanup(s.Stop)
	s.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, _ *gorums.Message, send func(proto.Message)) error {
		send(pb.String("r"))
		return errors.New("late error")
	})
	req, err := gorums.NewRequest(t.Context(), mock.TestMethod, pb.String("x"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := s.Apply(t.Context(), req)
	if err != nil {
		t.Fatalf("Apply: error = %v, want the response", err)
	}
	if got, _ := resp.(*pb.StringValue); got.GetValue() != "r" {
		t.Errorf("Apply returned %v, want %q", resp, "r")
	}
	if !strings.Contains(logged.String(), "late error") {
		t.Errorf("server log = %q, want the discarded error", logged.String())
	}
}

// TestServerApplyLateSend checks that Apply returns the handler's first
// response, also when the handler sends more, and drops a response that the
// handler sends from a goroutine after Apply returned. Apply's caller already
// has its result, so the late send must neither change it nor panic.
func TestServerApplyLateSend(t *testing.T) {
	s := gorums.NewServer()
	t.Cleanup(s.Stop)
	applied, lateSent := make(chan struct{}), make(chan struct{})
	s.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, _ *gorums.Message, send func(proto.Message)) error {
		send(pb.String("first"))
		send(pb.String("second"))
		go func() {
			<-applied
			send(pb.String("late"))
			close(lateSent)
		}()
		return nil
	})
	req, err := gorums.NewRequest(t.Context(), mock.TestMethod, pb.String("x"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := s.Apply(t.Context(), req)
	close(applied)
	<-lateSent
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got, _ := resp.(*pb.StringValue); got.GetValue() != "first" {
		t.Errorf("Apply returned %v, want %q", resp, "first")
	}
}

// TestServerApplyWithoutWireMessage checks that Apply rejects a request without
// a wire message, such as one built from only its Proto, since it has no
// method to run.
func TestServerApplyWithoutWireMessage(t *testing.T) {
	s := gorums.NewServer()
	t.Cleanup(s.Stop)
	tests := []struct {
		name string
		req  *gorums.Message
	}{
		{name: "Nil", req: nil},
		{name: "OnlyProto", req: &gorums.Message{Proto: pb.String("x")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.Apply(t.Context(), tc.req); status.Code(err) != codes.InvalidArgument {
				t.Errorf("Apply: error = %v, want code %v", err, codes.InvalidArgument)
			}
		})
	}
}

// TestServerApplySenderID checks that a handler that Apply runs gets, as its
// SenderID, the ID of the server that received the request, and a working
// PeerConfig.
func TestServerApplySenderID(t *testing.T) {
	servers := gorumstest.LocalServers(t, 2)
	stored := make(chan []byte, 1)
	servers[0].RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		data, err := in.MarshalRequest()
		if err != nil {
			return err
		}
		stored <- data
		send(pb.String("stored"))
		return nil
	})
	h := &applyHandler{}
	servers[1].RegisterHandler(mock.TestMethod, h.handle)
	gorumstest.WaitForPeers(t, servers)

	node := gorumstest.PeerNode(t, servers[1].PeerConfig(), servers[0].NodeID())
	mockcall.MustRemoteCall(t, gorumstest.Context(t, 2*time.Second), node, "x")
	req, err := gorums.UnmarshalRequest(<-stored)
	if err != nil {
		t.Fatalf("UnmarshalRequest: %v", err)
	}
	// A server may store a decoded request again, for example in a snapshot
	// of its log; the receiver must survive the second round trip.
	data, err := req.MarshalRequest()
	if err != nil {
		t.Fatalf("MarshalRequest of a decoded request: %v", err)
	}
	if req, err = gorums.UnmarshalRequest(data); err != nil {
		t.Fatalf("UnmarshalRequest of a stored decoded request: %v", err)
	}
	if _, err := servers[1].Apply(t.Context(), req); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	ctx, _ := h.last(t)
	if got, want := ctx.SenderID(), servers[0].NodeID(); got != want {
		t.Errorf("SenderID = %d, want %d, the server that received the request", got, want)
	}
	if cfg := ctx.PeerConfig(); cfg.Size() != 2 {
		t.Errorf("PeerConfig has %d nodes, want 2", cfg.Size())
	}
}

// TestServerApplyConcurrentWithCall checks that Apply and calls of the same
// method can run at the same time. Run it with -race.
func TestServerApplyConcurrentWithCall(t *testing.T) {
	const n = 50
	servers := gorumstest.LocalServers(t, 2)
	var mu sync.Mutex
	count := 0
	servers[0].RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		ctx.Release()
		mu.Lock()
		count++
		mu.Unlock()
		send(pb.String("ok"))
		return nil
	})
	gorumstest.WaitForPeers(t, servers)
	node := gorumstest.PeerNode(t, servers[1].PeerConfig(), servers[0].NodeID())

	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if _, err := mockcall.RemoteCall(gorumstest.Context(t, 5*time.Second), node, "call"); err != nil {
				t.Errorf("RemoteCall: %v", err)
			}
		})
		wg.Go(func() {
			req, err := gorums.NewRequest(t.Context(), mock.TestMethod, pb.String("apply"))
			if err != nil {
				t.Errorf("NewRequest: %v", err)
				return
			}
			if _, err := servers[0].Apply(t.Context(), req); err != nil {
				t.Errorf("Apply: %v", err)
			}
		})
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if count != 2*n {
		t.Errorf("handler ran %d times, want %d", count, 2*n)
	}
}

// TestServerInterceptorsStream verifies that streamed responses pass through
// the send callbacks of the interceptor chain before they reach the client.
// TestServerInterceptorReplacesRequest checks that the reply to a call reaches
// its caller when an interceptor replaces the request, including its wire
// message, for example with one from NewRequest. The reply is routed by the
// request that the server received, not by the replacement.
func TestServerInterceptorReplacesRequest(t *testing.T) {
	replace := func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
		req, err := gorums.NewRequest(ctx, in.GetMethod(), pb.String("replaced"))
		if err != nil {
			return err
		}
		in.Proto, in.Message = req.Proto, req.Message
		return next(ctx, in, send)
	}
	node := gorumstest.Node(t, func(_ int) gorumstest.ServerIface {
		s := gorums.NewServer(gorums.WithServerInterceptors(replace))
		s.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
			send(pb.String(in.As[*pb.StringValue]().GetValue() + "-handled"))
			return nil
		})
		return s
	})
	ctx := gorumstest.Context(t, 2*time.Second)
	res, err := mockcall.RemoteCall(ctx, node, "original")
	if err != nil {
		t.Fatalf("RemoteCall: %v", err)
	}
	if got, want := res.GetValue(), "replaced-handled"; got != want {
		t.Errorf("response = %q, want %q", got, want)
	}
}

func TestServerInterceptorsStream(t *testing.T) {
	wrapSend := func(suffix string) gorums.ServerInterceptor {
		return func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
			return next(ctx, in, func(resp proto.Message) {
				send(pb.String(resp.(*pb.StringValue).GetValue() + suffix))
			})
		}
	}
	streamServerFn := func(_ int) gorumstest.ServerIface {
		s := gorums.NewServer(gorums.WithServerInterceptors(wrapSend("-i1"), wrapSend("-i2")))
		s.RegisterHandler(mock.StreamMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
			req := in.As[*pb.StringValue]()
			for i := 1; i <= 3; i++ {
				send(pb.String(fmt.Sprintf("%s-%d", req.GetValue(), i)))
			}
			return nil
		})
		return s
	}
	config := gorumstest.Config(t, 1, streamServerFn)
	ctx := gorumstest.Context(t, 5*time.Second)

	var got []string
	for resp := range mockcall.QuorumCallStream(ctx, config, "stream").Results() {
		if resp.Err != nil {
			t.Fatalf("unexpected error: %v", resp.Err)
		}
		got = append(got, resp.Value.GetValue())
		if len(got) == 3 {
			break
		}
	}
	want := []string{"stream-1-i2-i1", "stream-2-i2-i1", "stream-3-i2-i1"}
	if !slices.Equal(got, want) {
		t.Errorf("responses = %q, want %q", got, want)
	}
}

// TestServerQueueSizesProcessRequests verifies that the server processes
// concurrent requests for each combination of receive and send queue sizes,
// including the default sizes.
func TestServerQueueSizesProcessRequests(t *testing.T) {
	const concurrency = 16
	tests := []struct {
		name string
		opts []gorumstest.Option
	}{
		{name: "Defaults"},
		{name: "RecvSize1", opts: []gorumstest.Option{gorums.WithServerRecvQueue(1)}},
		{name: "SendSize1", opts: []gorumstest.Option{gorums.WithServerSendQueue(1)}},
		{name: "BothSizesConcurrency", opts: []gorumstest.Option{
			gorums.WithServerRecvQueue(concurrency),
			gorums.WithServerSendQueue(concurrency),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := gorumstest.Node(t, nil, tt.opts...)
			ctx := gorumstest.Context(t, 5*time.Second)

			var wg sync.WaitGroup
			errs := make([]error, concurrency)
			for i := range concurrency {
				wg.Go(func() {
					_, errs[i] = mockcall.RemoteCall(ctx, node, "")
				})
			}
			wg.Wait()

			for i, err := range errs {
				if err != nil {
					t.Errorf("request %d failed: %v", i, err)
				}
			}
		})
	}
}

// newPortZeroPeerServer returns a server whose only peer is itself at
// 127.0.0.1:0, so ListenAndServe binds a free port.
func newPortZeroPeerServer(t *testing.T) *gorums.Server {
	t.Helper()
	const self = "127.0.0.1:0"
	return gorums.NewServer(gorums.WithPeers(self, gorums.NodeList([]string{self}), gorumstest.InsecureDialOptions(t)))
}

// TestServerAddrBeforeAndAfterBinding verifies that Addr returns the address
// that ListenAndServe binds before binding, and the concrete bound address
// after ListenAndServe binds a port-0 listener.
func TestServerAddrBeforeAndAfterBinding(t *testing.T) {
	srv := newPortZeroPeerServer(t)
	t.Cleanup(srv.Stop)

	if got := srv.Addr(); got != "127.0.0.1:0" {
		t.Errorf("Addr before binding = %q, want %q", got, "127.0.0.1:0")
	}

	go func() { _ = srv.ListenAndServe() }()

	if !gorumstest.WaitUntil(t, 2*time.Second, func() bool {
		return srv.Addr() != "127.0.0.1:0"
	}) {
		t.Fatalf("Addr did not update after binding; still %q", srv.Addr())
	}
	if _, port, err := net.SplitHostPort(srv.Addr()); err != nil || port == "" || port == "0" {
		t.Errorf("Addr after binding = %q, want a concrete bound port", srv.Addr())
	}
}

// TestServerListenAndServeAfterStopReturnsError verifies that calling ListenAndServe
// after Stop has already been called returns an error instead of silently
// binding and serving on an already-stopped server, and that the listener
// ListenAndServe binds in that case does not leak: grpc.Server.Serve closes
// any listener handed to an already-stopped server.
func TestServerListenAndServeAfterStopReturnsError(t *testing.T) {
	srv := newPortZeroPeerServer(t)
	srv.Stop()

	err := srv.ListenAndServe()
	if err == nil {
		t.Fatal("ListenAndServe after Stop = nil error, want error")
	}

	addr := srv.Addr()
	if _, port, splitErr := net.SplitHostPort(addr); splitErr != nil || port == "" || port == "0" {
		t.Fatalf("Addr after ListenAndServe = %q, want a concrete bound port", addr)
	}
	// The listener ListenAndServe bound must already be closed (by grpc's Serve
	// on a stopped server), not leaked: dialing it must be refused.
	if conn, dialErr := net.DialTimeout("tcp", addr, 2*time.Second); dialErr == nil {
		_ = conn.Close()
		t.Fatalf("connected to %s after ListenAndServe on a stopped server; expected the listener to be closed", addr)
	}
}

// TestServerListenAndServeWithoutAddrReturnsError verifies that ListenAndServe returns
// a clear error when no listen address was configured and no listener was
// preallocated.
func TestServerListenAndServeWithoutAddrReturnsError(t *testing.T) {
	srv := gorums.NewServer()
	t.Cleanup(srv.Stop)
	if err := srv.ListenAndServe(); err == nil {
		t.Fatal("ListenAndServe without a listen address = nil error, want error")
	}
}

// TestServerServeRecordsListenerForAddrAndStop verifies that Serve records the
// externally supplied listener so that Addr reports its address and Stop closes
// it, matching the folded lifecycle semantics.
func TestServerServeRecordsListenerForAddrAndStop(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	srv := gorums.NewServer()
	go func() { _ = srv.Serve(lis) }()

	if !gorumstest.WaitUntil(t, 2*time.Second, func() bool {
		return srv.Addr() == addr
	}) {
		t.Fatalf("Addr = %q, want %q after Serve", srv.Addr(), addr)
	}
	srv.Stop()
	// Stop must close the recorded listener. Assert this by dialing the address
	// and expecting a refused connection; re-binding the port would race with
	// anything else on the machine that grabs the free ephemeral port.
	if conn, err := net.DialTimeout("tcp", addr, 2*time.Second); err == nil {
		_ = conn.Close()
		t.Fatalf("connected to %s after Stop; expected the listener to be closed", addr)
	}
}

// TestServerPeersRejectBackChannel verifies that NewServer panics when the
// dial options of WithPeers include WithBackChannel, which would replace the
// server's own identity on its outbound connections.
func TestServerPeersRejectBackChannel(t *testing.T) {
	const want = "gorums: WithBackChannel must not be used twice or in WithPeers"
	tests := []struct {
		name string
		opts []gorums.ServerOption
	}{
		{name: "Default"},
		{name: "StreamDedup", opts: []gorums.ServerOption{gorums.WithStreamDedup()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backChannel := gorums.NewServer()
			t.Cleanup(backChannel.Stop)
			assertPanic(t, want, func() {
				opts := append([]gorums.ServerOption{gorums.WithPeers(
					"127.0.0.1:1", gorums.NodeList([]string{"127.0.0.1:1"}),
					gorumstest.InsecureDialOptions(t), gorums.WithBackChannel(backChannel),
				)}, tt.opts...)
				gorums.NewServer(opts...)
			})
		})
	}
}

// TestServerInvalidPeersPanics verifies that NewServer panics on an invalid
// peer set configured via WithPeers, and on a self address that no peer has.
func TestServerInvalidPeersPanics(t *testing.T) {
	tests := []struct {
		name  string
		self  string
		nodes gorums.NodeSource
		want  string
	}{
		{
			name:  "DuplicateAddress",
			self:  "127.0.0.1:1",
			nodes: gorums.NodeList([]string{"127.0.0.1:1", "127.0.0.1:1"}),
			want:  `gorums: address "127.0.0.1:1" already in use by node`,
		},
		{
			name:  "SelfNotInNodeList",
			self:  "127.0.0.1:3",
			nodes: gorums.NodeList([]string{"127.0.0.1:1", "127.0.0.1:2"}),
			want:  `gorums: self address "127.0.0.1:3" is not the address of a peer`,
		},
		{
			name:  "SelfNotInNodeMap",
			self:  "127.0.0.1:2",
			nodes: gorums.NodeMap(map[gorums.ID]mock.NodeAddr{1: "127.0.0.1:1"}),
			want:  `gorums: self address "127.0.0.1:2" is not the address of a peer`,
		},
		{
			// An alias of a peer address is not the same address.
			name:  "SelfAliasOfPeer",
			self:  "localhost:1",
			nodes: gorums.NodeList([]string{"127.0.0.1:1", "127.0.0.1:2"}),
			want:  `gorums: self address "localhost:1" is not the address of a peer`,
		},
		{
			name:  "EmptySelf",
			nodes: gorums.NodeList([]string{"127.0.0.1:1"}),
			want:  `gorums: self address "" is not the address of a peer`,
		},
		{
			name:  "EmptyAddress",
			nodes: gorums.NodeList([]string{""}),
			want:  `gorums: node 1 has an empty address`,
		},
		{
			name: "NilNodeSource",
			self: "127.0.0.1:1",
			want: `gorums: WithPeers requires a non-nil node source`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertPanic(t, tt.want, func() {
				gorums.NewServer(gorums.WithPeers(tt.self, tt.nodes))
			})
		})
	}
}

// TestServerPeersSelfID verifies that WithPeers gives the server the ID of the
// node whose address equals self, and that every server derives the same IDs
// from a NodeList in any order.
func TestServerPeersSelfID(t *testing.T) {
	tests := []struct {
		name  string
		self  string
		nodes gorums.NodeSource
		want  gorums.ID
	}{
		{name: "NodeListSorted", self: "127.0.0.1:1", nodes: gorums.NodeList([]string{"127.0.0.1:3", "127.0.0.1:1", "127.0.0.1:2"}), want: 1},
		{name: "NodeListReversed", self: "127.0.0.1:3", nodes: gorums.NodeList([]string{"127.0.0.1:3", "127.0.0.1:2", "127.0.0.1:1"}), want: 3},
		{name: "NodeListHostName", self: "localhost:2", nodes: gorums.NodeList([]string{"localhost:2", "127.0.0.1:1"}), want: 2},
		{name: "NodeMap", self: "127.0.0.1:1", nodes: gorums.NodeMap(map[gorums.ID]mock.NodeAddr{7: "127.0.0.1:1", 3: "127.0.0.1:2"}), want: 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := gorums.NewServer(gorums.WithPeers(tt.self, tt.nodes, gorumstest.InsecureDialOptions(t)))
			t.Cleanup(srv.Stop)
			if got := srv.NodeID(); got != tt.want {
				t.Errorf("NodeID() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestServerListenAndServeWithoutPeers verifies that ListenAndServe returns an
// error at once on a server without peers, since it has no address to bind.
func TestServerListenAndServeWithoutPeers(t *testing.T) {
	srv := gorums.NewServer()
	t.Cleanup(srv.Stop)
	err := srv.ListenAndServe()
	if err == nil || !strings.Contains(err.Error(), "ListenAndServe requires a peer address") {
		t.Fatalf("ListenAndServe() error = %v, want a missing peer address error", err)
	}
}

// TestServerPeerChangeOnceDuringNewServer verifies that NewServer calls the
// WithPeerChange callback exactly once, with a Config that holds the nodes of
// PeerConfig, which can place calls, not placeholder nodes of the inbound view.
func TestServerPeerChangeOnceDuringNewServer(t *testing.T) {
	var snapshots []gorums.Config
	srv := gorums.NewServer(
		gorums.WithPeers("127.0.0.1:1", gorums.NodeList([]string{"127.0.0.1:1", "127.0.0.1:2"}), gorumstest.InsecureDialOptions(t)),
		gorums.WithPeerChange(func(c gorums.Config) { snapshots = append(snapshots, c) }),
	)
	defer srv.Stop()
	if len(snapshots) != 1 {
		t.Fatalf("WithPeerChange ran %d times during NewServer; want 1", len(snapshots))
	}
	for _, node := range snapshots[0].Nodes() {
		if want := gorumstest.PeerNode(t, srv.PeerConfig(), node.ID()); node != want {
			t.Errorf("snapshot node %d is not PeerConfig's node", node.ID())
		}
	}
}

// TestServerHandleRequestRelease verifies that HandleRequest calls release
// only when the handler does, and otherwise leaves the release on return to
// its caller, whose dispatcher then runs the next request on the same
// goroutine.
func TestServerHandleRequestRelease(t *testing.T) {
	payload, err := proto.Marshal(pb.String("x"))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	tests := []struct {
		name         string
		method       string
		handler      gorums.Handler
		wantReleases int
	}{
		{
			name:   "HandlerReturns",
			method: mock.TestMethod,
			handler: func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
				send(in.As[*pb.StringValue]())
				return nil
			},
			wantReleases: 0,
		},
		{
			name:   "HandlerReleases",
			method: mock.TestMethod,
			handler: func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
				ctx.Release()
				send(in.As[*pb.StringValue]())
				return nil
			},
			wantReleases: 1,
		},
		{
			name:         "UnknownMethod",
			method:       "unknown.Service/Method",
			wantReleases: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := gorums.NewServer()
			if tt.handler != nil {
				srv.RegisterHandler(mock.TestMethod, tt.handler)
			}
			req := stream.Message_builder{Method: tt.method, Payload: payload}.Build()
			releases, sends := 0, 0
			srv.HandleRequest(t.Context(), 0, req, time.Now(), func() { releases++ }, func(*stream.Message) { sends++ })
			if releases != tt.wantReleases {
				t.Errorf("release called %d times, want %d", releases, tt.wantReleases)
			}
			if sends != 1 {
				t.Errorf("send called %d times, want 1", sends)
			}
		})
	}
}

// TestServerHandleRequestReplies verifies that HandleRequest sends one reply
// for each response the handler sends, and an error reply only if the handler
// returns an error without sending. A handler that sends nothing and returns
// nil gets no reply. An error returned after send is logged as a programming
// error.
func TestServerHandleRequestReplies(t *testing.T) {
	payload, err := proto.Marshal(pb.String("x"))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	errAborted := status.Error(codes.Aborted, "aborted")
	tests := []struct {
		name    string
		handler gorums.Handler
		want    []string
		wantLog bool
	}{
		{
			name: "OneResponse",
			handler: func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
				send(in.As[*pb.StringValue]())
				return nil
			},
			want: []string{"x"},
		},
		{
			name: "NoResponse",
			handler: func(gorums.ServerContext, *gorums.Message, func(proto.Message)) error {
				return nil
			},
			want: nil,
		},
		{
			name: "Error",
			handler: func(gorums.ServerContext, *gorums.Message, func(proto.Message)) error {
				return errAborted
			},
			want: []string{"error: Aborted"},
		},
		{
			name: "ErrorAfterSendDiscarded",
			handler: func(_ gorums.ServerContext, _ *gorums.Message, send func(proto.Message)) error {
				send(pb.String("a"))
				send(pb.String("b"))
				return errAborted
			},
			want:    []string{"a", "b"},
			wantLog: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs strings.Builder
			srv := gorums.NewServer(gorums.WithServerLogger(log.New(&logs, "", 0)))
			srv.RegisterHandler(mock.TestMethod, tt.handler)
			req := stream.Message_builder{Method: mock.TestMethod, Payload: payload}.Build()
			var got []string
			srv.HandleRequest(t.Context(), 0, req, time.Now(), func() {}, func(reply *stream.Message) {
				if code := status.FromProto(reply.GetStatus()).Code(); code != codes.OK {
					got = append(got, "error: "+code.String())
					return
				}
				var resp pb.StringValue
				if err := proto.Unmarshal(reply.GetPayload(), &resp); err != nil {
					t.Fatalf("Unmarshal reply: %v", err)
				}
				got = append(got, resp.GetValue())
			})
			if !slices.Equal(got, tt.want) {
				t.Errorf("replies = %q, want %q", got, tt.want)
			}
			logged := logs.String()
			if !tt.wantLog {
				if logged != "" {
					t.Errorf("unexpected log: %q", logged)
				}
				return
			}
			for _, want := range []string{"programming error", mock.TestMethod, "aborted"} {
				if !strings.Contains(logged, want) {
					t.Errorf("log = %q, want it to contain %q", logged, want)
				}
			}
		})
	}
}

// TestServerConnectedPeersDropsStoppedPeer verifies that a stopped peer
// disappears from the other servers' ConnectedPeers once their connections
// to it drop, and that WaitForPeers observes the change.
func TestServerConnectedPeersDropsStoppedPeer(t *testing.T) {
	servers := gorumstest.LocalServers(t, 3)
	gorumstest.WaitForPeers(t, servers)

	servers[2].Stop()
	for i, srv := range servers[:2] {
		ctx := gorumstest.Context(t, 5*time.Second)
		if err := srv.WaitForPeers(ctx, func(cfg gorums.Config) bool {
			return !cfg.Contains(3)
		}); err != nil {
			t.Errorf("server %d still lists stopped peer 3: %v; ConnectedPeers = %v",
				i+1, err, srv.ConnectedPeers().NodeIDs())
		}
	}
}

// TestServerContextConnectedPeers verifies that a handler reads the server's
// current connected-peer view through ServerContext.ConnectedPeers, and that
// the view drops a stopped peer.
func TestServerContextConnectedPeers(t *testing.T) {
	servers := gorumstest.LocalServers(t, 3)
	views := make(chan []uint32, len(servers))
	for _, srv := range servers {
		srv.RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, _ *gorums.Message, _ func(proto.Message)) error {
			ids := ctx.ConnectedPeers().NodeIDs()
			slices.Sort(ids)
			views <- ids
			return nil
		})
	}
	gorumstest.WaitForPeers(t, servers)

	// checkViews multicasts to cfg and checks that each receiver's handler
	// sees the connected peers want.
	checkViews := func(cfg gorums.Config, want []uint32) {
		t.Helper()
		mockcall.MustMulticast(t, gorumstest.Context(t, 2*time.Second), cfg, "view")
		for range cfg.Size() {
			select {
			case got := <-views:
				if !slices.Equal(got, want) {
					t.Errorf("ServerContext.ConnectedPeers() = %v, want %v", got, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timeout waiting for a handler to read its view")
			}
		}
	}
	checkViews(servers[0].PeerConfig(), []uint32{1, 2, 3})

	servers[2].Stop()
	for _, srv := range servers[:2] {
		if err := srv.WaitForPeers(gorumstest.Context(t, 5*time.Second), func(cfg gorums.Config) bool {
			return !cfg.Contains(3)
		}); err != nil {
			t.Fatalf("server %d still lists stopped peer 3: %v", srv.NodeID(), err)
		}
	}
	checkViews(servers[0].PeerConfig().Remove(3), []uint32{1, 2})
}

// waitWithTimeout waits for wg to reach zero or calls t.Fatal if the timeout elapses.
func waitWithTimeout(t *testing.T, wg *sync.WaitGroup) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Timeout waiting for handlers to be invoked")
	}
}

// awaitClientReady waits until the server's ConnectedClients contains n connected peers.
func awaitClientReady(t *testing.T, srv *gorums.Server, n int) {
	t.Helper()
	ctx := gorumstest.Context(t, 5*time.Second)
	if err := srv.WaitForClients(ctx, func(cfg gorums.Config) bool {
		return cfg.Size() == n
	}); err != nil {
		t.Fatalf("awaitClientReady: %v", err)
	}
}

// createServerAndClient creates a server and a client for back-channel testing.
// The server automatically tracks anonymous clients and can dispatch back-channel
// calls to them via [ServerContext.ConnectedClients].
// The client is a standalone [*gorums.Server] (no listener needed) whose registered handlers
// are reachable by the server over the existing bidirectional gRPC stream. The returned
// [gorums.Config] is the client's outbound config pointing at the server.
func createServerAndClient(t *testing.T) (*gorums.Server, *gorums.Server, gorums.Config) {
	t.Helper()

	// Server side: accepts anonymous clients for back-channel calls. Bind an
	// explicit listener (allocated once and kept open for the server's lifetime)
	// so its address is known when constructing the client below.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := gorums.NewServer()

	// Client side: a plain handler-only Server (no listener, no peers) that the
	// server can invoke via the back-channel. WithBackChannel installs it as the
	// back-channel dispatcher; dispatch is over the client's outbound gRPC
	// stream. The client has no node ID, so the server tracks it as an
	// anonymous client reachable via ConnectedClients.
	clientSrv := gorums.NewServer()
	cfg, closeFn, err := gorums.NewConfig(
		gorums.NodeList([]string{lis.Addr().String()}),
		gorums.WithBackChannel(clientSrv),
		gorumstest.InsecureDialOptions(t),
	)
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = srv.Serve(lis) }()

	// Registered in reverse order so cleanup (LIFO) closes the client's
	// outbound config, cfg, before stopping clientSrv and then srv (which
	// stops the server and closes lis).
	t.Cleanup(srv.Stop)
	t.Cleanup(clientSrv.Stop)
	t.Cleanup(closeFn)

	return srv, clientSrv, cfg
}

func callConfig(ctx gorums.ServerContext, client bool) (gorums.Config, error) {
	if client {
		cfg := ctx.ConnectedClients()
		if len(cfg) == 0 {
			return nil, errors.New("ConnectedClients: expected non-empty config")
		}
		return cfg, nil
	}
	cfg := ctx.PeerConfig()
	if len(cfg) == 0 {
		return nil, errors.New("PeerConfig: expected non-empty config")
	}
	return cfg, nil
}

// outerChainedHandler returns an outer handler that fans out an inner quorum call
// on innerMethod, then combines the outer request value with the inner result.
// Unlike innerQuorumCallHandler, routing is done entirely by method registration:
// no message-content inspection is needed.
func outerChainedHandler(
	t *testing.T,
	myID int,
	client bool,
	innerMethod string,
	respFn func(*gorums.Responses[*pb.StringValue]) (*pb.StringValue, error),
) gorums.Handler {
	t.Helper()
	return func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		req := in.As[*pb.StringValue]()
		t.Logf("Server %d received outer request: %s", myID, req.GetValue())
		// Release before making the inner quorum call, so the next request on
		// this stream can start while this handler waits for the inner-call
		// responses.
		ctx.Release()
		config, err := callConfig(ctx, client)
		if err != nil {
			return err
		}
		responses := gorumsimpl.QuorumCall[*pb.StringValue, *pb.StringValue](
			ctx,
			config,
			req,
			innerMethod,
		)
		res, err := respFn(responses.Responses)
		if err != nil {
			return err
		}
		send(pb.String(req.GetValue() + " | " + res.GetValue()))
		return nil
	}
}

func TestServerSymmetricConfigurationRoutesQuorumCalls(t *testing.T) {
	servers := gorumstest.LocalServers(t, 3)

	// Register mock handler to each server
	for _, srv := range servers {
		srv.RegisterHandler(mock.TestMethod, gorumstest.EchoHandler("echo"))
	}

	gorumstest.WaitForPeers(t, servers)

	// type alias short hand for the responses type
	type respType = *gorums.Responses[*pb.StringValue]
	tests := []struct {
		name      string
		call      func(respType) (*pb.StringValue, error)
		wantValue string
	}{
		{
			name:      "Majority",
			call:      respType.Majority,
			wantValue: "echo: test",
		},
		{
			name:      "First",
			call:      respType.First,
			wantValue: "echo: test",
		},
		{
			name:      "All",
			call:      respType.All,
			wantValue: "echo: test",
		},
	}

	// Use the auto-created outbound config from server 0.
	cfg := servers[0].PeerConfig()
	// Sub tests for each response type logic across symmetric routing
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := gorumstest.Context(t, 2*time.Second)

			responses := mockcall.QuorumCall(ctx, cfg, "test")

			result, err := tt.call(responses.Responses)
			if err != nil {
				t.Fatalf("quorum call error: %v", err)
			}

			if result.GetValue() != tt.wantValue {
				t.Errorf("Expected %q, got %q", tt.wantValue, result.GetValue())
			}
		})
	}
}

func TestServerSymmetricConfigurationRoutesMulticast(t *testing.T) {
	servers := gorumstest.LocalServers(t, 3)

	var wg sync.WaitGroup
	wg.Add(len(servers))

	// Register mock handler to each server
	for _, srv := range servers {
		srv.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, _ *gorums.Message, _ func(proto.Message)) error {
			wg.Done()
			return nil
		})
	}

	gorumstest.WaitForPeers(t, servers)

	cfg := servers[0].PeerConfig()
	ctx := gorumstest.Context(t, 2*time.Second)
	mockcall.MustMulticast(t, ctx, cfg, "test")

	waitWithTimeout(t, &wg)
}

func TestServerHandlerCanMulticastViaConfig(t *testing.T) {
	servers := gorumstest.LocalServers(t, 3)

	// 3 servers receive the outer multicast. Each server multicasts to a config of 3 nodes.
	// The self-node's handler is invoked locally, so each server sends to all 3 nodes.
	// Total = 3 * 3 = 9 messages received.
	var wg sync.WaitGroup
	wg.Add(9)

	for i, srv := range servers {
		srv.RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, in *gorums.Message, _ func(proto.Message)) error {
			t.Logf("Server %d received multicast on %v: %v", i+1, mock.TestMethod, in.Proto)
			// Release before the nested multicast: the peer configuration
			// includes the local node, whose in-process dispatch waits for
			// this handler's dispatch lock.
			ctx.Release()
			if cfg := ctx.PeerConfig(); cfg.Size() == 3 {
				err := gorumsimpl.Multicast(t.Context(), cfg, pb.String("inner-multicast"), mock.StreamMethod).Send()
				if err != nil {
					return err // failed to multicast
				}
			}
			return nil // one-way
		})

		srv.RegisterHandler(mock.StreamMethod, func(_ gorums.ServerContext, in *gorums.Message, _ func(proto.Message)) error {
			t.Logf("Server %d received multicast on %v: %v", i+1, mock.StreamMethod, in.Proto)
			wg.Done()
			return nil
		})
	}

	gorumstest.WaitForPeers(t, servers)

	cfg := servers[0].PeerConfig()
	ctx := gorumstest.Context(t, 2*time.Second)
	mockcall.MustMulticast(t, ctx, cfg, "outer-multicast")

	waitWithTimeout(t, &wg)
}

func TestServerHandlerCanChainQuorumCallViaConfig(t *testing.T) {
	type respType = *gorums.Responses[*pb.StringValue]

	// seqAll drains the Results iterator to exhaustion and returns the last value.
	// This is the regression path for the self-node dispatch bug where .Results()
	// and .All() would time out when self was included in the quorum.
	seqAll := func(r respType) (*pb.StringValue, error) {
		var last *pb.StringValue
		for result := range r.Results() {
			if result.Err != nil {
				return nil, result.Err
			}
			last = result.Value
		}
		if last == nil {
			return nil, errors.New("Results: no responses received")
		}
		return last, nil
	}

	tests := []struct {
		name    string
		innerFn func(respType) (*pb.StringValue, error)
		outerFn func(respType) (*pb.StringValue, error)
	}{
		{name: "Majority", innerFn: respType.Majority, outerFn: respType.Majority},
		{name: "All", innerFn: respType.All, outerFn: respType.All}, // Regression: .All() must not time out when self-node is included.
		{name: "Results", innerFn: seqAll, outerFn: respType.All},   // Regression: draining .Results() to exhaustion must not time out when self-node is included.
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			servers := gorumstest.LocalServers(t, 3)

			for i, srv := range servers {
				myID := i + 1
				srv.RegisterHandler(mock.TestMethod, outerChainedHandler(t, myID, false, mock.EchoMethod, tt.innerFn))
				srv.RegisterHandler(mock.EchoMethod, gorumstest.EchoHandler("inner-echo"))
			}

			gorumstest.WaitForPeers(t, servers)

			cfg := servers[0].PeerConfig()
			ctx := gorumstest.Context(t, 2*time.Second)

			responses := mockcall.QuorumCall(ctx, cfg, "outer-call")
			result, err := tt.outerFn(responses.Responses)
			if err != nil {
				t.Fatalf("quorum call error: %v", err)
			}
			t.Logf("Final result: %s", result.GetValue())

			wantResult := "outer-call | inner-echo: outer-call"
			if !strings.Contains(result.GetValue(), wantResult) {
				t.Errorf("Expected %q in result, got: %s", wantResult, result.GetValue())
			}
		})
	}
}

func TestServerHandlerCanChainQuorumCallViaConnectedClients(t *testing.T) {
	srv, clientSrv, cfgClient := createServerAndClient(t)

	// Server: outer handler fans out an inner quorum call on EchoMethod to all
	// client peers and returns whichever responds first.
	srv.RegisterHandler(mock.TestMethod, outerChainedHandler(t, 1, true, mock.EchoMethod, (*gorums.Responses[*pb.StringValue]).First))

	// Client: handles EchoMethod calls dispatched back by the server via ConnectedClients.
	clientSrv.RegisterHandler(mock.EchoMethod, gorumstest.EchoHandler("client-echo"))

	awaitClientReady(t, srv, 1)

	ctx := gorumstest.Context(t, 2*time.Second)
	responses := mockcall.QuorumCall(ctx, cfgClient, "outer-call")
	result, err := responses.First()
	if err != nil {
		t.Fatalf("quorum call error: %v", err)
	}
	t.Logf("CLIENT final result: %v", result.GetValue())
	// The server fans out EchoMethod to ConnectedClients (client only).
	// Result: "outer-call | client-echo: outer-call"
	if !strings.HasPrefix(result.GetValue(), "outer-call | ") {
		t.Errorf("Expected result to start with %q, got %q", "outer-call | ", result.GetValue())
	}
}

func TestServerHandlerCanMulticastViaConnectedClients(t *testing.T) {
	srv, clientSrv, cfgClient := createServerAndClient(t)

	// Outer multicast from client triggers the server handler once.
	// The server fans out an inner multicast via ConnectedClients (1 client) -> 1 message.
	var wg sync.WaitGroup
	wg.Add(1)

	srv.RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, in *gorums.Message, _ func(proto.Message)) error {
		t.Logf("SERVER received multicast: %v", in.Proto)
		if cfg := ctx.ConnectedClients(); cfg.Size() == 1 {
			err := gorumsimpl.Multicast(t.Context(), cfg, pb.String("inner-call"), mock.StreamMethod).Send()
			if err != nil {
				return err // failed to multicast
			}
		}
		return nil // one-way
	})

	// Client handles the back-channel multicast dispatched by the server.
	clientSrv.RegisterHandler(mock.StreamMethod, func(_ gorums.ServerContext, _ *gorums.Message, _ func(proto.Message)) error {
		t.Log("CLIENT received inner multicast")
		wg.Done()
		return nil
	})

	awaitClientReady(t, srv, 1)

	ctx := gorumstest.Context(t, 2*time.Second)
	mockcall.MustMulticast(t, ctx, cfgClient, "trigger")

	waitWithTimeout(t, &wg)
}

// TestServerLocalDispatchContention verifies that sequential quorum calls remain
// correct when an earlier call returns before all replicas have replied and the
// next call starts immediately on the same configuration.
//
// Gorums only guarantees FIFO ordering for sequentially issued quorum calls.
// Concurrent quorum calls (from separate goroutines) violate the FIFO ordering
// contract and are therefore not tested.
//
// Each subtest creates its own isolated servers so that goroutines left over
// from one subtest cannot contaminate the next.
func TestServerLocalDispatchContention(t *testing.T) {
	startServers := func(t *testing.T) gorums.Config {
		t.Helper()
		servers := gorumstest.LocalServers(t, 3)
		for _, srv := range servers {
			srv.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
				req := in.As[*pb.StringValue]()
				send(pb.String("echo: " + req.GetValue()))
				return nil
			})
		}
		gorumstest.WaitForPeers(t, servers)
		return servers[0].PeerConfig()
	}

	const delay = 2000 * time.Millisecond

	// SequentialMajorityThenAll exercises the common case where a quorum-sized
	// result is returned first and a full-result call follows immediately after.
	t.Run("SequentialMajorityThenAll", func(t *testing.T) {
		cfg := startServers(t)
		const iterations = 500
		for i := range iterations {
			ctx, cancel := context.WithTimeout(t.Context(), delay)
			responses := mockcall.QuorumCall(ctx, cfg, fmt.Sprintf("m-%d", i))
			if _, err := responses.Majority(); err != nil {
				cancel()
				t.Fatalf("iteration %d: Majority: %v", i, err)
			}
			cancel()

			ctx, cancel = context.WithTimeout(t.Context(), delay)
			responses = mockcall.QuorumCall(ctx, cfg, fmt.Sprintf("a-%d", i))
			if _, err := responses.All(); err != nil {
				cancel()
				t.Fatalf("iteration %d: All: %v", i, err)
			}
			cancel()
		}
	})

	// GOMAXPROCS1 uses the earliest-returning terminal method first and then
	// immediately requires all replies, while constraining scheduling to
	// amplify timing-sensitive ordering bugs.
	t.Run("GOMAXPROCS1", func(t *testing.T) {
		prev := runtime.GOMAXPROCS(1)
		defer runtime.GOMAXPROCS(prev)

		cfg := startServers(t)
		const iterations = 500
		for i := range iterations {
			ctx, cancel := context.WithTimeout(t.Context(), delay)
			responses := mockcall.QuorumCall(ctx, cfg, fmt.Sprintf("g-%d", i))
			if _, err := responses.First(); err != nil {
				cancel()
				t.Fatalf("iteration %d: First: %v", i, err)
			}
			cancel()

			ctx, cancel = context.WithTimeout(t.Context(), delay)
			responses = mockcall.QuorumCall(ctx, cfg, fmt.Sprintf("ga-%d", i))
			if _, err := responses.All(); err != nil {
				cancel()
				t.Fatalf("iteration %d: All: %v", i, err)
			}
			cancel()
		}
	})
}

// TestServerLocalDispatchContentionSlowReplica verifies that a slow local
// replica does not prevent a new quorum call from making progress on replies
// from the remote replicas.
//
// The test first lets a remote reply satisfy an early-returning call while the
// local replica is intentionally delayed, then immediately issues an All call.
// The All call must observe remote progress right away and complete once the
// delayed local reply is finally allowed through.
// TestServerLocalDispatchErrorAfterSend verifies that a quorum call gets one
// reply from each node when a handler sends a response and then returns an
// error. The local node delivers its replies directly to the call, so a second
// reply from it would take the place of a remote node's reply.
func TestServerLocalDispatchErrorAfterSend(t *testing.T) {
	// The handlers return an error after send on purpose, so discard the log.
	servers := gorumstest.LocalServers(t, 3, gorums.WithServerLogger(log.New(io.Discard, "", 0)))
	for i, srv := range servers {
		srv.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
			if i != 0 {
				// Let the local node's replies arrive first.
				time.Sleep(100 * time.Millisecond)
			}
			send(pb.String("echo: " + in.As[*pb.StringValue]().GetValue()))
			return errors.New("error after send")
		})
	}
	gorumstest.WaitForPeers(t, servers)
	cfg := servers[0].PeerConfig()

	ctx := gorumstest.Context(t, 2*time.Second)
	var nodeIDs []uint32
	for resp := range mockcall.QuorumCall(ctx, cfg, "x").Results() {
		if resp.Err != nil {
			t.Errorf("node %d: unexpected error: %v", resp.NodeID, resp.Err)
		}
		nodeIDs = append(nodeIDs, resp.NodeID)
	}
	slices.Sort(nodeIDs)
	if want := cfg.NodeIDs(); !slices.Equal(nodeIDs, want) {
		t.Errorf("replies from nodes %v, want one from each of %v", nodeIDs, want)
	}
}

func TestServerLocalDispatchContentionSlowReplica(t *testing.T) {
	servers := gorumstest.LocalServers(t, 3)

	// blocker delays server 0's handler so its reply is intentionally late.
	blocker := make(chan struct{})
	closeBlocker := sync.OnceFunc(func() { close(blocker) })
	t.Cleanup(closeBlocker) // safety net: unblock handler goroutines on test exit

	for i, srv := range servers {
		if i == 0 {
			// Server 0 (self-node): block until signaled.
			srv.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
				<-blocker
				req := in.As[*pb.StringValue]()
				send(pb.String("echo: " + req.GetValue()))
				return nil
			})
		} else {
			// Servers 1, 2 (remote): respond immediately.
			srv.RegisterHandler(mock.TestMethod, gorumstest.EchoHandler("echo"))
		}
	}

	gorumstest.WaitForPeers(t, servers)
	cfg := servers[0].PeerConfig()

	// Step 1: First(1) succeeds from a remote response while the local reply is
	// still blocked.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	responses := mockcall.QuorumCall(ctx, cfg, "first-call")
	result, err := responses.First()
	cancel()
	if err != nil {
		closeBlocker()
		t.Fatalf("First: %v", err)
	}
	if result.GetValue() != "echo: first-call" {
		closeBlocker()
		t.Fatalf("First: got %q, want %q", result.GetValue(), "echo: first-call")
	}

	// Step 2: Release the delayed local reply after a short pause.
	go func() {
		time.Sleep(100 * time.Millisecond)
		closeBlocker()
	}()

	// Step 3: All(3) should succeed. The remote replies are expected promptly,
	// and the delayed local reply should arrive once the blocker releases.
	ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
	responses = mockcall.QuorumCall(ctx, cfg, "all-call")
	result, err = responses.All()
	cancel()
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	if result.GetValue() != "echo: all-call" {
		t.Errorf("All: got %q, want %q", result.GetValue(), "echo: all-call")
	}
}

// TestServerAllPeersConnected verifies that WaitForPeers with
// AllPeersConnected returns once every peer is connected, with and without
// stream dedup, and at once for a server without peers.
func TestServerAllPeersConnected(t *testing.T) {
	t.Run("NoPeers", func(t *testing.T) {
		srv := gorums.NewServer()
		t.Cleanup(srv.Stop)
		if err := srv.WaitForPeers(gorumstest.Context(t, time.Second), srv.AllPeersConnected); err != nil {
			t.Fatalf("WaitForPeers: %v", err)
		}
	})
	for _, dedup := range []bool{false, true} {
		t.Run(fmt.Sprintf("Dedup=%v", dedup), func(t *testing.T) {
			var opts []gorumstest.Option
			if dedup {
				opts = append(opts, gorums.WithStreamDedup())
			}
			servers := gorumstest.LocalServers(t, 3, opts...)
			ctx := gorumstest.Context(t, 5*time.Second)
			for _, srv := range servers {
				if err := srv.WaitForPeers(ctx, srv.AllPeersConnected); err != nil {
					t.Fatalf("server %d: WaitForPeers: %v", srv.NodeID(), err)
				}
				if got := srv.ConnectedPeers().Size(); got != 3 {
					t.Errorf("server %d: connected peers = %d, want 3", srv.NodeID(), got)
				}
			}
		})
	}
}

func TestServerWaitForPeers(t *testing.T) {
	t.Run("ConditionAlreadyMet", func(t *testing.T) {
		servers := gorumstest.LocalServers(t, 3)
		gorumstest.WaitForPeers(t, servers)

		ctx := gorumstest.Context(t, 2*time.Second)
		if err := servers[0].WaitForPeers(ctx, func(cfg gorums.Config) bool {
			return cfg.Size() == 3
		}); err != nil {
			t.Fatalf("WaitForPeers: %v", err)
		}
	})

	t.Run("ConditionMetAfterConnect", func(t *testing.T) {
		servers := gorumstest.LocalServers(t, 3)

		ctx := gorumstest.Context(t, 5*time.Second)
		if err := servers[0].WaitForPeers(ctx, func(cfg gorums.Config) bool {
			return cfg.Size() == 3
		}); err != nil {
			t.Fatalf("WaitForPeers: %v", err)
		}
	})

	t.Run("ContextCancelled", func(t *testing.T) {
		srv := gorums.NewServer()
		t.Cleanup(srv.Stop)

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		err := srv.WaitForPeers(ctx, func(cfg gorums.Config) bool {
			return cfg.Size() == 3 // never true
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got: %v", err)
		}
	})

	t.Run("ServerStopped", func(t *testing.T) {
		srv := gorums.NewServer()

		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.WaitForPeers(context.Background(), func(cfg gorums.Config) bool {
				return cfg.Size() == 3 // never true
			})
		}()

		// Give WaitForPeers time to enter the select.
		time.Sleep(20 * time.Millisecond)
		srv.Stop()

		select {
		case err := <-errCh:
			if !errors.Is(err, gorums.ErrStopped) {
				t.Fatalf("expected ErrStopped, got: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("WaitForPeers did not return after Stop")
		}
	})

	t.Run("ConcurrentWaiters", func(t *testing.T) {
		servers := gorumstest.LocalServers(t, 3)

		const waiters = 5
		errCh := make(chan error, waiters)
		for range waiters {
			ctx := gorumstest.Context(t, 5*time.Second)
			go func(ctx context.Context) {
				errCh <- servers[0].WaitForPeers(ctx, func(cfg gorums.Config) bool {
					return cfg.Size() == 3
				})
			}(ctx)
		}

		for range waiters {
			if err := <-errCh; err != nil {
				t.Errorf("WaitForPeers: %v", err)
			}
		}
	})

	t.Run("ConnectedClients", func(t *testing.T) {
		srv, _, _ := createServerAndClient(t)

		ctx := gorumstest.Context(t, 5*time.Second)
		if err := srv.WaitForClients(ctx, func(cfg gorums.Config) bool {
			return cfg.Size() == 1
		}); err != nil {
			t.Fatalf("WaitForClients: %v", err)
		}
	})
}

// TestServerGracefulStopReleasesPeerConfig verifies that GracefulStop unblocks
// WaitForPeers and stops the peer configuration's connection goroutines.
// The server is node 2, so the unreachable node 1 is a real outbound channel
// rather than the in-process local node.
func TestServerGracefulStopReleasesPeerConfig(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	srv := gorums.NewServer(gorums.WithPeers(
		"127.0.0.1:2",
		gorums.NodeList([]string{"127.0.0.1:1", "127.0.0.1:2"}),
		gorumstest.InsecureDialOptions(t),
	))

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.WaitForPeers(context.Background(), func(gorums.Config) bool {
			return false
		})
	}()

	// Let WaitForPeers block before stopping.
	time.Sleep(20 * time.Millisecond)
	srv.GracefulStop()

	select {
	case err := <-errCh:
		if !errors.Is(err, gorums.ErrStopped) {
			t.Fatalf("WaitForPeers returned %v, want ErrStopped", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitForPeers did not return after GracefulStop")
	}
}

// TestServerGracefulStopWithOpenClientStream verifies that GracefulStop returns
// while a client stream is open, including when the client keeps calling
// during the drain.
func TestServerGracefulStopWithOpenClientStream(t *testing.T) {
	srv := gorums.NewServer()
	srv.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		send(pb.String("echo"))
		return nil
	})
	cfg := gorumstest.Config(t, 1, func(int) gorumstest.ServerIface { return srv })
	node := cfg.Nodes()[0]

	call := func() error {
		ctx := gorumstest.Context(t, 2*time.Second)
		_, err := mockcall.RemoteCall(ctx, node, "x")
		return err
	}
	if err := call(); err != nil {
		t.Fatalf("call before GracefulStop: %v", err)
	}

	stopped := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(stopped)
	}()
	// The client keeps the stream open; calls during the drain may fail, but
	// must not keep GracefulStop from returning.
	_ = call()

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("GracefulStop did not return with a client stream open")
	}
}

// TestServerBackChannelNestedCallBeforeRelease verifies that a client handler can
// call the server that sent the request before calling Release, and that a
// second in-flight request does not stop the reply from being read.
func TestServerBackChannelNestedCallBeforeRelease(t *testing.T) {
	srv := gorums.NewServer()
	srv.RegisterHandler(mock.EchoMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		send(pb.String("echo"))
		return nil
	})
	addrs := gorumstest.Servers(t, 1, func(int) gorumstest.ServerIface { return srv })

	var (
		clientCfg      gorums.Config
		handlers       atomic.Int32
		firstStarted   = make(chan struct{})
		secondInFlight = make(chan struct{})
	)
	clientSrv := gorums.NewServer()
	clientSrv.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		if handlers.Add(1) == 1 {
			close(firstStarted)
			<-secondInFlight
		}
		nctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		resp, err := mockcall.EchoRemoteCall(nctx, clientCfg.Nodes()[0], "nested")
		if err != nil {
			return err
		}
		send(resp)
		return nil
	})
	cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs), gorumstest.DialOptions(t), gorums.WithBackChannel(clientSrv))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFn)
	clientCfg = cfg

	if err := srv.WaitForClients(gorumstest.Context(t, 5*time.Second), func(c gorums.Config) bool { return c.Size() == 1 }); err != nil {
		t.Fatal(err)
	}
	clientNode := srv.ConnectedClients().Nodes()[0]

	errCh := make(chan error, 2)
	call := func() {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, callErr := mockcall.RemoteCall(ctx, clientNode, "bc")
		errCh <- callErr
	}
	go call()
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first back-channel handler did not start")
	}
	go call()
	// Let the second request reach the client before the first handler calls
	// back, so the reply is not already waiting when that call is made.
	time.Sleep(50 * time.Millisecond)
	close(secondInFlight)

	for range 2 {
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("back-channel call: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("back-channel call did not return")
		}
	}
}

// TestServerHandlerNestedCallBeforeRelease verifies that a server handler can
// call the client that sent the request before calling Release. The reply
// arrives on the same stream the handler's request was read from.
func TestServerHandlerNestedCallBeforeRelease(t *testing.T) {
	srv := gorums.NewServer()
	srv.RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		clients := ctx.ConnectedClients()
		if clients.Size() == 0 {
			t.Error("ConnectedClients is empty")
			return context.DeadlineExceeded
		}
		nctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		resp, err := mockcall.EchoRemoteCall(nctx, clients.Nodes()[0], "nested")
		if err != nil {
			return err
		}
		send(resp)
		return nil
	})
	addrs := gorumstest.Servers(t, 1, func(int) gorumstest.ServerIface { return srv })

	clientSrv := gorums.NewServer()
	clientSrv.RegisterHandler(mock.EchoMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		send(pb.String("echo"))
		return nil
	})
	cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs), gorumstest.DialOptions(t), gorums.WithBackChannel(clientSrv))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFn)
	if err := srv.WaitForClients(gorumstest.Context(t, 5*time.Second), func(c gorums.Config) bool { return c.Size() == 1 }); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	mockcall.MustRemoteCall(t, ctx, cfg.Nodes()[0], "trigger")
}

// senderRecord is the sender ID that a receiving server's handler observed.
type senderRecord struct {
	receiver gorums.ID
	sender   gorums.ID
}

// senderRecorder returns a one-way handler that reports the request's
// [gorums.ServerContext.SenderID] as observed by receiver.
func senderRecorder(receiver gorums.ID, records chan<- senderRecord) gorums.Handler {
	return func(ctx gorums.ServerContext, _ *gorums.Message, _ func(proto.Message)) error {
		records <- senderRecord{receiver: receiver, sender: ctx.SenderID()}
		return nil
	}
}

// TestServerSenderID verifies that a handler observes the sender of a request
// on every path a request can take to a server.
func TestServerSenderID(t *testing.T) {
	// peerSenderIDs multicasts from every server to its peer configuration,
	// which includes the server itself, and checks that every receiver
	// observes the multicasting server's ID.
	peerSenderIDs := func(t *testing.T, opts ...gorumstest.Option) {
		servers := gorumstest.LocalServers(t, 3, opts...)
		records := make(chan senderRecord, len(servers))
		for _, srv := range servers {
			srv.RegisterHandler(mock.TestMethod, senderRecorder(srv.NodeID(), records))
		}
		gorumstest.WaitForPeers(t, servers)
		for _, srv := range servers {
			mockcall.MustMulticast(t, gorumstest.Context(t, 2*time.Second), srv.PeerConfig(), "sender")
			for _, r := range gorumstest.Collect(t, 2*time.Second, len(servers), records) {
				if r.sender != srv.NodeID() {
					t.Errorf("server %d: SenderID() = %d, want %d", r.receiver, r.sender, srv.NodeID())
				}
			}
		}
	}

	// clientSenderID multicasts from a client that dials with opts and
	// returns the sender ID that the server observed.
	clientSenderID := func(t *testing.T, opts ...gorumstest.Option) gorums.ID {
		records := make(chan senderRecord, 1)
		srvFn := func(int) gorumstest.ServerIface {
			srv := gorums.NewServer()
			srv.RegisterHandler(mock.TestMethod, senderRecorder(0, records))
			return srv
		}
		cfg := gorumstest.Config(t, 1, srvFn, opts...)
		mockcall.MustMulticast(t, gorumstest.Context(t, 2*time.Second), cfg, "sender")
		return gorumstest.Collect(t, 2*time.Second, 1, records)[0].sender
	}

	// Inbound streams from known peers, and the in-process self node.
	t.Run("KnownPeersAndSelf", func(t *testing.T) { peerSenderIDs(t) })
	// A higher-ID peer's requests arrive on the stream the receiver dialed.
	t.Run("StreamDedup", func(t *testing.T) { peerSenderIDs(t, gorums.WithStreamDedup()) })

	t.Run("RegularClient", func(t *testing.T) {
		if got := clientSenderID(t); got != 0 {
			t.Errorf("SenderID() = %d, want 0", got)
		}
	})
	t.Run("UnknownPeerID", func(t *testing.T) {
		forged := gorums.WithMetadata(metadata.Pairs("gorums-node-id", "99"))
		if got := clientSenderID(t, forged); got != 0 {
			t.Errorf("SenderID() = %d, want 0", got)
		}
	})

	t.Run("BackChannelClient", func(t *testing.T) {
		srv, _, cfg := createServerAndClient(t)
		records := make(chan senderRecord, 1)
		srv.RegisterHandler(mock.TestMethod, senderRecorder(0, records))
		awaitClientReady(t, srv, 1)
		mockcall.MustMulticast(t, gorumstest.Context(t, 2*time.Second), cfg, "sender")
		got := gorumstest.Collect(t, 2*time.Second, 1, records)[0].sender
		if want := srv.ConnectedClients().NodeIDs()[0]; got != want {
			t.Errorf("SenderID() = %d, want %d (the client's assigned ID)", got, want)
		}
	})
	t.Run("BackChannelServer", func(t *testing.T) {
		srv, clientSrv, cfg := createServerAndClient(t)
		records := make(chan senderRecord, 1)
		clientSrv.RegisterHandler(mock.TestMethod, senderRecorder(0, records))
		awaitClientReady(t, srv, 1)
		mockcall.MustMulticast(t, gorumstest.Context(t, 2*time.Second), srv.ConnectedClients(), "sender")
		got := gorumstest.Collect(t, 2*time.Second, 1, records)[0].sender
		if want := cfg.NodeIDs()[0]; got != want {
			t.Errorf("SenderID() = %d, want %d (the client's ID for the server)", got, want)
		}
	})
}

type tlsNode struct {
	addr     string
	identity string
}

func (n tlsNode) Addr() string        { return n.addr }
func (n tlsNode) TLSIdentity() string { return n.identity }

var (
	_ gorums.NodeAddress = tlsNode{}
	_ gorums.TLSIdentity = tlsNode{}
)

// TestServerIdentityConfiguration verifies that declaring a TLS identity on
// any peer requires a nonempty, unique identity on every peer, and transport
// credentials set with WithTransportCredentials.
func TestServerIdentityConfiguration(t *testing.T) {
	tests := []struct {
		name  string
		nodes map[gorums.ID]gorums.NodeAddress
		want  string
	}{
		{
			name: "EmptyIdentity",
			nodes: map[gorums.ID]gorums.NodeAddress{
				1: tlsNode{"127.0.0.1:9001", ""},
			},
			want: "gorums: node 1 has an empty TLS identity",
		},
		{
			name: "MixedCapabilities",
			nodes: map[gorums.ID]gorums.NodeAddress{
				1: mock.NodeAddr("127.0.0.1:9001"),
				2: tlsNode{"127.0.0.1:9002", "spiffe://relab/node/2"},
			},
			want: "gorums: node 1 does not implement TLSIdentity",
		},
		{
			name: "MissingLaterIdentity",
			nodes: map[gorums.ID]gorums.NodeAddress{
				1: tlsNode{"127.0.0.1:9001", "spiffe://relab/node/1"},
				2: mock.NodeAddr("127.0.0.1:9002"),
			},
			want: "gorums: node 2 does not implement TLSIdentity",
		},
		{
			name: "DuplicateURI",
			nodes: map[gorums.ID]gorums.NodeAddress{
				1: tlsNode{"127.0.0.1:9001", "spiffe://relab/node/1"},
				2: tlsNode{"127.0.0.1:9002", "SPIFFE://relab/node/1"},
			},
			want: `gorums: nodes 1 and 2 have the same TLS identity "spiffe://relab/node/1"`,
		},
		{
			name: "DuplicateDNS",
			nodes: map[gorums.ID]gorums.NodeAddress{
				1: tlsNode{"127.0.0.1:9001", "Node1.Relab.Example"},
				2: tlsNode{"127.0.0.1:9002", "node1.relab.example"},
			},
			want: `gorums: nodes 1 and 2 have the same TLS identity "Node1.Relab.Example"`,
		},
		{
			name: "MissingCredentials",
			nodes: map[gorums.ID]gorums.NodeAddress{
				1: tlsNode{"127.0.0.1:9001", "spiffe://relab/node/1"},
				2: tlsNode{"127.0.0.1:9002", "spiffe://relab/node/2"},
			},
			want: "gorums: node 1 has a TLS identity; set using WithTransportCredentials",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertPanic(t, tt.want, func() {
				srv := gorums.NewServer(gorums.WithPeers("127.0.0.1:9001", gorums.NodeMap(tt.nodes), gorumstest.InsecureDialOptions(t)))
				t.Cleanup(srv.Stop)
			})
		})
	}
}

// TestServerIdentityPeerConfigExtend verifies that a peer configuration with
// TLS identities accepts only extensions with TLS identities, also when it
// holds no dialed node. Under stream deduplication, the highest-ID server
// holds only shared nodes and its local node.
func TestServerIdentityPeerConfigExtend(t *testing.T) {
	peers := gorums.NodeMap(map[gorums.ID]tlsNode{
		1: {"127.0.0.1:9001", "spiffe://relab/node/1"},
		2: {"127.0.0.1:9002", "spiffe://relab/node/2"},
	})
	withIdentity := gorums.NodeMap(map[gorums.ID]tlsNode{5: {"127.0.0.1:9005", "spiffe://relab/node/5"}})
	addressOnly := gorums.NodeMap(map[gorums.ID]mock.NodeAddr{5: "127.0.0.1:9005"})
	tests := []struct {
		name    string
		opts    []gorums.ServerOption
		extend  gorums.NodeSource
		wantErr string
	}{
		{name: "DualWithIdentity", extend: withIdentity},
		{name: "DualWithAddressOnly", extend: addressOnly, wantErr: "with nodes without TLS identities"},
		{name: "DedupWithIdentity", opts: []gorums.ServerOption{gorums.WithStreamDedup()}, extend: withIdentity},
		{name: "DedupWithAddressOnly", opts: []gorums.ServerOption{gorums.WithStreamDedup()}, extend: addressOnly, wantErr: "with nodes without TLS identities"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := append([]gorums.ServerOption{gorums.WithPeers("127.0.0.1:9002", peers,
				gorumstest.InsecureDialOptions(t),
				gorums.WithTransportCredentials(insecure.NewCredentials()),
			)}, tt.opts...)
			srv := gorums.NewServer(opts...)
			t.Cleanup(srv.Stop)
			got, err := srv.PeerConfig().Extend(tt.extend)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Extend() error = %v; want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Extend() error = %v; want nil", err)
			}
			if got.Size() != 3 {
				t.Errorf("extended configuration size = %d; want 3", got.Size())
			}
		})
	}
}

// TestServerIdentityRequiresTLS verifies that node identities activate the
// inbound check without a separate option, before callbacks and handlers run.
func TestServerIdentityRequiresTLS(t *testing.T) {
	var callbacks, calls atomic.Int32
	node := gorumstest.Node(t, func(int) gorumstest.ServerIface {
		srv := gorums.NewServer(
			gorums.WithPeers("127.0.0.1:9001", gorums.NodeMap(map[gorums.ID]tlsNode{
				1: {"127.0.0.1:9001", "spiffe://relab/node/1"},
				2: {"127.0.0.1:9002", "spiffe://relab/node/2"},
			}), gorumstest.DialOptions(t), gorums.WithTransportCredentials(insecure.NewCredentials())),
			gorums.WithConnectCallback(func(_ context.Context) { callbacks.Add(1) }),
		)
		srv.RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
			calls.Add(1)
			send(pb.String("accepted"))
			return nil
		})
		return srv
	}, gorums.WithMetadata(metadata.Pairs("gorums-node-id", "2")))
	ctx := gorumstest.Context(t, 500*time.Millisecond)
	if _, err := mockcall.RemoteCall(ctx, node, "hello"); err == nil {
		t.Fatal("call claiming a TLS peer ID over an insecure stream succeeded")
	}
	if !gorumstest.WaitUntil(t, 3*time.Second, func() bool {
		return status.Code(node.LastErr()) == codes.Unauthenticated
	}) {
		t.Fatalf("LastErr = %v; want Unauthenticated", node.LastErr())
	}
	if err := node.LastErr(); !strings.Contains(err.Error(), "connection does not use TLS") {
		t.Errorf("LastErr = %v; want the TLS refusal reason", err)
	}
	if callbacks.Load() != 0 || calls.Load() != 0 {
		t.Errorf("refused stream ran %d callbacks and %d calls", callbacks.Load(), calls.Load())
	}
}

// TestServerIdentitySnapshot verifies that addresses, identities, and node
// membership are captured together when NodeMap is called.
func TestServerIdentitySnapshot(t *testing.T) {
	first := &tlsNode{"127.0.0.1:9001", "spiffe://relab/node/1"}
	nodes := map[gorums.ID]*tlsNode{
		1: first,
		2: {"127.0.0.1:9002", "spiffe://relab/node/2"},
	}
	source := struct{ gorums.NodeSource }{gorums.NodeMap(nodes)}
	first.addr, first.identity = "not-an-address", ""
	delete(nodes, 2)
	nodes[3] = &tlsNode{"127.0.0.1:9003", ""}
	srv := gorums.NewServer(gorums.WithPeers("127.0.0.1:9001", source, gorumstest.InsecureDialOptions(t), gorums.WithTransportCredentials(insecure.NewCredentials())))
	t.Cleanup(srv.Stop)
	if got := srv.PeerConfig().NodeIDs(); !slices.Equal(got, []gorums.ID{1, 2}) {
		t.Errorf("peer IDs = %v; want [1 2]", got)
	}
	if got := srv.PeerConfig().Node(1).Address(); got != "127.0.0.1:9001" {
		t.Errorf("node 1 address = %q; want the captured address", got)
	}
}

// TestServerIdentityStandaloneConfig verifies that NewConfig validates the
// identities of its source, and requires transport credentials set with
// WithTransportCredentials for them.
// The dial-side check itself is covered by TestClientIdentityCheck.
func TestServerIdentityStandaloneConfig(t *testing.T) {
	tests := []struct {
		name          string
		identity      string
		noCredentials bool
		wantErr       string
	}{
		{name: "Valid", identity: "spiffe://relab/node/1"},
		{name: "Empty", wantErr: "node 1 has an empty TLS identity"},
		{name: "MissingCredentials", identity: "spiffe://relab/node/1", noCredentials: true, wantErr: "gorums: node 1 has a TLS identity; set using WithTransportCredentials"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodes := gorums.NodeMap(map[gorums.ID]tlsNode{1: {"127.0.0.1:9001", tt.identity}})
			opts := []gorums.DialOption{gorumstest.InsecureDialOptions(t)}
			if !tt.noCredentials {
				opts = append(opts, gorums.WithTransportCredentials(insecure.NewCredentials()))
			}
			cfg, closeFn, err := gorums.NewConfig(nodes, opts...)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("NewConfig() error = %v; want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewConfig() error = %v; want nil", err)
			}
			t.Cleanup(closeFn)
			if cfg.Size() != 1 {
				t.Errorf("configuration size = %d; want 1", cfg.Size())
			}
		})
	}
}

// TestServerIdentityPeerStreams verifies that identities enable dial-side
// checks on every peer stream, with and without stream deduplication.
func TestServerIdentityPeerStreams(t *testing.T) {
	const n = 3
	tests := []struct {
		name string
		opts []gorumstest.Option
	}{
		{name: "Dual"},
		{name: "Dedup", opts: []gorumstest.Option{gorums.WithStreamDedup()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := append([]gorumstest.Option{localIdentityNodes(), insecureIdentityCredentials()}, tt.opts...)
			servers := gorumstest.LocalServers(t, n, opts...)
			for _, srv := range servers {
				for _, node := range srv.PeerConfig() {
					if node.ID() == srv.NodeID() || node.IsShared() {
						continue // Local calls use no stream; shared nodes never dial.
					}
					if !gorumstest.WaitUntil(t, 3*time.Second, func() bool {
						return status.Code(node.LastErr()) == codes.Unauthenticated
					}) {
						t.Errorf("server %d: node %d LastErr = %v; want Unauthenticated",
							srv.NodeID(), node.ID(), node.LastErr())
					}
				}
			}
		})
	}
}

// localIdentityNodes supplies TLS identities on the local servers' node values.
func localIdentityNodes() gorums.LocalServerOption {
	return gorums.WithLocalNodes(func(id gorums.ID, addr string) gorums.NodeAddress {
		return tlsNode{addr, fmt.Sprintf("spiffe://relab/node/%d", id)}
	})
}

// insecureIdentityCredentials gives the local servers the transport
// credentials that TLS identities require. They are insecure, so every
// identity check fails: the connections do not use TLS.
func insecureIdentityCredentials() gorums.LocalServerOption {
	return gorums.WithLocalOptions(gorums.WithTransportCredentials(insecure.NewCredentials()))
}

// TestServerIdentityRefusals verifies that a server with peer identities
// fails its calls to a peer that does not pass the check, that a peer it
// refuses sees the verifier's text in its node's last error, that it refuses
// a client that claims a node ID outside the peer configuration, and that it
// serves a client that claims no node ID.
func TestServerIdentityRefusals(t *testing.T) {
	start := func(t *testing.T) []*gorums.Server {
		t.Helper()
		servers := gorumstest.LocalServers(t, 2, localIdentityNodes(), insecureIdentityCredentials())
		for _, srv := range servers {
			srv.RegisterHandler(mock.TestMethod, gorumstest.EchoHandler("echo"))
		}
		return servers
	}
	call := func(t *testing.T, node *gorums.Node, timeout time.Duration) error {
		t.Helper()
		ctx := gorumstest.Context(t, timeout)
		_, err := mockcall.RemoteCall(ctx, node, "hello")
		return err
	}
	client := func(t *testing.T, srv *gorums.Server, opts ...gorums.DialOption) *gorums.Node {
		t.Helper()
		cfg, closeFn, err := gorums.NewConfig(gorums.NodeList([]string{srv.Addr()}),
			append([]gorums.DialOption{gorumstest.DialOptions(t)}, opts...)...)
		if err != nil {
			t.Fatalf("NewConfig: %v", err)
		}
		t.Cleanup(closeFn)
		return cfg[0]
	}

	t.Run("PeerRefused", func(t *testing.T) {
		servers := start(t)
		node := servers[0].PeerConfig().Node(2)
		var err error
		// Until the connection is ready, a call can fail for that reason
		// instead; the verifier's refusal follows once it is ready.
		if !gorumstest.WaitUntil(t, 5*time.Second, func() bool {
			err = call(t, node, time.Second)
			return status.Code(err) == codes.Unauthenticated
		}) {
			t.Fatalf("call to a refused peer: err = %v; want code %v", err, codes.Unauthenticated)
		}
		if want := "gorums: node 2 failed verification: connection does not use TLS"; !strings.Contains(err.Error(), want) {
			t.Errorf("call to a refused peer: err = %q; want it to contain %q", err, want)
		}
	})
	t.Run("RefusedPeerSeesReason", func(t *testing.T) {
		// This dialer performs no outbound identity check. The server
		// refuses its claim to be peer 2, and it records the inbound reason.
		servers := start(t)
		node := client(t, servers[0], gorums.WithMetadata(metadata.Pairs("gorums-node-id", "2")))
		_ = call(t, node, 500*time.Millisecond)
		const want = "gorums: node 2 failed verification: connection does not use TLS"
		var err error
		if !gorumstest.WaitUntil(t, 3*time.Second, func() bool {
			err = node.LastErr()
			return status.Code(err) == codes.Unauthenticated && strings.Contains(err.Error(), want)
		}) {
			t.Errorf("refused peer LastErr = %v; want code %v containing %q", err, codes.Unauthenticated, want)
		}
	})
	t.Run("UnknownPeerIDRefused", func(t *testing.T) {
		servers := start(t)
		node := client(t, servers[0], gorums.WithMetadata(metadata.Pairs("gorums-node-id", "99")))
		// The server refuses the stream, which ends with its status; the
		// call fails with it, and the client's node records it as its last
		// error.
		if err := call(t, node, 3*time.Second); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("call that claims an unknown node ID: err = %v; want code %v", err, codes.Unauthenticated)
		}
		if !gorumstest.WaitUntil(t, 3*time.Second, func() bool {
			return status.Code(node.LastErr()) == codes.Unauthenticated
		}) {
			t.Errorf("client node LastErr = %v; want code %v", node.LastErr(), codes.Unauthenticated)
		}
	})
	t.Run("ClientServed", func(t *testing.T) {
		servers := start(t)
		if err := call(t, client(t, servers[0]), 3*time.Second); err != nil {
			t.Errorf("call from a client that claims no node ID: %v", err)
		}
	})
}

// TestServerContextReceivedAt verifies that a handler and a server
// interceptor read the time at which the server read the request, and that
// the time excludes nothing: it is taken before the request waits behind
// earlier requests of its stream.
func TestServerContextReceivedAt(t *testing.T) {
	t.Run("PassedToHandlerAndInterceptor", func(t *testing.T) {
		payload, err := proto.Marshal(pb.String("x"))
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		var interceptorTime, handlerTime time.Time
		srv := gorums.NewServer(gorums.WithServerInterceptors(
			func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
				interceptorTime = ctx.ReceivedAt()
				return next(ctx, in, send)
			}))
		srv.RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, _ *gorums.Message, send func(proto.Message)) error {
			handlerTime = ctx.ReceivedAt()
			send(pb.String("ok"))
			return nil
		})
		want := time.Now().Add(-time.Hour)
		req := stream.Message_builder{Method: mock.TestMethod, Payload: payload}.Build()
		srv.HandleRequest(t.Context(), 0, req, want, func() {}, func(*stream.Message) {})
		if !interceptorTime.Equal(want) {
			t.Errorf("interceptor ReceivedAt = %v, want %v", interceptorTime, want)
		}
		if !handlerTime.Equal(want) {
			t.Errorf("handler ReceivedAt = %v, want %v", handlerTime, want)
		}
	})

	const hold = 200 * time.Millisecond

	// QueueWait sends two requests on one stream. The first handler holds the
	// stream without calling Release, so the second request waits for it.
	t.Run("QueueWait", func(t *testing.T) {
		tests := []struct {
			name    string
			release bool
			minWait time.Duration
			maxWait time.Duration
		}{
			{name: "HeldWithoutRelease", minWait: hold - 20*time.Millisecond, maxWait: time.Minute},
			{name: "ReleasedFirst", release: true, maxWait: hold / 2},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				waits := make(chan time.Duration, 1)
				srv := gorums.NewServer()
				srv.RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, in *gorums.Message, _ func(proto.Message)) error {
					if in.As[*pb.StringValue]().GetValue() == "first" {
						if tt.release {
							ctx.Release()
						}
						time.Sleep(hold)
						return nil
					}
					waits <- time.Since(ctx.ReceivedAt())
					return nil
				})
				addrs := gorumstest.Servers(t, 1, func(int) gorumstest.ServerIface { return srv })
				cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs), gorumstest.DialOptions(t))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(closeFn)
				node := cfg.Nodes()[0]
				mockcall.Unicast(t.Context(), node, "first").Async()
				mockcall.Unicast(t.Context(), node, "second").Async()
				got := gorumstest.Collect(t, 5*time.Second, 1, waits)[0]
				if got < tt.minWait || got > tt.maxWait {
					t.Errorf("wait = %v, want in [%v, %v]", got, tt.minWait, tt.maxWait)
				}
			})
		}
	})

	// LocalNode sends a request from a server to itself. The stamp is taken
	// when the call queues the request.
	t.Run("LocalNode", func(t *testing.T) {
		servers := gorumstest.LocalServers(t, 1)
		got := make(chan time.Time, 1)
		servers[0].RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, _ *gorums.Message, send func(proto.Message)) error {
			got <- ctx.ReceivedAt()
			send(pb.String("ok"))
			return nil
		})
		gorumstest.WaitForPeers(t, servers)
		before := time.Now()
		mockcall.MustRemoteCall(t, gorumstest.Context(t, 5*time.Second), servers[0].PeerConfig().Nodes()[0], "x")
		after := time.Now()
		at := gorumstest.Collect(t, 5*time.Second, 1, got)[0]
		if at.Before(before) || at.After(after) {
			t.Errorf("ReceivedAt = %v, want in [%v, %v]", at, before, after)
		}
	})
}

// TestServerLocalNodeLatency verifies that a call from a server to its own
// node updates that node's latency estimate.
func TestServerLocalNodeLatency(t *testing.T) {
	servers := gorumstest.LocalServers(t, 1)
	servers[0].RegisterHandler(mock.TestMethod, func(_ gorums.ServerContext, _ *gorums.Message, send func(proto.Message)) error {
		send(pb.String("ok"))
		return nil
	})
	gorumstest.WaitForPeers(t, servers)
	node := servers[0].PeerConfig().Nodes()[0]
	mockcall.MustRemoteCall(t, gorumstest.Context(t, 5*time.Second), node, "x")
	if got := node.Latency(); got < 0 {
		t.Errorf("Latency() = %v, want at least 0", got)
	}
}
