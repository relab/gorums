package gorums

import (
	"context"
	"log"

	"github.com/relab/gorums/internal/conn"
	"github.com/relab/gorums/internal/stream"
	"google.golang.org/grpc"
)

// serverOptions contains configuration options for creating a new Server.
type serverOptions struct {
	recvQueueSize   uint
	sendQueueSize   uint
	grpcOpts        []grpc.ServerOption
	connectCallback func(context.Context)
	interceptors    []ServerInterceptor
	requestTiming   func(RequestTiming)
	logger          *log.Logger // set by WithServerLogger; nil selects log.Default()
	// Peer management options
	myID             ID
	peerNodes        NodeSource   // Peers this server tracks and calls; set by WithPeers.
	onConfigChange   func(Config) // Callback registered via [WithPeerChange]; invoked after each connected-peer config change.
	listenAddr       string       // Listener address recorded by WithAddr; bound by ListenAndServe.
	outboundDialOpts []DialOption
}

// ServerOption configures a [Server].
type ServerOption func(*serverOptions)

// newServerOptions returns the default server options with opts applied in
// order, skipping nil options.
func newServerOptions(opts ...ServerOption) serverOptions {
	serverOpts := serverOptions{
		recvQueueSize: conn.DefaultRecvQueueSize,
		sendQueueSize: conn.DefaultSendQueueSize,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&serverOpts)
		}
	}
	if serverOpts.logger == nil {
		serverOpts.logger = log.Default()
	}
	return serverOpts
}

// WithServerRecvQueue sets the number of requests received on each inbound
// stream that can wait for the running handler. When that many are waiting,
// the stream's receive loop blocks, and with it the replies to the server's
// own calls that arrive on the same stream. A handler that waits for a reply
// from the sending peer before [ServerContext.Release] therefore blocks until
// its context ends if the peer fills the queue first. Dispatching the call
// before Release and waiting after it avoids this. The size must be positive;
// the option panics on 0.
func WithServerRecvQueue(size uint) ServerOption {
	checkQueueSize("WithServerRecvQueue", size)
	return func(o *serverOptions) {
		o.recvQueueSize = size
	}
}

// WithServerSendQueue sets the capacity of each per-node send queue of the
// server. A queue carries the server's requests to a peer and its replies to
// a caller. A request that finds the queue full returns [ErrSendQueueFull].
// A reply to a peer from [WithPeers], or to a client in
// [Server.ConnectedClients], is dropped and counted by [Node.DroppedReplies],
// because the server also sends requests to these nodes, and a reply that
// waited could stall both nodes. A reply to any other client waits for queue
// space. Larger values may increase throughput at the cost of higher latency.
// The size must be positive; the option panics on 0.
func WithServerSendQueue(size uint) ServerOption {
	checkQueueSize("WithServerSendQueue", size)
	return func(o *serverOptions) {
		o.sendQueueSize = size
	}
}

// WithGRPCServerOptions allows to set gRPC options for the server.
func WithGRPCServerOptions(opts ...grpc.ServerOption) ServerOption {
	return func(o *serverOptions) {
		o.grpcOpts = append(o.grpcOpts, opts...)
	}
}

// WithConnectCallback registers a callback function that will be called by the server
// whenever a node connects or reconnects to the server. This allows access to the node's
// stream context, which is passed to the callback function. The stream context can be
// used to extract the metadata and peer information, if available.
func WithConnectCallback(callback func(context.Context)) ServerOption {
	return func(so *serverOptions) {
		so.connectCallback = callback
	}
}

// WithServerInterceptors registers server-side interceptors to run for every incoming request.
// Interceptors are executed for each registered handler. Interceptors may modify both
// the request and/or response messages, or perform additional actions before or after
// calling the next handler in the chain. Interceptors are executed in the order they are
// provided: the first element is executed first, and the last element calls the actual
// server method handler.
func WithServerInterceptors(i ...ServerInterceptor) ServerOption {
	return func(opts *serverOptions) {
		opts.interceptors = append(opts.interceptors, i...)
	}
}

// RequestTiming describes one reply on the serving node's clock.
// RequestStart is the stream read time, or the submission time for a self-call.
// RecvQueue runs to the start of dispatch. Work runs from dispatch to the
// creation of this reply, including decoding, interceptors, and marshaling.
// SendQueue runs from reply creation to the start of the transport send and
// includes time waiting for queue space. A self-call has zero SendQueue.
type RequestTiming = stream.RequestTiming

// WithRequestTiming calls observe after each successful reply send or local
// delivery, including error replies. Streaming calls report each reply from
// the same dispatch start. A call that sends no reply produces no sample.
// The observer runs on the sending path and can run concurrently on different
// streams. It should return promptly. A nil observer disables timing.
func WithRequestTiming(observe func(RequestTiming)) ServerOption {
	return func(o *serverOptions) { o.requestTiming = observe }
}

// WithServerLogger sets the logger for the programming errors that the server
// detects in handlers and interceptors. One such error is a handler that
// returns an error after it calls send: the server discards that error and
// logs it. The default logger is [log.Default]. A logger that writes to
// [io.Discard] turns the logging off.
func WithServerLogger(logger *log.Logger) ServerOption {
	return func(opts *serverOptions) {
		opts.logger = logger
	}
}

// WithPeers configures the fixed set of peer servers for this server.
// myID is this server's own node ID and must be an entry in nodes.
//
// The peers become available from [Server.PeerConfig], and to handlers from
// [ServerContext.PeerConfig], backed by connections this server establishes
// using the given dial options. This is the configuration to invoke calls on.
// It includes the local node, so quorum thresholds count the local replica;
// calls to it are served in-process without a network round-trip. To observe
// which peers are currently connected, use [Server.ConnectedPeers].
//
// The returned option only records the peer set; the [NewServer] call that
// receives it panics if the node source is invalid, for example if it
// contains a duplicate or malformed address.
//
// If any node supplied through [NodeMap] implements [TLSIdentity], the server
// authenticates every peer, in both directions, before callbacks or handlers
// run. Every node must then supply a unique identity that a certificate SAN can
// match; see [TLSIdentity]. The servers must also use mutual TLS with the
// cluster's CA:
//   - Set the server's credentials with grpc.Creds in [WithGRPCServerOptions].
//     They must present this replica's certificate and verify client
//     certificates.
//   - Set the dialer's credentials in opts with [WithTransportCredentials].
//     They must present the same certificate. [NewServer] panics without them.
//   - Make each replica's certificate valid for both client and server
//     authentication.
//
// The server checks the certificate on each inbound stream that claims a peer
// ID, and on each connection that it dials to a peer. It does not check
// clients that claim no peer ID. If a check fails, the server refuses the
// stream or closes the connection. The dialer's calls then fail with
// codes.Unauthenticated, and its [Node.LastErr] reports the reason. The dialer
// waits a growing delay before each new attempt.
func WithPeers(myID ID, nodes NodeSource, opts ...DialOption) ServerOption {
	return func(o *serverOptions) {
		o.myID = myID
		o.peerNodes = nodes
		o.outboundDialOpts = append(o.outboundDialOpts, opts...)
	}
}

// WithPeerChange registers a callback for tracking changes to the server's
// connected peers. The callback may run at any time after registration.
// The [Config] passed to the callback always includes this server's own node.
//
// The callback must not call [Server.ConnectedPeers], [Server.ConnectedClients],
// [Server.WaitForPeers], [Server.WaitForClients], [Server.WaitForAll].
// Use it only to signal or copy, not for long work.
func WithPeerChange(callback func(Config)) ServerOption {
	return func(o *serverOptions) {
		o.onConfigChange = callback
	}
}

// WithAddr records the address that [Server.ListenAndServe] binds.
// It only stores the address; nothing is resolved or bound until
// [Server.ListenAndServe] is called.
func WithAddr(addr string) ServerOption {
	return func(o *serverOptions) {
		o.listenAddr = addr
	}
}

// WithStreamDedup makes each pair of peers share a single connection for
// calls in both directions instead of using one connection per direction.
// It applies only to the peer [Config] built by [WithPeers].
//
// The lower-ID peer of each pair owns the shared connection: it dials the
// higher-ID peer and re-establishes the connection whenever it drops. The
// higher-ID peer never dials; its calls are sent over the connection its
// peer opened, and fail with [ErrStreamDown] while that connection is down.
// Call [Server.WaitForAll] once at startup to wait until the shared
// connections are established before issuing calls.
func WithStreamDedup() ServerOption {
	return func(o *serverOptions) {
		o.outboundDialOpts = append(o.outboundDialOpts, conn.WithStreamDedup())
	}
}
