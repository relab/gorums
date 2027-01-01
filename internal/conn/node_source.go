package conn

import (
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"google.golang.org/grpc/resolver"
)

// NodeSource is exported and documented as gorums.NodeSource.
type NodeSource interface {
	newConfig(nodeRegistry) (Config, error)
	// addrs returns the address of each node, keyed by the ID the node gets in
	// a registry whose next free ID is nextID.
	addrs(nextID ID) map[ID]string
	// nodeMap returns the captured, explicitly numbered node records, or nil
	// for a source whose IDs are assigned when the configuration is built.
	nodeMap() nodeMap
}

// nodeRegistry abstracts the node management operations required to build a Config.
// Implemented by [outboundManager] and [InboundManager].
type nodeRegistry interface {
	Nodes() []*Node
	// newNode creates the node with the given ID. A non-nil verify checks the
	// remote end of each stream that the node dials.
	newNode(id ID, addr string, verify PeerVerifier) (*Node, error)
}

// NodeAddress is exported and documented as gorums.NodeAddress.
type NodeAddress interface {
	Addr() string
}

// TLSIdentity is exported and documented as gorums.TLSIdentity.
type TLSIdentity interface {
	TLSIdentity() string
}

// NodeMap is exported and documented as gorums.NodeMap.
func NodeMap[T NodeAddress](nodes map[ID]T) NodeSource {
	nm := make(nodeMap, len(nodes))
	for id, node := range nodes {
		nm[id] = newNodeAddress(node)
	}
	return nm
}

// NodeMapFunc is exported and documented as gorums.NodeMapFunc.
func NodeMapFunc(addrs []string, fn func(id ID, addr string) NodeAddress) NodeSource {
	nm := make(nodeMap, len(addrs))
	for i, addr := range addrs {
		id := ID(i + 1)
		if fn == nil {
			nm[id] = nodeAddress{addr: addr}
			continue
		}
		node := fn(id, addr)
		if node == nil || node.Addr() != addr {
			// Keep addr, so the node's position still matches a self address;
			// newConfig reports err.
			nm[id] = nodeAddress{addr: addr, err: fmt.Errorf("gorums: node %d must use address %q", id, addr)}
			continue
		}
		nm[id] = newNodeAddress(node)
	}
	return nm
}

// newNodeAddress returns a snapshot of node's address and, when node
// implements [TLSIdentity], its identity.
func newNodeAddress(node NodeAddress) nodeAddress {
	addr := nodeAddress{addr: node.Addr()}
	if identity, ok := node.(TLSIdentity); ok {
		addr.identity = identity.TLSIdentity()
		addr.hasIdentity = true
	}
	return addr
}

// nodeAddress holds a snapshot of a node's address and optional TLS identity.
type nodeAddress struct {
	addr        string
	identity    string
	hasIdentity bool
	err         error // set by NodeMapFunc for a node without the listed address
}

type nodeMap map[ID]nodeAddress

func (nm nodeMap) nodeMap() nodeMap { return nm }

// hasIdentity reports whether any node declared [TLSIdentity], even if empty.
func (nm nodeMap) hasIdentity() bool {
	for _, node := range nm {
		if node.hasIdentity {
			return true
		}
	}
	return false
}

func (nm nodeMap) addrs(ID) map[ID]string {
	addrs := make(map[ID]string, len(nm))
	for id, node := range nm {
		addrs[id] = node.addr
	}
	return addrs
}

func (nm nodeMap) newConfig(registry nodeRegistry) (Config, error) {
	if len(nm) == 0 {
		return nil, fmt.Errorf("gorums: missing required node map")
	}
	for _, id := range slices.Sorted(maps.Keys(nm)) {
		if err := nm[id].err; err != nil {
			return nil, err
		}
	}
	// Nodes that declare an identity check the servers they dial.
	verify, err := NewPeerVerifier(nm)
	if err != nil {
		return nil, err
	}
	builder := newNodeBuilder(registry, len(nm), verify)
	// Sort IDs to ensure deterministic processing order
	for _, id := range slices.Sorted(maps.Keys(nm)) {
		node := nm[id]
		if err := builder.add(id, node.addr); err != nil {
			return nil, err
		}
	}
	return builder.configuration(), nil
}

// NodeList is exported and documented as gorums.NodeList.
func NodeList(addrsList []string) NodeSource {
	return nodeList(slices.Sorted(slices.Values(addrsList)))
}

type nodeList []string

func (nl nodeList) nodeMap() nodeMap { return nil }

func (nl nodeList) newConfig(registry nodeRegistry) (Config, error) {
	if len(nl) == 0 {
		return nil, fmt.Errorf("gorums: missing required node addresses")
	}
	builder := newNodeBuilder(registry, len(nl), nil)
	addrs := nl.addrs(builder.nextID())
	for _, id := range slices.Sorted(maps.Keys(addrs)) {
		if err := builder.add(id, addrs[id]); err != nil {
			return nil, err
		}
	}
	return builder.configuration(), nil
}

// addrs numbers the addresses from nextID in sorted order; NodeList stores
// them sorted.
func (nl nodeList) addrs(nextID ID) map[ID]string {
	addrs := make(map[ID]string, len(nl))
	for i, addr := range nl {
		addrs[nextID+ID(i)] = addr
	}
	return addrs
}

// nodeBuilder helps construct a Config while tracking addresses to prevent duplicates.
// It encapsulates the common logic shared between NodeMap and NodeList.
type nodeBuilder struct {
	registry nodeRegistry
	verify   PeerVerifier  // optional; checks the remote end of each node's streams
	addrToID map[string]ID // address in the form of comparableAddr -> node ID
	idToNode map[ID]*Node  // existing node ID -> node
	maxID    ID            // maximum existing node ID
	nodes    Config
}

// newNodeBuilder creates a new nodeBuilder initialized with existing nodes from the registry.
func newNodeBuilder(registry nodeRegistry, capacity int, verify PeerVerifier) *nodeBuilder {
	addrToID := make(map[string]ID, capacity)
	idToNode := make(map[ID]*Node, capacity)
	maxID := ID(0)
	// Populate with existing nodes from the registry
	for _, existingNode := range registry.Nodes() {
		id := existingNode.ID()
		addrToID[comparableAddr(existingNode.Address())] = id
		idToNode[id] = existingNode
		maxID = max(maxID, id)
	}
	return &nodeBuilder{
		registry: registry,
		verify:   verify,
		addrToID: addrToID,
		idToNode: idToNode,
		maxID:    maxID,
		nodes:    make(Config, 0, capacity),
	}
}

// add creates or reuses a node with the given ID and address.
func (b *nodeBuilder) add(id ID, addr string) error {
	if id == 0 {
		return fmt.Errorf("gorums: node 0 is reserved")
	}
	if addr == "" {
		return fmt.Errorf("gorums: node %d has an empty address", id)
	}
	resolved, err := resolveAddr(addr)
	if err != nil {
		return fmt.Errorf("gorums: invalid address %q: %w", addr, err)
	}

	// If ID already exists, verify address matches
	if existingNode, found := b.idToNode[id]; found {
		if comparableAddr(existingNode.Address()) != resolved {
			return fmt.Errorf("gorums: node %d already in use by %q", id, existingNode.Address())
		}
		b.nodes = append(b.nodes, existingNode)
		return nil
	}

	// Check for duplicate address
	if existingID, exists := b.addrToID[resolved]; exists {
		return fmt.Errorf("gorums: address %q already in use by node %d", resolved, existingID)
	}

	b.addrToID[resolved] = id
	node, err := b.registry.newNode(id, addr, b.verify)
	if err != nil {
		return err
	}
	b.nodes = append(b.nodes, node)
	return nil
}

// configuration returns the built Config, sorted by ID.
func (b *nodeBuilder) configuration() Config {
	slices.SortFunc(b.nodes, ByID)
	return b.nodes
}

// nextID returns the next available node ID (max existing ID + 1).
func (b *nodeBuilder) nextID() ID {
	return b.maxID + 1
}

// IsTarget reports whether addr is a gRPC target, such as
// "unix:///run/node1.sock", rather than a host and port. The scheme of a
// target must have a registered resolver: gRPC treats any other string as a
// name to look up in DNS. The "://" tells a target from a host with the name of
// a resolver, such as "dns:9000".
func IsTarget(addr string) bool {
	scheme, _, found := strings.Cut(addr, "://")
	// gRPC lowercases the scheme before it looks up the resolver.
	return found && resolver.Get(strings.ToLower(scheme)) != nil
}

// dialTarget returns the gRPC target that dials addr. A host and port gets the
// dns scheme, which grpc.NewClient uses by default. Without the scheme, gRPC
// would read a host with the name of a resolver, such as "dns:9000", as a
// target.
func dialTarget(addr string) string {
	if IsTarget(addr) {
		return addr
	}
	// A target is a URL, so the "%" of an IPv6 zone must be escaped.
	return "dns:///" + strings.ReplaceAll(addr, "%", "%25")
}

// resolveAddr returns the canonical form of addr, with any hostname resolved
// to an IP address, for example "localhost:8080" becomes "127.0.0.1:8080".
// A gRPC target is its own canonical form; see [IsTarget].
// The canonical form is used to compare addresses; nodes keep their configured
// address. An invalid address returns an error.
func resolveAddr(addr string) (string, error) {
	if IsTarget(addr) {
		return addr, nil
	}
	tcpAddr, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return "", err
	}
	return tcpAddr.String(), nil
}

// SelfID returns the ID of the node in nodes whose address equals self, as a
// new registry numbers the nodes. It returns an error if no node has the
// address self.
func SelfID(nodes NodeSource, self string) (ID, error) {
	for id, addr := range nodes.addrs(1) {
		if addr == self {
			return id, nil
		}
	}
	return 0, fmt.Errorf("gorums: self address %q is not the address of a peer", self)
}

// comparableAddr returns the resolved form of addr, or addr itself if it does
// not resolve.
func comparableAddr(addr string) string {
	if resolved, err := resolveAddr(addr); err == nil {
		return resolved
	}
	return addr
}

// Compile-time assertions: nodeMap and nodeList implement [NodeSource].
var (
	_ NodeSource = nodeMap(nil)
	_ NodeSource = nodeList(nil)
)
