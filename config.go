package gorums

import "github.com/relab/gorums/internal/conn"

// NodeSource is a set of nodes from which to build a configuration.
// Create a node source using [NodeList], [NodeMap], or [NodeMapFunc].
//
// The address of a node has one of these forms:
//   - A host and port, such as "node1:9000" or "10.0.0.5:9000". The host name
//     must resolve when the configuration is built.
//   - A gRPC target, such as "unix:///run/node1.sock" for a Unix socket. A
//     target starts with a scheme and "://". gRPC resolves the target when it
//     connects to the node.
//
// A target with the passthrough scheme hands an endpoint to a custom dialer.
// For "passthrough:///wss://example.org/node1", a dialer set with
// [grpc.WithContextDialer] receives "wss://example.org/node1".
// An endpoint with a query or an escaped character must be escaped with
// [net/url.PathEscape], because gRPC decodes the endpoint and drops a query.
//
// An application can add a scheme with
// [google.golang.org/grpc/resolver.Register].
//
// Each node must have a different address. Gorums compares hosts and ports by
// IP address, and targets as text.
type NodeSource = conn.NodeSource

// NodeAddress is a node type whose Addr method returns the node's network
// address. [NodeMap] maps node IDs to NodeAddress values.
type NodeAddress = conn.NodeAddress

// TLSIdentity supplies the expected name in a peer's verified TLS certificate.
// A node type passed to [NodeMap] or returned by the function of [NodeMapFunc]
// may implement it in addition to [NodeAddress] to enable authentication of
// the peers configured by [WithPeers] and of the servers dialed by [NewConfig].
//
// An identity with a URI scheme matches only a URI SAN with the same canonical
// form. Any other identity must be a DNS name, and matches only a DNS SAN,
// without regard to case. Wildcard DNS SANs, IP SANs, and the Common Name
// never establish identity. Every node in an authenticated peer set must
// supply a unique identity that a certificate SAN can match. [NewServer]
// panics, and [NewConfig] returns an error, for an empty or duplicate
// identity, a wildcard DNS name, a network address such as "10.0.0.1" or
// "localhost:9000", and text that is not printable ASCII. They do the same
// when the dialer's credentials are not set with [WithTransportCredentials].
type TLSIdentity = conn.TLSIdentity

// NodeMap returns a NodeSource containing the provided mapping from
// application-specific IDs to types implementing NodeAddress.
// Node IDs must be greater than 0. It captures each node's address and, when
// the node implements [TLSIdentity], its expected certificate identity.
// Later changes to the map or its node values do not affect the source.
// Identities enable verification when the source is passed to [WithPeers],
// [NewConfig], or [Config.Extend], which then require
// [WithTransportCredentials]. A dialed server must present a verified
// certificate with the node's identity. Otherwise, the connection closes before
// it carries any stream, and calls to the node fail with codes.Unauthenticated.
func NodeMap[T NodeAddress](nodes map[ID]T) NodeSource {
	return conn.NodeMap(nodes)
}

// NodeMapFunc returns a NodeSource that gives the node at addrs[i] the ID
// i+1. It suits a list in which a node's position is its ID, such as the
// listeners of local servers; use [NodeList] for a list that several
// processes share. NodeMapFunc calls fn once per node, in list order, to make
// the node from its ID and address. A node may implement [TLSIdentity], as
// with [NodeMap]. A nil fn makes address-only nodes. If fn returns nil or a
// node with another address, [NewConfig], [Config.Extend], and [WithPeers]
// report an error for the source.
func NodeMapFunc(addrs []string, fn func(id ID, addr string) NodeAddress) NodeSource {
	return conn.NodeMapFunc(addrs, fn)
}

// NodeList returns a NodeSource for the given addresses. It assigns node IDs
// in sorted address order, starting after the highest ID in the
// configuration's connection pool, or at 1 for a new pool. Processes that list
// the same addresses in any order thus assign the same IDs. NodeList copies
// the list.
func NodeList(addrsList []string) NodeSource {
	return conn.NodeList(addrsList)
}

// ID identifies a node. The application chooses the IDs of configured nodes
// with [NodeMap], or [NodeList] assigns them in sorted address order. Servers
// configured with [WithPeers] must agree on the ID of each peer, because a
// server announces its own ID when it connects. ID 0 is reserved:
// it marks a handler-only server and a client that announces no ID. A server
// assigns IDs from 2^20 upward to back-channel clients, skipping configured
// IDs. Under [WithStreamDedup], the peer with the lower ID dials the other.
type ID = conn.ID

// Node is a client-side handle to a server. [NewConfig] creates the nodes of a
// configuration, and [Config.Node] returns the node with a given ID.
type Node = conn.Node

// ByID compares nodes by their identifier in increasing order.
// It is compatible with [slices.SortFunc] and [Config.Sort].
var ByID = conn.ByID

// ByLastError compares nodes by their [Node.LastErr] status.
// Nodes with no error sort before nodes with an error. LastErr reverts to nil
// once traffic flows again, so this orders nodes by whether they are failing
// now.
// It is compatible with [slices.SortFunc] and [Config.Sort].
var ByLastError = conn.ByLastError

// ByLatency compares nodes by their current latency estimate in ascending order.
// Nodes with no measurement yet (negative latency value) sort after nodes with a
// measurement. It is compatible with [slices.SortFunc] and [Config.Sort].
var ByLatency = conn.ByLatency

// Config is an ordered set of nodes on which to invoke quorum calls and
// multicasts. Create one with [NewConfig]. Methods such as [Config.Add] and
// [Config.Remove] return a new Config and leave the receiver unchanged. Treat a
// Config as immutable.
type Config = conn.Config

// NewConfig returns a new [Config] based on the provided nodes and dial
// options, and a function that closes the configuration's connection pool.
//
// The returned configuration and every configuration derived from it, for
// example with [Config.Extend], [Config.Remove], or [Config.Sort], share one
// connection pool. Only the returned close function closes that pool, and it
// closes every node in it, including nodes that [Config.Extend] added later.
// After the close function returns:
//   - calls to the pool's nodes fail with an Unavailable "node closed" error;
//   - [Config.Extend] on any configuration in the pool returns an error.
//
// One exception: a node that runs in-process, or that reuses a server's
// inbound stream, owns no connection, so calls to it still work.
//
// The close function is idempotent and safe for concurrent use; every call
// returns after the nodes are closed. It returns no error, because closing a
// connection has no failure that a caller can act on.
//
// On error, NewConfig returns a nil configuration and a nil close function.
//
// Example:
//
//	cfg, closeFn, err := NewConfig(
//	    gorums.NodeList([]string{"localhost:8080", "localhost:8081", "localhost:8082"}),
//	    gorums.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
//	)
//	if err != nil {
//	    return err
//	}
//	defer closeFn()
func NewConfig(nodes NodeSource, opts ...DialOption) (Config, func(), error) {
	return conn.NewConfig(nodes, opts...)
}
