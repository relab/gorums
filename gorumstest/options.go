package gorumstest

import (
	"fmt"
	"sync"
	"testing"

	"github.com/relab/gorums"
	"go.uber.org/goleak"
)

// Option holds a [gorums.DialOption], [gorums.ServerOption],
// [gorums.NodeSource], [gorums.LocalServerOption], or one of this package's
// options, so test helpers can accept a single variadic parameter and pass
// each value to [gorums.NewServer], [gorums.NewConfig], or
// [gorums.NewLocalServers]. Since Option is defined as any, values of those
// types are passed directly without wrapping:
//
//	gorumstest.Config(t, 3, nil,
//		gorums.WithBackoff(...),        // DialOption
//		gorums.WithServerRecvQueue(10), // ServerOption
//		gorums.NodeList(...),           // NodeSource
//	)
//
// Each helper accepts the options that it can apply:
//
//	Option                    Config, Node  Servers    LocalServers
//	gorums.ServerOption       nil srvFn     nil srvFn  yes
//	gorums.DialOption         yes           -          yes
//	gorums.NodeSource         yes           -          -
//	gorums.LocalServerOption  -             -          yes
//	WithStopFunc              yes           yes        -
//	WithPreConnect            yes           -          -
//	SkipGoleak                yes           yes        yes
//	Unstarted                 -             -          yes
//
// A helper panics on an Option value of any other type.
type Option any

// testOptions holds the options that [Config], [Node], and [Servers] extract
// from a slice of Option.
type testOptions struct {
	dialOpts       []gorums.DialOption
	serverOpts     []gorums.ServerOption
	nodeSourceOpts []gorums.NodeSource
	stopFuncPtr    *func(...int)       // pointer to capture the variadic stop function
	preConnectHook func(stopFn func()) // called before connecting to servers
	skipGoleak     bool                // skip goleak checks (useful for synctest)
}

// serverFunc returns a server creation function based on the server options.
// If srvFn is nil, it returns a default server function that creates servers
// with [ServerLogger] for t, followed by the provided server options, and
// registers default handlers.
// If srvFn is not nil and server options are provided, it panics since
// options cannot be applied to a custom server function.
func (to *testOptions) serverFunc(t testing.TB, srvFn func(i int) ServerIface) func(i int) ServerIface {
	if srvFn == nil {
		// Use default server, potentially with custom options
		opts := append([]gorums.ServerOption{ServerLogger(t)}, to.serverOpts...)
		return func(i int) ServerIface {
			return newDefaultServer(i, opts...)
		}
	}
	if len(to.serverOpts) > 0 {
		// You need to pass nil as the server function to use server options
		// with the default server
		panic("gorumstest: cannot use server options with a custom server function")
	}
	return srvFn
}

// nodeSource returns the appropriate NodeSource for the configuration.
// It uses provided options if available, otherwise defaults to NodeMap with
// sequential IDs.
func (to *testOptions) nodeSource(addrs []string) gorums.NodeSource {
	if len(to.nodeSourceOpts) > 0 {
		// Use the last provided NodeSource (allows overriding)
		return to.nodeSourceOpts[len(to.nodeSourceOpts)-1]
	}
	// A NodeList would number the addresses in sorted order, which differs
	// from the server order for random TCP ports.
	nodes := make(map[gorums.ID]nodeAddr, len(addrs))
	for i, addr := range addrs {
		nodes[gorums.ID(i+1)] = nodeAddr(addr)
	}
	return gorums.NodeMap(nodes)
}

// nodeAddr is an address-only node.
type nodeAddr string

// Addr returns the node's address.
func (a nodeAddr) Addr() string { return string(a) }

// addServersOption stores opt and returns true if opt is an option for
// starting servers, which [Servers], [Config], and [Node] accept.
func (to *testOptions) addServersOption(opt Option) bool {
	switch o := opt.(type) {
	case gorums.ServerOption:
		to.serverOpts = append(to.serverOpts, o)
	case stopFuncProvider:
		to.stopFuncPtr = o.stopFunc
	case skipGoleakProvider:
		to.skipGoleak = true
	default:
		return false
	}
	return true
}

// extractServersOptions separates the options of [Servers] into their
// specific types. It panics on a value of any other type.
func extractServersOptions(opts []Option) testOptions {
	var result testOptions
	for _, opt := range opts {
		if !result.addServersOption(opt) {
			panic(fmt.Sprintf("gorumstest: unsupported Servers Option type %T", opt))
		}
	}
	return result
}

// extractTestOptions separates the options of [Config] and [Node] into their
// specific types: the options of [Servers], and the options for the
// configuration. It panics on a value of any other type.
func extractTestOptions(opts []Option) testOptions {
	var result testOptions
	for _, opt := range opts {
		if result.addServersOption(opt) {
			continue
		}
		switch o := opt.(type) {
		case gorums.DialOption:
			result.dialOpts = append(result.dialOpts, o)
		case gorums.NodeSource:
			result.nodeSourceOpts = append(result.nodeSourceOpts, o)
		case preConnectProvider:
			result.preConnectHook = o.hook
		default:
			panic(fmt.Sprintf("gorumstest: unsupported Option type %T", opt))
		}
	}
	return result
}

// localTestOptions holds the options that [LocalServers] extracts from a
// slice of Option.
type localTestOptions struct {
	localOpts  []gorums.LocalServerOption // the gorums options, in the order given
	skipGoleak bool                       // skip goleak checks (useful for synctest)
	unstarted  bool                       // leave the ListenAndServe calls to the caller
}

// localServerOptions returns the options that [LocalServers] passes to
// [gorums.NewLocalServers]: the test's dial options, listeners, and
// [ServerLogger], followed by the gorums options given to LocalServers.
func (lo *localTestOptions) localServerOptions(t testing.TB) []gorums.LocalServerOption {
	return append([]gorums.LocalServerOption{
		gorums.WithLocalOptions(DialOptions(t)),
		gorums.WithLocalListeners(ListenFunc(t)),
		gorums.WithLocalOptions(ServerLogger(t)),
	}, lo.localOpts...)
}

// extractLocalTestOptions separates the options of [LocalServers] into their
// specific types. It panics on a value of any other type.
func extractLocalTestOptions(opts []Option) localTestOptions {
	var result localTestOptions
	for _, opt := range opts {
		switch o := opt.(type) {
		case gorums.ServerOption:
			result.localOpts = append(result.localOpts, gorums.WithLocalOptions(o))
		case gorums.DialOption:
			result.localOpts = append(result.localOpts, gorums.WithLocalOptions(o))
		case gorums.LocalServerOption:
			result.localOpts = append(result.localOpts, o)
		case skipGoleakProvider:
			result.skipGoleak = true
		case unstartedProvider:
			result.unstarted = true
		default:
			panic(fmt.Sprintf("gorumstest: unsupported LocalServers Option type %T", opt))
		}
	}
	return result
}

// leakChecks holds each running test that has a goroutine-leak check, and
// whether a benchmark or [SkipGoleak] skips that check.
var leakChecks = struct {
	sync.Mutex
	skip map[testing.TB]bool
}{skip: make(map[testing.TB]bool)}

// verifyNoLeaks registers the goroutine-leak check of t on the first call
// for t. The check therefore runs after every cleanup that t registers
// later, which includes the cleanups of all helper calls for t. A benchmark,
// and a test where any call sets skip with [SkipGoleak], gets no check.
func verifyNoLeaks(t testing.TB, skip bool) {
	_, isBenchmark := t.(*testing.B)
	leakChecks.Lock()
	skipped, registered := leakChecks.skip[t]
	leakChecks.skip[t] = skipped || skip || isBenchmark
	leakChecks.Unlock()
	if registered {
		return
	}
	t.Cleanup(func() {
		leakChecks.Lock()
		skip := leakChecks.skip[t]
		delete(leakChecks.skip, t)
		leakChecks.Unlock()
		if !skip {
			goleak.VerifyNone(t)
		}
	})
}

// stopFuncProvider is an Option that captures the server stop function.
type stopFuncProvider struct {
	stopFunc *func(...int)
}

// WithStopFunc returns an Option that captures the variadic server stop function,
// allowing tests to stop servers at any point during test execution.
// Call with no arguments to stop all servers, or with specific indices to stop those servers.
// This is useful for testing server failure scenarios.
//
// Usage:
//
//	var stopServers func(...int)
//	config := gorumstest.Config(t, 3, nil, gorumstest.WithStopFunc(t, &stopServers))
//	// ... send some messages ...
//	stopServers() // stop all servers
//	// OR
//	stopServers(0, 2) // stop servers at indices 0 and 2
//	// ... verify error handling ...
//
// This option is intended for testing purposes only.
func WithStopFunc(_ testing.TB, fn *func(...int)) Option {
	if fn == nil {
		panic("gorumstest: WithStopFunc called with nil function pointer")
	}
	return stopFuncProvider{stopFunc: fn}
}

// preConnectProvider is an Option that registers a pre-connect hook.
type preConnectProvider struct {
	hook func(stopFn func())
}

// WithPreConnect returns an Option that registers a function to be called
// after servers are started but before nodes attempt to connect. The function
// receives a stopServers callback that can be used to stop the test servers.
//
// This is useful for testing error handling when servers are unavailable:
//
//	node := gorumstest.Node(t, nil, gorumstest.WithPreConnect(t, func(stopServers func()) {
//		stopServers()
//		time.Sleep(300 * time.Millisecond) // wait for server to fully stop
//	}))
//
// This option is intended for testing purposes only.
func WithPreConnect(_ testing.TB, fn func(stopServers func())) Option {
	if fn == nil {
		panic("gorumstest: WithPreConnect called with nil function")
	}
	return preConnectProvider{hook: fn}
}

// skipGoleakProvider is an Option that disables goleak checks.
type skipGoleakProvider struct{}

// SkipGoleak returns an Option that disables the goroutine-leak check of the
// test. [Config], [Node], [Servers], and [LocalServers] share one check per
// test, which runs after the servers of every helper call have stopped.
// A test inside a [testing/synctest] bubble uses SkipGoleak: the check
// reports the goroutines that run the bubble as leaks, and the bubble itself
// fails a test that leaves a goroutine behind.
//
// Usage:
//
//	config := gorumstest.Config(t, 3, nil, gorumstest.SkipGoleak())
//
// This option is intended for testing purposes only.
func SkipGoleak() Option {
	return skipGoleakProvider{}
}

// unstartedProvider is an Option that makes LocalServers leave the
// ListenAndServe calls to the caller.
type unstartedProvider struct{}

// Unstarted returns an Option that makes [LocalServers] leave the
// [gorums.Server.ListenAndServe] call of each server to the caller or the
// code under test. Each server already has its listener, so
// [gorums.Server.Addr] reports its address, and it already connects to its
// peers. Under [gorums.WithStreamDedup], a serving peer can therefore call a
// server before that server serves. Register the handlers of every server
// before the first server serves:
//
//	srvs := gorumstest.LocalServers(t, 3, gorumstest.Unstarted())
//	replicas := make([]*Replica, len(srvs))
//	for i, srv := range srvs {
//		replicas[i] = NewReplica(srv) // registers the handlers on srv
//	}
//	for _, replica := range replicas {
//		go replica.Start(ctx) // calls srv.ListenAndServe
//	}
func Unstarted() Option {
	return unstartedProvider{}
}
