//go:build !integration

package servers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// Integration is true under the integration build tag, where [Start] uses
// real TCP, and false in the default build, where it uses bufconn.
const Integration = false

const bufSize = 1024 * 1024

// A bufconn listener has a fake address on 127.0.0.1 with a port in
// [firstPort, firstPort+numPorts), which is a valid port range.
const (
	firstPort = 10000
	numPorts  = 65536 - firstPort
)

// bufconnRegistry holds the open bufconn listeners by address. It gives each
// listener an address that no other open listener has, and it dials the
// listener at an address. A listener leaves the registry when it is closed,
// which frees its address for a later listener, so a long -count run stays
// within the port range.
type bufconnRegistry struct {
	mu        sync.Mutex
	listeners map[string]*bufconn.Listener
	nextPort  int // offset from firstPort of the next port to try
	numPorts  int // number of ports that the registry uses
}

// globalBufconnRegistry is the registry of all tests in the process.
var globalBufconnRegistry = newBufconnRegistry(numPorts)

// newBufconnRegistry returns a registry that uses numPorts ports.
func newBufconnRegistry(numPorts int) *bufconnRegistry {
	return &bufconnRegistry{
		listeners: make(map[string]*bufconn.Listener),
		numPorts:  numPorts,
	}
}

// listen creates a bufconn listener at the next address that no open listener
// has. It returns an error when every address has an open listener.
func (r *bufconnRegistry) listen() (net.Listener, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for range r.numPorts {
		addr := fmt.Sprintf("127.0.0.1:%d", firstPort+r.nextPort)
		r.nextPort = (r.nextPort + 1) % r.numPorts
		if _, open := r.listeners[addr]; open {
			continue
		}
		lis := bufconn.Listen(bufSize)
		r.listeners[addr] = lis
		return &bufconnListener{
			Listener: lis,
			registry: r,
			addr:     bufconnAddr{network: "bufconn", addr: addr},
		}, nil
	}
	return nil, errors.New("servers: every bufconn address has an open listener")
}

// dial connects to the open listener at addr. It returns an error when no
// open listener has that address.
func (r *bufconnRegistry) dial(ctx context.Context, addr string) (net.Conn, error) {
	r.mu.Lock()
	lis, ok := r.listeners[addr]
	r.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no bufconn listener for address: %s", addr)
	}
	return lis.DialContext(ctx)
}

// remove takes lis out of the registry, if lis is the listener at addr.
func (r *bufconnRegistry) remove(addr string, lis *bufconn.Listener) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listeners[addr] == lis {
		delete(r.listeners, addr)
	}
}

// Start starts numServers servers using in-memory bufconn listeners and
// returns their addresses and a variadic stop function.
func Start(t testing.TB, numServers int, srvFn func(i int) ServerIface) ([]string, func(...int)) {
	t.Helper()
	listenFn := func(int) net.Listener {
		lis, err := globalBufconnRegistry.listen()
		if err != nil {
			t.Fatalf("Failed to listen: %v", err)
		}
		return lis
	}
	return startServers(t, numServers, srvFn, listenFn)
}

// ListenFunc returns a function that creates an in-memory bufconn listener
// with an address that no other open listener has, which the dialer from
// [DialOptions] reaches. The function returns an error when every address
// has an open listener.
func ListenFunc(_ testing.TB) func() (net.Listener, error) {
	return globalBufconnRegistry.listen
}

// DialOptions returns the gRPC dial options needed to connect to servers
// started by [Start] and to listeners from [ListenFunc]: a context dialer
// that looks up the open bufconn listener at dial time (so tests may create
// listeners after calling DialOptions), plus insecure transport credentials.
func DialOptions(_ testing.TB) []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithContextDialer(globalBufconnRegistry.dial),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}
}

// bufconnListener is an open bufconn listener in a registry. It reports its
// registry address instead of the constant address of [bufconn.Listener].
type bufconnListener struct {
	*bufconn.Listener
	registry *bufconnRegistry
	addr     net.Addr
}

func (bl *bufconnListener) Addr() net.Addr {
	return bl.addr
}

// Close closes the listener and frees its address.
func (bl *bufconnListener) Close() error {
	bl.registry.remove(bl.addr.String(), bl.Listener)
	return bl.Listener.Close()
}

// bufconnAddr implements net.Addr for bufconn.
type bufconnAddr struct {
	network string
	addr    string
}

func (ba bufconnAddr) Network() string { return ba.network }
func (ba bufconnAddr) String() string  { return ba.addr }
