package gorums

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/relab/gorums/internal/conn"
	"github.com/relab/gorums/internal/impl"
	"github.com/relab/gorums/internal/stream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type (
	// Handler handles a request and sends its responses with send. A unary
	// handler calls send once, a streaming handler calls send once for each
	// response, and a one-way handler never calls send.
	// If a unary or streaming handler returns an error before it calls send,
	// the caller receives the error as the call's reply. Returning an error
	// after calling send is a programming error, because a reply has already
	// been sent; the server logs the error and discards it.
	Handler func(ctx ServerContext, in *Message, send func(proto.Message)) error
	// ServerInterceptor wraps the handler of every registered method. It may
	// inspect or modify the request before it calls next to continue the
	// chain. To observe or modify responses, it passes next its own send
	// function, which receives each response and passes it on to send. To
	// reject a request, it returns an error without calling next.
	// Returning an error after a response was sent is a programming error,
	// because a reply has already been sent; the server logs the error and
	// discards it.
	ServerInterceptor func(ctx ServerContext, in *Message, send func(proto.Message), next Handler) error
)

// Server serves Gorums calls on registered handlers, and can call its peers
// and connected clients.
type Server struct {
	srv          *stream.Server
	grpcServer   *grpc.Server
	handlers     map[string]Handler // registered handlers, wrapped in the interceptors
	registered   map[string]Handler // registered handlers, without the interceptors
	interceptors []ServerInterceptor
	logger       *log.Logger // logs programming errors in handlers; never nil
	im           *conn.InboundManager

	mu         sync.Mutex   // guards lis
	lis        net.Listener // active listener; set by Serve, ListenAndServe, or NewLocalServers
	listenAddr string       // address ListenAndServe binds; derived from the WithPeers self address
	outbound   Config       // outbound config; nil if WithPeers was not used
	closePeers func()       // closes outbound's pool; nil if WithPeers was not used
}

// NodeID returns this server's own [Config] node ID, as configured with
// [WithPeers]. It returns 0 if [WithPeers] was not used.
func (s *Server) NodeID() ID {
	return s.im.NodeID()
}

// ConnectedPeers returns the subset of [Server.PeerConfig] whose peers are
// currently connected. A peer is connected while this server has an open
// stream on which it can call that peer. The configuration always includes the
// local node, and it equals [Server.PeerConfig] when all peers are connected.
// A returned configuration remains valid across connectivity changes.
func (s *Server) ConnectedPeers() Config {
	return s.im.ConnectedPeers()
}

// ConnectedClients returns a [Config] of the clients currently connected to
// this server that can receive back-channel calls. An empty (non-nil)
// configuration is returned when no clients are connected. A returned
// configuration remains valid across connectivity changes.
func (s *Server) ConnectedClients() Config {
	return s.im.ConnectedClients()
}

// WaitForPeers blocks until cond returns true for the current connected-peer
// [Config] (the same view as [Server.ConnectedPeers]), or until ctx is
// cancelled or the server is stopped. cond runs while an internal lock is
// held, so it must not call [Server.ConnectedPeers] or other blocking
// methods; use it only to inspect the given [Config].
func (s *Server) WaitForPeers(ctx context.Context, cond func(Config) bool) error {
	return s.im.WaitForPeers(ctx, cond)
}

// WaitForClients blocks until cond returns true for the current
// connected-client [Config] (the same view as [Server.ConnectedClients]),
// or until ctx is cancelled or the server is stopped. cond runs while an
// internal lock is held, so it must not call [Server.ConnectedClients] or
// other blocking methods; use it only to inspect the given [Config].
func (s *Server) WaitForClients(ctx context.Context, cond func(Config) bool) error {
	return s.im.WaitForClients(ctx, cond)
}

// NewServer returns a new server that is not yet listening for connections.
// Call [Server.Serve] or [Server.ListenAndServe] to start it.
//
// The server keeps track of its connected clients that can receive
// back-channel calls; see [Server.ConnectedClients]. To also track and call
// other servers, use the [WithPeers] option.
//
// A client that answers calls from the servers it dials does not listen
// itself. Instead, it passes a Server with its handlers to [NewConfig] using
// the [WithBackChannel] dial option.
//
// NewServer panics on an invalid peer configuration, such as an invalid peer
// address or a duplicate node.
func NewServer(opts ...ServerOption) *Server {
	s, err := newServer(opts...)
	if err != nil {
		panic(err.Error())
	}
	return s
}

// newServer builds the [Server] that [NewServer] returns, reporting an invalid
// peer configuration as an error instead of panicking.
func newServer(opts ...ServerOption) (*Server, error) {
	serverOpts := newServerOptions(opts...)
	if serverOpts.hasPeers && serverOpts.peerNodes == nil {
		return nil, fmt.Errorf("gorums: WithPeers requires a non-nil node source")
	}
	verify, err := conn.NewPeerVerifier(serverOpts.peerNodes)
	if err != nil {
		return nil, err
	}
	var myID ID
	if serverOpts.peerNodes != nil {
		if myID, err = conn.SelfID(serverOpts.peerNodes, serverOpts.self); err != nil {
			return nil, err
		}
	}
	// Allocate s first so it can serve as the self-node handler for the [conn.InboundManager].
	// HandleRequest only accesses s.handlers, s.interceptors, and s.logger, which are
	// set below before NewInboundManager is called, so the reference is safe to pass.
	s := &Server{
		grpcServer:   grpc.NewServer(serverOpts.grpcOpts...),
		handlers:     make(map[string]Handler),
		registered:   make(map[string]Handler),
		interceptors: serverOpts.interceptors,
		logger:       serverOpts.logger,
		listenAddr:   listenAddr(serverOpts.self),
	}
	im, err := conn.NewInboundManager(
		myID,
		serverOpts.peerNodes,
		serverOpts.sendQueueSize,
		serverOpts.recvQueueSize,
		serverOpts.onConfigChange,
		s,
		verify,
	)
	if err != nil {
		s.grpcServer.Stop()
		return nil, err
	}
	s.im = im
	s.srv = stream.NewServer(serverOpts.connectCallback, s.im)
	stream.RegisterGorumsServer(s.grpcServer, s.srv)
	if serverOpts.peerNodes != nil {
		cfg, closePeers, err := s.newPeerConfig(serverOpts.peerNodes, serverOpts.outboundDialOpts)
		if err != nil {
			s.grpcServer.Stop()
			return nil, err
		}
		s.outbound = cfg
		s.closePeers = closePeers
		s.im.SetPeerConfig(cfg)
	}
	return s, nil
}

// newPeerConfig builds the outbound [Config] this server uses to call other
// servers, and the function that closes its connection pool. It installs the
// server as the back-channel request handler so the remote can dispatch
// requests back over the same connection.
func (s *Server) newPeerConfig(nodes NodeSource, dialOpts []DialOption) (Config, func(), error) {
	opts := append([]DialOption{withServer(s)}, dialOpts...)
	return NewConfig(nodes, opts...)
}

// RegisterHandler registers the server handler for the given method. The
// server's interceptors wrap the handler. Applications can use it to
// register handlers for back-channel calls.
func (s *Server) RegisterHandler(method string, handler Handler) {
	s.registered[method] = handler
	s.handlers[method] = chainInterceptors(handler, s.interceptors...)
}

// Handler returns the handler registered for method, without the server's
// interceptors, and reports whether a handler is registered for method.
// An application calls it to run a method's handler outside a call, for
// example to apply a request that a replication protocol has ordered. The
// caller provides the handler's arguments: a [ServerContext] with only its
// Context set, and a [Message] with only its Proto set.
func (s *Server) Handler(method string) (Handler, bool) {
	handler, ok := s.registered[method]
	return handler, ok
}

// chainInterceptors composes the provided interceptors around the final Handler and
// returns a Handler that executes the chain. The execution order is the same as the
// order of the interceptors in the slice: the first element is executed first, and
// the last element calls the final handler (the server method).
func chainInterceptors(final Handler, interceptors ...ServerInterceptor) Handler {
	if len(interceptors) == 0 {
		return final
	}
	handler := final
	for _, curr := range slices.Backward(interceptors) {
		next := handler
		handler = func(ctx ServerContext, in *Message, send func(proto.Message)) error {
			return curr(ctx, in, send, next)
		}
	}
	return handler
}

// HandleRequest dispatches a request received on a stream to the handler
// registered for its method. It bridges stream multiplexing and the server's
// handlers. It acts as the default interceptor, the first and last handler
// in the chain.
//
// HandleRequest calls release only when the handler or an interceptor calls
// [ServerContext.Release]. Otherwise the caller releases the request when
// HandleRequest returns, so that the stream's next request can run on the
// same goroutine.
//
// It is exported for internal use only; applications should not call it.
func (s *Server) HandleRequest(ctx context.Context, senderID ID, reqMsg *stream.Message, receivedAt time.Time, release func(), send func(*stream.Message)) {
	srvCtx := ServerContext{
		Context:    ctx,
		senderID:   senderID,
		receivedAt: receivedAt,
		release:    release,
		srv:        s,
	}

	handler, ok := s.handlers[reqMsg.GetMethod()]
	if !ok {
		send(stream.NewResponse(reqMsg, nil, status.Errorf(codes.Unimplemented, "no handler registered for method %s", reqMsg.GetMethod())))
		return
	}

	msg, err := impl.UnmarshalRequest(reqMsg)
	if err != nil {
		send(stream.NewResponse(reqMsg, nil, err))
		return
	}

	call := &inboundCall{in: Message{Proto: msg, Message: reqMsg, receiver: s.NodeID()}, send: send}
	s.runHandler(handler, srvCtx, call)
}

// Apply runs the handler registered for req's method, as for a call that the
// server received, and returns the handler's first response, or its error. An
// application uses Apply to run a request that it stored or ordered, for
// example a request that a replication protocol decided. It decodes the
// request with [UnmarshalRequest].
//
// Apply runs the handler without the server's interceptors. They ran on the
// server that received the request, and running them again would run an
// interceptor that stores or orders the request again. Therefore apply only
// requests that came through the server's interceptors.
//
// The handler gets req, and a [ServerContext] as for a call:
//   - its context is ctx, with req's metadata as incoming metadata;
//   - [ServerContext.SenderID] returns the ID of the server that received the
//     request, as [Message.MarshalRequest] recorded it, or 0 for a request
//     that no server received, such as one from [NewRequest];
//   - [ServerContext.ReceivedAt] returns the time of the call to Apply;
//   - [ServerContext.Release] does nothing, since no stream waits;
//   - [ServerContext.PeerConfig] and the other accessors work as for a call.
//
// Apply follows the reply rules of a call: an error that the handler returns
// after a response is a programming error, which the server logs and
// discards. A method without a handler returns a [codes.Unimplemented] error.
func (s *Server) Apply(ctx context.Context, req *Message) (proto.Message, error) {
	if req == nil || req.Message == nil {
		return nil, status.Error(codes.InvalidArgument, "gorums: apply: the request has no method")
	}
	handler, ok := s.registered[req.GetMethod()]
	if !ok {
		return nil, status.Errorf(codes.Unimplemented, "no handler registered for method %s", req.GetMethod())
	}
	call := &inboundCall{in: *req, result: &appliedResult{}}
	if call.in.Proto == nil {
		msg, err := impl.UnmarshalRequest(req.Message)
		if err != nil {
			return nil, err
		}
		call.in.Proto = msg
	}
	srvCtx := ServerContext{
		Context:    req.AppendToIncomingContext(ctx),
		senderID:   req.receiver,
		receivedAt: time.Now(),
		srv:        s,
	}
	s.runHandler(handler, srvCtx, call)
	return call.result.take()
}

// runHandler runs handler for call and passes the handler's result to
// [inboundCall.reply]: each response that the handler sends, or the error that
// it returns before it sends a response. An error that the handler returns
// after a response is a programming error, which the server logs and discards.
func (s *Server) runHandler(handler Handler, srvCtx ServerContext, call *inboundCall) {
	err := handler(srvCtx, &call.in, func(resp proto.Message) {
		call.sent.Store(true)
		call.reply(resp, nil)
	})
	if err == nil {
		return
	}
	if call.sent.Load() {
		s.logger.Printf("gorums: programming error: the handler for %s returned an error after it called send; the error is discarded: %v",
			call.in.GetMethod(), err)
		return
	}
	call.reply(nil, err)
}

// inboundCall holds the state of one request in [Server.HandleRequest] or
// [Server.Apply]. It keeps the request and the sent flag in one allocation.
type inboundCall struct {
	in     Message
	sent   atomic.Bool           // set when the handler calls send
	send   func(*stream.Message) // a call: sends a reply on the call's stream
	result *appliedResult        // Server.Apply: keeps the reply instead
}

// reply sends resp, or err if it is not nil, as a reply to the call, or keeps
// it as the result of [Server.Apply].
func (c *inboundCall) reply(resp proto.Message, err error) {
	if c.result != nil {
		c.result.keep(resp, err)
		return
	}
	c.send(stream.NewResponse(c.in.Message, resp, err))
}

// appliedResult is the result of a handler that [Server.Apply] runs: its first
// response or its error. It ignores replies after [appliedResult.take], which
// a handler can only send from a goroutine that outlives it.
type appliedResult struct {
	mu   sync.Mutex
	done bool // set by the first reply or by take
	resp proto.Message
	err  error
}

// keep keeps resp and err unless the result already has a reply.
func (r *appliedResult) keep(resp proto.Message, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.done {
		r.done = true
		r.resp, r.err = resp, err
	}
}

// take returns the result and ignores later replies.
func (r *appliedResult) take() (proto.Message, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done = true
	return r.resp, r.err
}

// Serve serves on the externally supplied listener and records it so that
// [Server.Addr] reports its address and [Server.Stop] closes it. The server
// takes lifecycle responsibility for the listener once Serve is called: Stop
// closes it even though gRPC also closes it when Serve returns.
//
// For a server with [WithPeers], the listener must accept the connections that
// the peers dial to the server's own address.
func (s *Server) Serve(listener net.Listener) error {
	s.setListener(listener)
	return s.grpcServer.Serve(listener)
}

// ListenAndServe listens on the address that [WithPeers] gives as the
// server's own address, and serves on it. The host part of that address
// selects the interfaces:
//   - An IP address, such as "10.0.0.5:9000", or the name localhost: the
//     server listens on that address only.
//   - Any other host name, such as "node1:9000": the server listens on the
//     port on every interface, as for ":9000". A host can resolve its own
//     name to a loopback address that its peers cannot reach, such as the
//     127.0.1.1 that Debian maps the host name to in /etc/hosts.
//
// When the server was created by [NewLocalServers], it serves on the
// preallocated listener instead.
// It returns an error if the server has no peers, or the bind error if the
// address cannot be bound.
func (s *Server) ListenAndServe() error {
	s.mu.Lock()
	lis := s.lis
	s.mu.Unlock()
	if lis == nil {
		if s.listenAddr == "" {
			return fmt.Errorf("gorums: ListenAndServe requires a peer address; use WithPeers")
		}
		var err error
		lis, err = net.Listen("tcp", s.listenAddr)
		if err != nil {
			return err
		}
		s.setListener(lis)
	}
	return s.grpcServer.Serve(lis)
}

// listenAddr returns the address that [Server.ListenAndServe] binds for the
// server's own address self, by the host rule that ListenAndServe documents.
// An empty self returns the empty string.
func listenAddr(self string) string {
	host, port, err := net.SplitHostPort(self)
	if err != nil || host == "" || strings.EqualFold(host, "localhost") {
		return self
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return self // an IP address, also an IPv6 address with a zone
	}
	return net.JoinHostPort("", port)
}

// setListener records lis as the server's active listener.
func (s *Server) setListener(lis net.Listener) {
	s.mu.Lock()
	s.lis = lis
	s.mu.Unlock()
}

// Addr returns the bound listener address once the server has a listener.
// Before binding, it returns the address that [Server.ListenAndServe] binds.
// A server without a listener or peers returns the empty string.
func (s *Server) Addr() string {
	s.mu.Lock()
	lis := s.lis
	s.mu.Unlock()
	if lis != nil {
		return lis.Addr().String()
	}
	return s.listenAddr
}

// PeerConfig returns the [Config] of the peers configured with [WithPeers],
// or nil if [WithPeers] was not used. Calls on the returned [Config] reach
// the peers over connections this server establishes; calls on the local
// node are served in-process. With [WithStreamDedup], calls may fail with
// [ErrStreamDown] until the peers they target have connected. Wait for them
// with [Server.WaitForPeers] and [Server.AllPeersConnected].
func (s *Server) PeerConfig() Config {
	return s.outbound
}

// AllPeersConnected reports whether connected holds every peer of
// [Server.PeerConfig]. It is a condition for [Server.WaitForPeers], which
// then waits until all peers are connected:
//
//	err := srv.WaitForPeers(ctx, srv.AllPeersConnected)
func (s *Server) AllPeersConnected(connected Config) bool {
	return connected.Size() == s.outbound.Size()
}

// GracefulStop stops the server after it has handled every request it has
// received, and then closes the peer [Config] built by [WithPeers]. This
// includes one-way requests, requests that peers sent on streams that this
// server dialed, and calls that the server sent to its own node.
//
// GracefulStop first unblocks [Server.WaitForPeers] and
// [Server.WaitForClients] with [ErrStopped]. It then refuses new streams, tells
// clients to stop sending, and stops sending on the streams that it dialed. A
// two-way call on a stream whose replying side has stopped sending fails with
// [ErrStreamDown].
//
// GracefulStop waits until every handler has returned, even one that ignores
// its context. To bound the wait, call [Server.Stop] from another goroutine;
// it cancels the contexts of the stream handlers.
func (s *Server) GracefulStop() {
	s.im.Close()
	s.grpcServer.GracefulStop()
	if s.closePeers != nil {
		conn.DrainPool(s.outbound)
		s.closePeers()
	}
}

// Stop stops the server immediately and releases its resources. It unblocks any
// [Server.WaitForPeers] and [Server.WaitForClients] callers, stops the gRPC
// server, closes the listener owned by [Server.Serve], [Server.ListenAndServe],
// or [NewLocalServers], and closes the peer [Config]. It stops without waiting
// for in-flight RPCs, since one-way methods do not respond. Stop is safe to call
// before serving starts, and safe to call more than once.
func (s *Server) Stop() {
	// Unblock any WaitForPeers / WaitForClients callers.
	s.im.Close()
	s.grpcServer.Stop()
	s.mu.Lock()
	lis := s.lis
	s.mu.Unlock()
	if lis != nil {
		_ = lis.Close()
	}
	if s.closePeers != nil {
		s.closePeers()
	}
}

// ServerContext is the context a Gorums server passes to a handler.
// Requests on one stream run one at a time until the handler calls
// [ServerContext.Release] or returns.
type ServerContext struct {
	context.Context
	senderID   ID
	receivedAt time.Time
	release    func()
	srv        *Server
}

// SenderID returns the ID of the node that sent the request, as this server
// identifies that node:
//   - a peer configured with [WithPeers] has its configured ID;
//   - a back-channel client has the ID that this server assigned to it, as in
//     [Server.ConnectedClients]; the ID changes when the client reconnects;
//   - a request on a connection that this server dialed has the dialed
//     node's ID;
//   - a request that this server sends to itself has this server's own ID;
//   - a request that [Server.Apply] runs has the ID of the server that received
//     it, as [Message.MarshalRequest] recorded it.
//
// SenderID returns 0 for a regular client that announces no ID.
// A nonzero ID outside the server's peer configuration is an unknown peer ID.
// The server handles a stream that claims an unknown peer ID as follows:
//   - With TLS peer identities configured through [WithPeers], the server
//     refuses the stream before any handler runs.
//   - Without TLS peer identities, the server serves the stream as an untracked
//     client, and SenderID returns 0.
//
// The sender is the last hop: when a message travels through several nodes,
// SenderID identifies the node that forwarded it. The sender asserts its ID
// when it connects. A server whose peers declare [TLSIdentity] authenticates
// every peer, both on the streams that peers open and on the connections that
// it dials.
func (ctx *ServerContext) SenderID() ID {
	return ctx.senderID
}

// ReceivedAt returns the time at which this server read the request from its
// stream. Use time.Since(ctx.ReceivedAt()) to get the time that the request
// waited for earlier requests of the same stream.
func (ctx *ServerContext) ReceivedAt() time.Time {
	return ctx.receivedAt
}

// Release ends the ordered part of the handler and lets the next request on
// this handler's stream start. Code before Release runs in FIFO order for the
// requests of one stream: they pass it one at a time, in the order that the
// sender sent them. A new stream of the same sender is an ordering boundary:
// a request from the older stream may overlap with, or start after, a request
// from the stream that replaced it. Code after Release runs concurrently with
// the handlers of later requests, so it must protect shared state, for example
// with a mutex. A mutex gives mutual exclusion but not arrival order. A handler
// that does not call Release releases when it returns.
//
// To keep a nested call in FIFO order, dispatch it before Release and wait for
// it after Release, for example with [OnewayCall.Async] or [Call.Async];
// both send before they return. A call dispatched
// after Release may overtake the same call from the next request's handler. A
// reply that the handler waits for before Release arrives only while the
// stream's dispatch queue has room (see [WithServerRecvQueue]). It is safe to call
// Release multiple times.
func (ctx *ServerContext) Release() {
	if ctx.release != nil {
		ctx.release()
	}
}

// PeerConfig returns the [Config] of the peers configured with [WithPeers],
// or nil if [WithPeers] was not used. It is the same configuration as
// [Server.PeerConfig], so a handler can fan out calls to the server's peers.
// Calls on it follow the ordering rule of [ServerContext.Release]: dispatch a
// call before Release to keep it in FIFO order, and wait for its responses
// after Release, so that the next request on this stream can start meanwhile.
func (ctx *ServerContext) PeerConfig() Config {
	if ctx.srv == nil {
		return nil
	}
	return ctx.srv.PeerConfig()
}

// ConnectedPeers returns the subset of [ServerContext.PeerConfig] whose peers
// are currently connected. A peer is connected while this server has an open
// stream on which it can call that peer. The configuration always includes the
// local node, and it equals [ServerContext.PeerConfig] when all peers are
// connected. A returned configuration remains valid across connectivity changes.
func (ctx *ServerContext) ConnectedPeers() Config {
	if ctx.srv == nil {
		return nil
	}
	return ctx.srv.ConnectedPeers()
}

// ConnectedClients returns a [Config] of the clients currently connected to
// this server that can receive back-channel calls. An empty (non-nil)
// configuration is returned when no clients are connected. A returned
// configuration remains valid across connectivity changes.
func (ctx *ServerContext) ConnectedClients() Config {
	if ctx.srv == nil {
		return nil
	}
	return ctx.srv.ConnectedClients()
}

// Compile-time assertion: Server implements [stream.RequestHandler].
var _ stream.RequestHandler = (*Server)(nil)
