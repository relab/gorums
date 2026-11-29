//go:build !integration

package servers

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// Integration is true under the integration build tag, where [Start] uses
// real TCP, and false in the default build, where it uses bufconn.
const Integration = false

const bufSize = 1024 * 1024

// bufconnRegistry manages bufconn listeners and dialers for tests.
// It provides unique address generation and allows tests to register
// additional listeners after the initial setup.
type bufconnRegistry struct {
	mu          sync.Mutex
	dialers     map[testing.TB]bufconnDialer
	portCounter atomic.Uint32
}

// bufconnDialer is a function that dials a bufconn address.
type bufconnDialer func(ctx context.Context, addr string) (net.Conn, error)

// globalBufconnRegistry is the singleton registry for all tests.
var globalBufconnRegistry = &bufconnRegistry{
	dialers: make(map[testing.TB]bufconnDialer),
}

// nextAddress generates a fake address for a bufconn listener. The port wraps
// around within the valid range, so a long -count run does not overflow it;
// addresses only need to be distinct among the listeners alive at once.
func (r *bufconnRegistry) nextAddress() string {
	port := r.portCounter.Add(1) % (65536 - 10000)
	return fmt.Sprintf("127.0.0.1:%d", 10000+port)
}

// registerDialer adds or chains a new dialer for the given test.
// If a dialer already exists for this test, the new dialer is chained
// to fall back to the existing one for addresses it doesn't know about.
// Returns true if this is the first dialer registered for this test.
func (r *bufconnRegistry) registerDialer(t testing.TB, dialer bufconnDialer) (isFirst bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	existingDialer, exists := r.dialers[t]
	if exists {
		// Chain the new dialer to fall back to the existing one.
		r.dialers[t] = func(ctx context.Context, addr string) (net.Conn, error) {
			conn, err := dialer(ctx, addr)
			if err == nil {
				return conn, nil
			}
			return existingDialer(ctx, addr)
		}
		return false
	}
	r.dialers[t] = dialer
	return true
}

// getDialer returns the dialer for the given test, or an error if no dialer is registered.
func (r *bufconnRegistry) getDialer(t testing.TB) (bufconnDialer, error) {
	r.mu.Lock()
	dialer, ok := r.dialers[t]
	r.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("bufconn dialer not found for test")
	}
	return dialer, nil
}

// cleanup removes the dialer for the given test.
func (r *bufconnRegistry) cleanup(t testing.TB) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.dialers, t)
}

// Start starts numServers servers using in-memory bufconn listeners and
// returns their addresses and a variadic stop function.
func Start(t testing.TB, numServers int, srvFn func(i int) ServerIface) ([]string, func(...int)) {
	t.Helper()
	listenFn := newListenFunc(t)
	return startServers(t, numServers, srvFn, func(int) net.Listener { return listenFn() })
}

// ListenFunc returns a function that creates an in-memory bufconn listener with a
// unique address, which the dialer from [DialOptions] for t can reach.
func ListenFunc(t testing.TB) func() (net.Listener, error) {
	listenFn := newListenFunc(t)
	return func() (net.Listener, error) { return listenFn(), nil }
}

// newListenFunc returns a function that creates bufconn listeners and
// registers a dialer for t that reaches them.
func newListenFunc(t testing.TB) func() net.Listener {
	// mu guards addrToListener, which dials read while listeners are added.
	var mu sync.Mutex
	addrToListener := make(map[string]*bufconn.Listener)

	listenFn := func() net.Listener {
		lis := bufconn.Listen(bufSize)
		addr := globalBufconnRegistry.nextAddress()
		mu.Lock()
		addrToListener[addr] = lis
		mu.Unlock()
		return &bufconnListener{
			Listener: lis,
			addr:     bufconnAddr{network: "bufconn", addr: addr},
		}
	}

	// Create a dialer for the new listeners.
	newDialer := func(ctx context.Context, addr string) (net.Conn, error) {
		mu.Lock()
		listener, ok := addrToListener[addr]
		mu.Unlock()
		if ok {
			return listener.DialContext(ctx)
		}
		return nil, fmt.Errorf("no bufconn listener for address: %s", addr)
	}

	// Register or chain the dialer for this test.
	isFirst := globalBufconnRegistry.registerDialer(t, newDialer)
	if isFirst {
		t.Cleanup(func() { globalBufconnRegistry.cleanup(t) })
	}
	return listenFn
}

// DialOptions returns the gRPC dial options needed to connect to servers
// started by [Start]: a context dialer that looks up the registered bufconn
// listener at dial time (so tests may register listeners after calling
// DialOptions), plus insecure transport credentials.
func DialOptions(t testing.TB) []grpc.DialOption {
	dialer := func(ctx context.Context, addr string) (net.Conn, error) {
		d, err := globalBufconnRegistry.getDialer(t)
		if err != nil {
			return nil, err
		}
		return d(ctx, addr)
	}
	return []grpc.DialOption{
		grpc.WithContextDialer(dialer),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}
}

// bufconnListener wraps bufconn.Listener to implement net.Listener.
type bufconnListener struct {
	*bufconn.Listener
	addr net.Addr
}

func (bl *bufconnListener) Addr() net.Addr {
	return bl.addr
}

// bufconnAddr implements net.Addr for bufconn.
type bufconnAddr struct {
	network string
	addr    string
}

func (ba bufconnAddr) Network() string { return ba.network }
func (ba bufconnAddr) String() string  { return ba.addr }
