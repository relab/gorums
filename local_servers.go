package gorums

import (
	"fmt"
	"net"
	"slices"
)

// localServerOptions accumulates the options [NewLocalServers] applies to
// every server it creates.
type localServerOptions struct {
	serverOpts   []ServerOption
	dialOpts     []DialOption
	serverOptFns []func(id ID) ServerOption
	dialOptFns   []func(id ID) DialOption
	listen       func() (net.Listener, error)
	nodeFunc     func(id ID, addr string) NodeAddress
}

// LocalServerOption configures [NewLocalServers]. Use [WithLocalOptions] and
// [WithLocalOptionFunc] to build one.
type LocalServerOption func(*localServerOptions)

// WithLocalOptions applies opts to every server created by [NewLocalServers].
// [ServerOption]s configure the servers, and [DialOption]s configure each
// server's outbound configuration. One call takes options of one kind.
func WithLocalOptions[O ServerOption | DialOption](opts ...O) LocalServerOption {
	return func(o *localServerOptions) {
		switch opts := any(opts).(type) {
		case []ServerOption:
			o.serverOpts = append(o.serverOpts, opts...)
		case []DialOption:
			o.dialOpts = append(o.dialOpts, opts...)
		}
	}
}

// WithLocalOptionFunc applies the option that fn returns for a server's node
// ID to that server, after the options from [WithLocalOptions]. A
// [ServerOption] configures the server, and a [DialOption] configures its
// outbound configuration. If fn returns nil, the server is unchanged. Use it
// for options that differ per server, such as the TLS certificate each server
// presents. Call it once per option.
func WithLocalOptionFunc[O ServerOption | DialOption](fn func(id ID) O) LocalServerOption {
	return func(o *localServerOptions) {
		switch fn := any(fn).(type) {
		case func(ID) ServerOption:
			o.serverOptFns = append(o.serverOptFns, fn)
		case func(ID) DialOption:
			o.dialOptFns = append(o.dialOptFns, fn)
		}
	}
}

// WithLocalListeners makes [NewLocalServers] create each server's listener with
// listen instead of a TCP listener on a random localhost port. Each listener's
// address must be a unique host:port that the servers' dial options reach.
func WithLocalListeners(listen func() (net.Listener, error)) LocalServerOption {
	return func(o *localServerOptions) {
		o.listen = listen
	}
}

// WithLocalNodes makes [NewLocalServers] build its peer source from the node
// values returned by fn. It calls fn once per node, in increasing ID order,
// after all listeners are allocated, with the node's ID and listener address.
// Each returned node must have that address. It may also implement [TLSIdentity]
// to enable peer authentication. A nil fn selects address-only nodes.
func WithLocalNodes(fn func(id ID, addr string) NodeAddress) LocalServerOption {
	return func(o *localServerOptions) {
		o.nodeFunc = fn
	}
}

// NewLocalServers creates n Gorums servers listening on random localhost ports.
//
// Each server is assigned a node ID from 1 to n. Every server tracks and calls
// all the other servers. Use [WithLocalOptions] to add [ServerOption]s to
// every server and [DialOption]s to each server's outbound connections. Use
// [WithLocalOptionFunc] for options that differ per server.
// [WithLocalNodes] supplies node values with optional TLS identities.
//
// The returned servers are not started; call [Server.ListenAndServe] after
// registering any services. The returned stop function stops all servers and
// closes all allocated listeners and outbound configurations. If listener
// allocation or peer configuration fails, all acquired resources are closed
// before returning the error.
func NewLocalServers(n int, opts ...LocalServerOption) ([]*Server, func(), error) {
	var localOpts localServerOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&localOpts)
		}
	}
	listen := localOpts.listen
	if listen == nil {
		listen = func() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	}
	listeners, err := allocateListeners(n, listen)
	if err != nil {
		return nil, nil, err
	}
	nodeFunc := localOpts.nodeFunc
	if nodeFunc == nil {
		nodeFunc = func(_ ID, addr string) NodeAddress { return localAddr(addr) }
	}
	// A NodeMap keeps the ID of each listener's server at its index plus one;
	// a NodeList would number the random ports in sorted order.
	nodes := make(map[ID]NodeAddress, n)
	for i, lis := range listeners {
		id, addr := ID(i+1), lis.Addr().String()
		node := nodeFunc(id, addr)
		if node == nil || node.Addr() != addr {
			closeServers(nil, listeners)
			return nil, nil, fmt.Errorf("gorums: local node %d must use listener address %q", id, addr)
		}
		nodes[id] = node
	}
	nodeSource := NodeMap(nodes)
	servers := make([]*Server, n)
	for i := range n {
		myID := ID(i + 1)
		dialOpts := slices.Clone(localOpts.dialOpts)
		for _, fn := range localOpts.dialOptFns {
			if opt := fn(myID); opt != nil {
				dialOpts = append(dialOpts, opt)
			}
		}
		serverOpts := append(
			[]ServerOption{WithPeers(listeners[i].Addr().String(), nodeSource, dialOpts...)},
			localOpts.serverOpts...,
		)
		for _, fn := range localOpts.serverOptFns {
			if opt := fn(myID); opt != nil {
				serverOpts = append(serverOpts, opt)
			}
		}
		srv, err := newServer(serverOpts...)
		if err != nil {
			closeServers(servers[:i], listeners)
			return nil, nil, err
		}
		srv.setListener(listeners[i])
		servers[i] = srv
	}
	stop := func() { closeServers(servers, listeners) }
	return servers, stop, nil
}

// closeServers stops servers and closes every preallocated listener, including
// those of servers that were not created or that serve on another listener.
func closeServers(servers []*Server, listeners []net.Listener) {
	for _, srv := range servers {
		srv.Stop()
	}
	for _, lis := range listeners {
		_ = lis.Close()
	}
}

// localAddr is the address-only node of a local server.
type localAddr string

// Addr returns the node's address.
func (a localAddr) Addr() string { return string(a) }

// allocateListeners creates n listeners with listen. If any listener fails to
// open, the listeners opened so far are closed before returning the error.
func allocateListeners(n int, listen func() (net.Listener, error)) ([]net.Listener, error) {
	listeners := make([]net.Listener, n)
	for i := range n {
		lis, err := listen()
		if err != nil {
			for j := range i {
				_ = listeners[j].Close()
			}
			return nil, err
		}
		listeners[i] = lis
	}
	return listeners, nil
}
