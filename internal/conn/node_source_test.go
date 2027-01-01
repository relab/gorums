package conn

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// insecureDial sets the transport credentials that nodes with TLS identities
// require. They are insecure, since these tests never connect.
func insecureDial(o *DialOptions) {
	o.Credentials = insecure.NewCredentials()
}

// TestNodeSourceHasIdentity verifies that any declared identity enables checks,
// including empty identities that must fail validation rather than disable it.
func TestNodeSourceHasIdentity(t *testing.T) {
	tests := []struct {
		name string
		nm   nodeMap
		want bool
	}{
		{name: "Nil"},
		{name: "Empty", nm: nodeMap{}},
		{name: "AddressOnly", nm: nodeMap{1: {addr: "127.0.0.1:9001"}}},
		{
			name: "Identity",
			nm:   nodeMap{1: {identity: "spiffe://relab/node/1", hasIdentity: true}},
			want: true,
		},
		{
			name: "EmptyIdentity",
			nm:   nodeMap{1: {hasIdentity: true}},
			want: true,
		},
		{
			name: "Mixed",
			nm: nodeMap{
				1: {addr: "127.0.0.1:9001"},
				2: {identity: "spiffe://relab/node/2", hasIdentity: true},
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.nm.hasIdentity(); got != tt.want {
				t.Errorf("hasIdentity() = %v; want %v", got, tt.want)
			}
		})
	}
}

// TestNodeSourceInvalidIdentity verifies that [NewConfig] and [Config.Extend]
// reject an identity-bearing source whose identities cannot all be checked,
// instead of ignoring them.
func TestNodeSourceInvalidIdentity(t *testing.T) {
	tests := []struct {
		name  string
		nodes NodeSource
		want  string
	}{
		{
			name: "Partial",
			nodes: NodeMap(map[ID]tlsNode{
				1: {"127.0.0.1:9001", "node1.relab.example"},
				2: {"127.0.0.1:9002", ""},
			}),
			want: "node 2 has an empty TLS identity",
		},
		{
			name: "Duplicate",
			nodes: NodeMap(map[ID]tlsNode{
				1: {"127.0.0.1:9001", "node1.relab.example"},
				2: {"127.0.0.1:9002", "node1.relab.example"},
			}),
			want: "nodes 1 and 2 have the same TLS identity",
		},
	}
	for _, tt := range tests {
		t.Run("NewConfig/"+tt.name, func(t *testing.T) {
			cfg, closeFn, err := NewConfig(tt.nodes, insecureDial)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("NewConfig() = %v, %v; want error containing %q", cfg, err, tt.want)
			}
			if cfg != nil || closeFn != nil {
				t.Errorf("NewConfig() = %v, %v; want nil configuration and close function", cfg, closeFn != nil)
			}
		})
		t.Run("Extend/"+tt.name, func(t *testing.T) {
			pool := NodeMap(map[ID]tlsNode{9: {"127.0.0.1:9109", "node9.relab.example"}})
			cfg, closeFn, err := NewConfig(pool, insecureDial)
			if err != nil {
				t.Fatalf("NewConfig: %v", err)
			}
			t.Cleanup(closeFn)
			if _, err := cfg.Extend(tt.nodes); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Extend() error = %v; want it to contain %q", err, tt.want)
			}
		})
	}
}

// TestConfigExtendIdentity verifies that [Config.Extend] accepts a source only
// if it agrees with the pool on whether dialed servers are identity checked.
func TestConfigExtendIdentity(t *testing.T) {
	withIdentity := func(id ID, port int) NodeSource {
		return NodeMap(map[ID]tlsNode{id: {fmt.Sprintf("127.0.0.1:%d", port), fmt.Sprintf("node%d.relab.example", id)}})
	}
	addressOnly := NodeList([]string{"127.0.0.1:9200"})
	tests := []struct {
		name    string
		pool    NodeSource
		extend  NodeSource
		wantErr string
	}{
		{name: "IdentityWithIdentity", pool: withIdentity(1, 9101), extend: withIdentity(2, 9102)},
		{name: "AddressOnlyWithAddressOnly", pool: NodeList([]string{"127.0.0.1:9100"}), extend: addressOnly},
		{
			name:    "IdentityWithAddressOnly",
			pool:    withIdentity(1, 9101),
			extend:  addressOnly,
			wantErr: "with nodes without TLS identities",
		},
		{
			name:    "AddressOnlyWithIdentity",
			pool:    NodeList([]string{"127.0.0.1:9100"}),
			extend:  withIdentity(2, 9102),
			wantErr: "with nodes that have TLS identities",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, closeFn, err := NewConfig(tt.pool, insecureDial)
			if err != nil {
				t.Fatalf("NewConfig: %v", err)
			}
			t.Cleanup(closeFn)
			got, err := cfg.Extend(tt.extend)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Extend() error = %v; want it to contain %q", err, tt.wantErr)
				}
				if cfg.Size() != 1 {
					t.Errorf("configuration size = %d after a rejected Extend; want 1", cfg.Size())
				}
				return
			}
			if err != nil {
				t.Fatalf("Extend() error = %v; want nil", err)
			}
			if got.Size() != 2 {
				t.Errorf("extended configuration size = %d; want 2", got.Size())
			}
		})
	}
}

// TestNodeSourceResolveAddr verifies that a host and port resolve to an IP
// address, and that a gRPC target stays as given, without a DNS lookup.
func TestNodeSourceResolveAddr(t *testing.T) {
	tests := []struct {
		addr    string
		want    string
		wantErr bool
	}{
		{addr: "127.0.0.1:9000", want: "127.0.0.1:9000"},
		{addr: "[::1]:9000", want: "[::1]:9000"},
		{addr: "localhost:9000", want: "127.0.0.1:9000"},
		{addr: "unix:///run/node1.sock", want: "unix:///run/node1.sock"},
		{addr: "dns:///node1.invalid:9000", want: "dns:///node1.invalid:9000"},
		{addr: "UNIX:///run/node1.sock", want: "UNIX:///run/node1.sock"}, // schemes ignore case
		{addr: "passthrough:///wss://example.org/a", want: "passthrough:///wss://example.org/a"},
		// gRPC has no resolver for wss, and would look up the whole URL in DNS.
		{addr: "wss://example.org/a", wantErr: true},
		// Without "://", unix is a host name, and node1.sock is not a port.
		{addr: "unix:node1.sock", wantErr: true},
		{addr: "127.0.0.1", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			got, err := resolveAddr(tt.addr)
			if (err != nil) != tt.wantErr {
				t.Fatalf("resolveAddr(%q) error = %v; want error: %t", tt.addr, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("resolveAddr(%q) = %q; want %q", tt.addr, got, tt.want)
			}
		})
	}
}

// TestNodeSourceDialTarget verifies that a host and port gets the dns scheme,
// so that gRPC cannot take a host name such as dns or unix as the scheme. A
// target stays as given. The test also verifies that gRPC can parse each result,
// which an unescaped IPv6 zone would prevent.
func TestNodeSourceDialTarget(t *testing.T) {
	tests := []struct {
		addr string
		want string
	}{
		{addr: "127.0.0.1:9000", want: "dns:///127.0.0.1:9000"},
		{addr: "[::1]:9000", want: "dns:///[::1]:9000"},
		{addr: "[fe80::1%eth0]:9000", want: "dns:///[fe80::1%25eth0]:9000"},
		{addr: "node1:9000", want: "dns:///node1:9000"},
		{addr: "dns:9000", want: "dns:///dns:9000"},
		{addr: "DNS:9000", want: "dns:///DNS:9000"}, // schemes ignore case
		{addr: "unix:9000", want: "dns:///unix:9000"},
		{addr: "unix:///run/node1.sock", want: "unix:///run/node1.sock"},
	}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			got := dialTarget(tt.addr)
			if got != tt.want {
				t.Errorf("dialTarget(%q) = %q; want %q", tt.addr, got, tt.want)
			}
			cc, err := grpc.NewClient(got, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatalf("grpc.NewClient(%q): %v", got, err)
			}
			_ = cc.Close()
		})
	}
}

// TestNodeSourceNodeListSorted verifies that NodeList numbers its addresses in
// sorted order, whatever order the caller lists them in, so that every process
// that lists the same addresses derives the same IDs. It also verifies that
// NodeList copies the list, and that SelfID agrees with the IDs of a new pool.
func TestNodeSourceNodeListSorted(t *testing.T) {
	addrs := []string{"127.0.0.1:9103", "127.0.0.1:9101", "127.0.0.1:9102"}
	nodes := NodeList(addrs)
	addrs[0] = "127.0.0.1:9109"
	cfg, closeFn, err := NewConfig(nodes, insecureDial)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	t.Cleanup(closeFn)
	want := map[ID]string{1: "127.0.0.1:9101", 2: "127.0.0.1:9102", 3: "127.0.0.1:9103"}
	if cfg.Size() != len(want) {
		t.Fatalf("configuration size = %d; want %d", cfg.Size(), len(want))
	}
	for _, node := range cfg {
		if got := node.Address(); got != want[node.ID()] {
			t.Errorf("node %d address = %q; want %q", node.ID(), got, want[node.ID()])
		}
		id, err := SelfID(nodes, node.Address())
		if err != nil || id != node.ID() {
			t.Errorf("SelfID(%q) = %d, %v; want %d", node.Address(), id, err, node.ID())
		}
	}
}

// TestNodeSourceNodeMapFunc verifies that NodeMapFunc gives addrs[i] the ID
// i+1 in list order, captures the identities of the nodes that fn returns,
// and reports a node without its listed address when the source is used.
func TestNodeSourceNodeMapFunc(t *testing.T) {
	addrs := []string{"127.0.0.1:9303", "127.0.0.1:9301", "127.0.0.1:9302"}
	tests := []struct {
		name    string
		fn      func(ID, string) NodeAddress
		want    nodeMap
		wantErr string
	}{
		{
			name: "AddressOnly",
			want: nodeMap{1: {addr: addrs[0]}, 2: {addr: addrs[1]}, 3: {addr: addrs[2]}},
		},
		{
			name: "Identity",
			fn: func(id ID, addr string) NodeAddress {
				return tlsNode{addr, fmt.Sprintf("node%d.relab.example", id)}
			},
			want: nodeMap{
				1: {addr: addrs[0], identity: "node1.relab.example", hasIdentity: true},
				2: {addr: addrs[1], identity: "node2.relab.example", hasIdentity: true},
				3: {addr: addrs[2], identity: "node3.relab.example", hasIdentity: true},
			},
		},
		{
			name:    "NilNode",
			fn:      func(ID, string) NodeAddress { return nil },
			wantErr: `gorums: node 1 must use address "127.0.0.1:9303"`,
		},
		{
			name: "WrongAddress",
			fn: func(id ID, addr string) NodeAddress {
				if id == 2 {
					return tlsNode{addr: "127.0.0.1:1"}
				}
				return tlsNode{addr: addr}
			},
			wantErr: `gorums: node 2 must use address "127.0.0.1:9301"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodes := NodeMapFunc(addrs, tt.fn)
			_, closeFn, err := NewConfig(nodes, insecureDial)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("NewConfig() error = %v; want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewConfig: %v", err)
			}
			t.Cleanup(closeFn)
			if got := nodes.nodeMap(); !maps.Equal(got, tt.want) {
				t.Errorf("NodeMapFunc() = %v; want %v", got, tt.want)
			}
		})
	}
}
