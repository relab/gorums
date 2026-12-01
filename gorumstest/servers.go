package gorumstest

import (
	"bytes"
	"fmt"
	"log"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/internal/testutils/mock"
	"github.com/relab/gorums/internal/testutils/servers"
	"google.golang.org/protobuf/proto"
	pb "google.golang.org/protobuf/types/known/wrapperspb"
)

// ServerIface is the interface a server must implement to be started by
// [Config], [Node], or [Servers]. [gorums.Server] implements it, as does a
// gRPC server.
type ServerIface = servers.ServerIface

// Servers starts numServers gRPC servers using the given registration
// function. Servers are automatically stopped when the test finishes via t.Cleanup.
// The cleanup is registered first, so it runs after any subsequently registered
// cleanups (e.g., closing a configuration), ensuring proper shutdown ordering.
//
// Goroutine leak detection via goleak is automatically enabled and runs after
// all other cleanup functions complete.
//
// The provided srvFn is used to create and register the server handlers.
// If srvFn is nil, a default mock server implementation is used.
//
// Each Option is one of:
//   - a [gorums.ServerOption], applied to every default server; srvFn must
//     be nil;
//   - [WithStopFunc], to stop servers during the test;
//   - [SkipGoleak], to disable the goroutine leak detection.
//
// Servers panics on an Option of any other type.
//
// Example usage:
//
//	addrs := gorumstest.Servers(t, 3, serverFn)
//	cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs), gorumstest.DialOptions(t))
//	t.Cleanup(closeFn)
//	...
//
// This function can be used by other packages for testing purposes, as long as
// the required service, method, and message types are registered in the global
// protobuf registry before calling this function.
func Servers(t testing.TB, numServers int, srvFn func(i int) ServerIface, opts ...Option) []string {
	t.Helper()
	testOpts := extractServersOptions(opts)
	addrs, _ := testOpts.startServers(t, numServers, srvFn)
	return addrs
}

// startServers starts numServers servers for [Servers], [Config], and [Node],
// and returns their addresses and a function that stops all of them. It
// registers the goroutine-leak check before the server cleanup, so the
// servers stop after every cleanup registered later and before the check.
// It stores the variadic stop function for [WithStopFunc].
func (to *testOptions) startServers(t testing.TB, numServers int, srvFn func(i int) ServerIface) ([]string, func()) {
	t.Helper()
	verifyNoLeaks(t, to.skipGoleak)
	addrs, stopFn := servers.Start(t, numServers, to.serverFunc(t, srvFn))
	stopAllFn := func() { stopFn() } // wrap to call without arguments to stop all servers
	t.Cleanup(stopAllFn)
	if to.stopFuncPtr != nil {
		*to.stopFuncPtr = stopFn
	}
	return addrs, stopAllFn
}

// LocalServers returns n Gorums servers forming a symmetric peer group (see
// [gorums.NewLocalServers]), connected in memory in the default build and
// over localhost TCP under the integration build tag. It starts each server,
// unless [Unstarted] is given. Each server auto-creates a peer
// [gorums.Config] over the group, accessible via [gorums.Server.PeerConfig].
// The servers are automatically stopped when the test finishes via
// t.Cleanup.
//
// Goroutine leak detection via goleak is automatically enabled and runs after
// all other cleanup functions complete.
//
// Each Option is one of:
//   - a [gorums.ServerOption], applied to every server (for example
//     [gorums.WithStreamDedup]);
//   - a [gorums.DialOption], applied to every server's outbound
//     configuration after [DialOptions];
//   - a [gorums.LocalServerOption], such as
//     [gorums.WithLocalOptionFunc] for options that differ per server;
//   - [Unstarted], to leave the ListenAndServe calls to the caller;
//   - [SkipGoleak], to disable the goroutine leak detection.
//
// LocalServers panics on an Option of any other type.
func LocalServers(t testing.TB, n int, opts ...Option) []*gorums.Server {
	t.Helper()
	testOpts := extractLocalTestOptions(opts)
	// Register goleak check BEFORE the server cleanup so it runs AFTER it
	verifyNoLeaks(t, testOpts.skipGoleak)

	srvs, stop, err := gorums.NewLocalServers(n, testOpts.localServerOptions(t)...)
	if err != nil {
		t.Fatal(err)
	}

	// Register server cleanup AFTER the goleak check so it runs BEFORE it
	t.Cleanup(stop)

	if !testOpts.unstarted {
		for _, srv := range srvs {
			go srv.ListenAndServe()
		}
	}

	return srvs
}

// ServerLogger returns a [gorums.ServerOption] that sets a server logger that
// fails t with t.Errorf for each logged message. A server logs only
// programming errors, such as a handler that returns an error after it calls
// send, so a test that causes one fails. [LocalServers] and the default
// servers of [Config], [Node], and [Servers] use it. A custom srvFn passes it
// to [gorums.NewServer] to get the same check. A later
// [gorums.WithServerLogger] option replaces it, for a test that causes such
// an error on purpose.
func ServerLogger(t testing.TB) gorums.ServerOption {
	return gorums.WithServerLogger(log.New(testErrorWriter{t}, "", 0))
}

// testErrorWriter is an [io.Writer] that fails t with each written message.
type testErrorWriter struct{ t testing.TB }

func (w testErrorWriter) Write(p []byte) (int, error) {
	w.t.Errorf("%s", bytes.TrimSuffix(p, []byte("\n")))
	return len(p), nil
}

// WaitForPeers blocks until every server in srvs is connected to all the
// peers in its [gorums.Server.PeerConfig], or fails the test after 10
// seconds. Use it after [LocalServers] when a test needs every peer
// connection before it issues calls. Under [gorums.WithStreamDedup], it waits
// for the same condition as [gorums.Server.WaitForAll].
func WaitForPeers(t testing.TB, srvs []*gorums.Server) {
	t.Helper()
	ctx := Context(t, 10*time.Second)
	for i, srv := range srvs {
		want := srv.PeerConfig().Size()
		if err := srv.WaitForPeers(ctx, func(cfg gorums.Config) bool {
			return cfg.Size() == want
		}); err != nil {
			t.Fatalf("server %d: WaitForPeers: %v (connected %v, want %v)",
				i+1, err, srv.ConnectedPeers().NodeIDs(), srv.PeerConfig().NodeIDs())
		}
	}
}

// newDefaultServer creates the mock server that [Config], [Node], and
// [Servers] use when their srvFn argument is nil, with the given server
// options.
func newDefaultServer(i int, opts ...gorums.ServerOption) ServerIface {
	srv := gorums.NewServer(opts...)
	ts := testSrv{val: int32((i + 1) * 10)}
	srv.RegisterHandler(mock.TestMethod, func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		req := gorums.AsProto[*pb.StringValue](in)
		resp, err := ts.Test(ctx, req)
		if err != nil {
			return err
		}
		send(resp)
		return nil
	})
	srv.RegisterHandler(mock.GetValueMethod, func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		req := gorums.AsProto[*pb.Int32Value](in)
		resp, err := ts.GetValue(ctx, req)
		if err != nil {
			return err
		}
		send(resp)
		return nil
	})
	return srv
}

type testSrv struct {
	val int32
}

func (testSrv) Test(_ gorums.ServerContext, _ *pb.StringValue) (*pb.StringValue, error) {
	return pb.String(""), nil
}

func (ts testSrv) GetValue(_ gorums.ServerContext, _ *pb.Int32Value) (*pb.Int32Value, error) {
	return pb.Int32(ts.val), nil
}

// EchoHandler returns a handler that replies to a string-valued request with
// prefix+": "+value.
func EchoHandler(prefix string) gorums.Handler {
	return func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		req := gorums.AsProto[*pb.StringValue](in)
		send(pb.String(prefix + ": " + req.GetValue()))
		return nil
	}
}

// EchoServer returns a server that echoes back its request, prefixed with
// "echo: ", suitable for use as the srvFn argument to [Config],
// [Node], or [Servers].
func EchoServer(_ int) ServerIface {
	srv := gorums.NewServer()
	srv.RegisterHandler(mock.TestMethod, EchoHandler("echo"))
	return srv
}

// StreamServer returns a srvFn for [Config], [Node], or [Servers] whose
// servers respond to a request with three echoed responses, each followed by
// delay. A zero delay sends the responses back-to-back.
func StreamServer(delay time.Duration) func(int) ServerIface {
	return func(int) ServerIface {
		srv := gorums.NewServer()
		srv.RegisterHandler(mock.StreamMethod, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
			req := gorums.AsProto[*pb.StringValue](in)
			val := req.GetValue()

			// Send 3 responses
			for i := 1; i <= 3; i++ {
				resp := pb.String(fmt.Sprintf("echo: %s-%d", val, i))
				send(resp)
				if delay > 0 {
					time.Sleep(delay)
				}
			}
			return nil
		})
		return srv
	}
}
