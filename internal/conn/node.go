package conn

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	"github.com/relab/gorums/internal/stream"
)

const nilAngleString = "<nil>"

// sharedNodeTransport derives a borrower transport from an inbound peer node,
// reusing the peer's channel, latency estimate, and server-space message-ID generator.
// It returns nil if the peer has no transport.
func sharedNodeTransport(peer *Node) *stream.Transport {
	transport := NodeTransport(peer)
	if transport == nil {
		return nil
	}
	return stream.NewSharedTransport(transport)
}

// ID is exported and documented as gorums.ID.
type ID = stream.ID

// Node is exported and documented as gorums.Node.
type Node struct {
	// Only assigned at creation.
	id   ID
	addr string
	mgr  *outboundManager // owning manager for this node

	// transport is fixed at construction, like id and addr; a node's channel
	// changes only behind the transport's shared channel reference.
	transport *stream.Transport

	// inboundMu guards liveChannels and the active-channel handoff in
	// attachStream. A peer may briefly have more than one live inbound stream
	// during connection churn; liveChannels holds their channels in attach
	// order, and the last one is the node's active channel.
	inboundMu    sync.Mutex
	liveChannels []*stream.InboundChannel
}

// newNode creates a Node with stable identity fields and its transport.
func newNode(id ID, addr string, mgr *outboundManager, transport *stream.Transport) *Node {
	return &Node{id: id, addr: addr, mgr: mgr, transport: transport}
}

// NodeTransport returns the node's transport, giving the call engine access to
// the send path ([stream.Transport.NextMsgID], [stream.Transport.Enqueue])
// without exposing those operations as methods on the public [Node] type. It is
// safe on a nil node. This is the seam between the connectivity layer and the
// call engine in the runtime.
func NodeTransport(n *Node) *stream.Transport {
	if n == nil {
		return nil
	}
	return n.transport
}

// nodeOptions contains configuration options for creating a new Node.
type nodeOptions struct {
	ID              ID
	SendQueueSize   uint
	RecvQueueSize   uint
	MsgIDGen        func() uint64
	Metadata        metadata.MD
	GRPCDialOptions []grpc.DialOption
	Credentials     credentials.TransportCredentials // optional; replaces the credentials in GRPCDialOptions
	Handler         stream.RequestHandler
	EagerReconnect  bool             // re-establish a lost stream proactively; see [stream.OutboundOptions]
	OnStreamChange  func()           // optional; invoked on outbound stream transitions
	Logger          *log.Logger      // optional; logs unmatched error replies
	Manager         *outboundManager // owning manager
}

// newOutboundNode creates a new node using the provided options. It establishes
// the connection (lazy dial) and initializes the outbound channel.
func newOutboundNode(addr string, opts nodeOptions) (*Node, error) {
	transport := stream.NewTransport(opts.ID, opts.MsgIDGen)
	n := newNode(opts.ID, addr, opts.Manager, transport)

	// Create gRPC connection to the node without connecting (lazy dial).
	// The node's credentials come last, so they replace any earlier ones.
	// Clip makes append copy the options that all nodes share, so that nodes
	// created concurrently never write to the same array.
	dialOpts := opts.GRPCDialOptions
	if opts.Credentials != nil {
		dialOpts = append(slices.Clip(dialOpts), grpc.WithTransportCredentials(opts.Credentials))
	}
	conn, err := grpc.NewClient(dialTarget(n.addr), dialOpts...)
	if err != nil {
		return nil, NodeError{nodeID: n.id, cause: err}
	}

	// Create outgoing context with metadata for this node's stream.
	md := opts.Metadata.Copy()
	ctx := metadata.NewOutgoingContext(context.Background(), md)

	// Create new outbound channel and establish gRPC node stream
	transport.StoreChannel(stream.NewOutboundChannel(ctx, n.id, conn, stream.OutboundOptions{
		SendQueueSize:  opts.SendQueueSize,
		RecvQueueSize:  opts.RecvQueueSize,
		Handler:        opts.Handler,
		Latency:        transport.Latency(),
		EagerReconnect: opts.EagerReconnect,
		OnStreamChange: opts.OnStreamChange,
		Logger:         opts.Logger,
	}))
	return n, nil
}

// newInboundNode creates a Node for a known peer or client without an active
// channel; the channel is attached when the peer's stream arrives.
func newInboundNode(id ID, addr string, msgIDGen func() uint64) *Node {
	return newNode(id, addr, nil, stream.NewTransport(id, msgIDGen))
}

// newLocalNode creates a Node that dispatches calls in-process, bypassing the
// network. It is used for the self-node when a server calls its own peers,
// which include itself. The provided handler serves requests directly without
// a gRPC round-trip. The logger may be nil.
func newLocalNode(id ID, addr string, msgIDGen func() uint64, handler stream.RequestHandler, recvQueueSize uint, logger *log.Logger, mgr *outboundManager) *Node {
	transport := stream.NewTransport(id, msgIDGen)
	n := newNode(id, addr, mgr, transport)
	transport.StoreChannel(stream.NewLocalChannel(id, handler, recvQueueSize, transport.Latency(), logger))
	return n
}

// newSharedNode creates a node that reuses the inbound peer node's channel and
// latency estimate. The shared node draws message IDs from the peer node's generator,
// i.e. the server-initiated ID space, so its request IDs cannot collide with
// the remote peer's client-initiated IDs on the same stream. Channel
// replacement on peer reconnect is observed through the shared channel reference.
func newSharedNode(peer *Node, addr string, mgr *outboundManager) *Node {
	return newNode(peer.id, addr, mgr, sharedNodeTransport(peer))
}

// IsInbound returns true if the node has an active inbound channel.
func (n *Node) IsInbound() bool {
	_, ok := n.activeChannel().(*stream.InboundChannel)
	return ok
}

// IsOutbound returns true if the node has an active outbound client channel.
func (n *Node) IsOutbound() bool {
	_, ok := n.activeChannel().(*stream.OutboundChannel)
	return ok
}

// IsShared reports whether the node borrows an inbound peer node's channel,
// as the higher-ID peer of a pair does under stream deduplication. Callers can
// use it to derive their own stream-topology statistics.
func (n *Node) IsShared() bool {
	return NodeTransport(n).IsShared()
}

// PendingCount returns the number of calls awaiting responses on the node's
// active channel.
func (n *Node) PendingCount() int {
	ch := n.activeChannel()
	if ch == nil {
		return 0
	}
	return ch.PendingCount()
}

// DroppedReplies returns the number of replies silently dropped on this
// node's active channel: back-channel or inbound replies with no response
// channel to report on, dropped because the send queue was full or the
// channel closed. Two-way requests are never counted, since their caller
// already observes the failure directly. Returns 0 if the node has no active
// channel.
func (n *Node) DroppedReplies() int64 {
	ch := n.activeChannel()
	if ch == nil {
		return 0
	}
	return ch.DroppedReplies()
}

// UnmatchedErrors returns the number of error replies from this node that no
// caller observed, on the node's active channel: replies that matched no
// pending call, and replies to calls whose contexts had ended. A server
// replies with an error even to a one-way call, when the request names a
// method it does not handle or cannot be decoded. These replies do not change
// the result of a call. The logger set with gorums.WithDialLogger, if any, logs
// each one. Returns 0 if the node has no active channel.
func (n *Node) UnmatchedErrors() int64 {
	ch := n.activeChannel()
	if ch == nil {
		return 0
	}
	return ch.UnmatchedErrors()
}

// isUp reports whether the node's transport can currently carry calls: a
// local in-process channel, an attached inbound stream, or an established
// outbound stream. It only reads atomics, so it is safe to call while
// holding locks.
func (n *Node) isUp() bool {
	ch := n.activeChannel()
	return ch != nil && ch.StreamUp()
}

// activeChannel returns the current transport's channel, or nil if the node
// has no transport or no attached channel.
func (n *Node) activeChannel() stream.Channel {
	return NodeTransport(n).LoadChannel()
}

// attachStream attaches a new inbound channel to the node when a peer connects
// and returns it, with a detach function to call when that stream ends.
//
// A peer may briefly have more than one live inbound stream: gRPC can open a
// second NodeStream over one connection during connection churn, and the server
// may register the streams in an order that does not match the client's
// creation order. The most recently attached live channel is the node's active
// channel; when the active one is detached, the next most recent live channel
// becomes active. Replies to requests received on a stream ride that stream's
// channel.
//
// detach removes the channel from the node without closing it. It is
// idempotent and returns true only when it removed the node's last live
// channel (the peer left the configuration).
func (n *Node) attachStream(streamCtx context.Context, inboundStream stream.InboundStream, opts stream.InboundOptions) (newCh *stream.InboundChannel, detach func() bool) {
	transport := NodeTransport(n)
	opts.Latency = transport.Latency()
	newCh = stream.NewInboundChannel(streamCtx, n.id, inboundStream, opts)
	n.inboundMu.Lock()
	n.liveChannels = append(n.liveChannels, newCh)
	transport.StoreChannel(newCh)
	n.inboundMu.Unlock()
	return newCh, func() bool {
		n.inboundMu.Lock()
		defer n.inboundMu.Unlock()
		i := slices.Index(n.liveChannels, newCh)
		if i < 0 {
			return false // already detached
		}
		n.liveChannels = slices.Delete(n.liveChannels, i, i+1)
		if len(n.liveChannels) == 0 {
			transport.StoreChannel(nil)
			return true
		}
		transport.StoreChannel(n.liveChannels[len(n.liveChannels)-1])
		return false
	}
}

// close this node.
func (n *Node) close() error {
	if n == nil {
		return nil
	}
	return NodeTransport(n).Close()
}

// ID returns the ID of n.
func (n *Node) ID() ID {
	if n != nil {
		return n.id
	}
	return 0
}

// Address returns n's network address as configured.
// It is not resolved to an IP address.
func (n *Node) Address() string {
	if n != nil {
		return n.addr
	}
	return nilAngleString
}

// Host returns n's host part of the address as configured.
// It returns the empty string if the address is a gRPC target.
func (n *Node) Host() string {
	if n == nil {
		return nilAngleString
	}
	host, _ := splitAddr(n.addr)
	return host
}

// Port returns n's port part of the address as configured.
// It returns the empty string if the address is a gRPC target.
func (n *Node) Port() string {
	if n != nil {
		_, port := splitAddr(n.addr)
		return port
	}
	return nilAngleString
}

// splitAddr returns the host and port of addr, or empty strings if addr is a
// gRPC target. [net.SplitHostPort] alone would split a target with one colon.
func splitAddr(addr string) (host, port string) {
	if !IsTarget(addr) {
		host, port, _ = net.SplitHostPort(addr)
	}
	return host, port
}

func (n *Node) String() string {
	if n != nil {
		return fmt.Sprintf("addr: %s", n.addr)
	}
	return nilAngleString
}

// Detail describes n as "node ID (address)" for diagnostics.
// If n has a last error (see [Node.LastErr]), Detail appends ": error".
func (n *Node) Detail() string {
	if n == nil {
		return nilAngleString
	}
	detail := fmt.Sprintf("node %d (%s)", n.id, n.addr)
	if err := n.LastErr(); err != nil {
		detail += fmt.Sprintf(": %v", err)
	}
	return detail
}

// LastErr returns the last error encountered (if any) for this node: a stream
// that could not be established, a failed send, or a broken receive.
//
// It reports current node health, not the outcome of any particular call: it is
// last-write-wins across concurrent requests and reverts to nil once traffic
// flows to the node again. After a refused stream, it reverts to nil only
// once the server accepts a new stream. Use the [ByLastError] comparator with
// [Config.Sort] to order nodes by whether they are currently failing.
func (n *Node) LastErr() error {
	if ch := n.activeChannel(); ch != nil {
		return ch.LastErr()
	}
	return nil
}

// Latency returns the current round-trip latency estimate for this node,
// computed as an exponentially weighted moving average with a
// smoothing factor of 0.2.
//
// The returned value has several important limits:
//   - It returns -1s until the first successful response is received; treat
//     negative values as "no data" rather than a real measurement.
//   - The estimate is only updated when there is active traffic. On an idle
//     node the value may be arbitrarily stale and will not reflect recent
//     changes in network conditions.
//   - Each new sample contributes 20% of the estimate. After a step change
//     in latency, the estimate reflects about two-thirds of the change after
//     five round trips, and about 90% after ten.
//
// Use the [ByLatency] comparator with [Config.Sort] to order nodes
// by their current observed latency.
func (n *Node) Latency() time.Duration {
	return NodeTransport(n).Latency().Load()
}

// MethodLatency returns this node's round-trip latency estimate for one RPC
// method, with the limits of [Node.Latency]. The method is the full name used
// by the generated code, for example "pkg.Service.Method".
func (n *Node) MethodLatency(method string) time.Duration {
	return NodeTransport(n).Latency().LoadMethod(method)
}

// ByID is exported and documented as gorums.ByID.
var ByID = func(a, b *Node) int {
	return cmp.Compare(a.id, b.id)
}

// ByLastError is exported and documented as gorums.ByLastError.
var ByLastError = func(a, b *Node) int {
	aErr := a.LastErr()
	bErr := b.LastErr()
	switch {
	case aErr != nil && bErr == nil:
		return 1
	case aErr == nil && bErr != nil:
		return -1
	default:
		return 0
	}
}

// ByLatency is exported and documented as gorums.ByLatency.
var ByLatency = func(a, b *Node) int {
	la, lb := a.Latency(), b.Latency()
	// Note: cmp.Compare alone would sort negative sentinel values first
	// (as the smallest numbers), making unmeasured nodes appear fastest.
	// The switch guards against that by pushing any negative value to the end.
	switch {
	case la < 0 && lb < 0:
		return 0
	case la < 0:
		return 1
	case lb < 0:
		return -1
	}
	return cmp.Compare(la, lb)
}
