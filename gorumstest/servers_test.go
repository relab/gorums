package gorumstest_test

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
	"github.com/relab/gorums/internal/stream"
	"github.com/relab/gorums/internal/testutils/mock"
	"github.com/relab/gorums/internal/testutils/mockcall"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	pb "google.golang.org/protobuf/types/known/wrapperspb"
)

// TestServersNilServerFunc verifies that a nil srvFn selects the default server.
func TestServersNilServerFunc(t *testing.T) {
	if got := len(gorumstest.Servers(t, 2, nil)); got != 2 {
		t.Errorf("Servers returned %d addresses, want 2", got)
	}
}

// stopRecorder is a server that records its Stop call.
type stopRecorder struct {
	*gorums.Server
	stopped atomic.Bool
}

func (r *stopRecorder) Stop() {
	r.stopped.Store(true)
	r.Server.Stop()
}

// TestServersStopFunc verifies that the function captured by WithStopFunc
// stops the servers at the given indices.
func TestServersStopFunc(t *testing.T) {
	srvs := make([]*stopRecorder, 2)
	var stopServers func(...int)
	gorumstest.Servers(t, len(srvs), func(i int) gorumstest.ServerIface {
		srvs[i] = &stopRecorder{Server: gorums.NewServer()}
		return srvs[i]
	}, gorumstest.WithStopFunc(t, &stopServers))
	if stopServers == nil {
		t.Fatal("WithStopFunc did not capture the stop function")
	}
	stopServers(1)
	if srvs[0].stopped.Load() || !srvs[1].stopped.Load() {
		t.Errorf("stopped = [%t %t]; want [false true]", srvs[0].stopped.Load(), srvs[1].stopped.Load())
	}
}

// TestServersServerOption verifies that Servers applies a ServerOption to the
// default servers.
func TestServersServerOption(t *testing.T) {
	var streams atomic.Int32
	interceptor := grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		streams.Add(1)
		return handler(srv, ss)
	})
	addrs := gorumstest.Servers(t, 1, nil, gorums.WithGRPCServerOptions(interceptor))
	cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs), gorumstest.DialOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFn)
	ctx := gorumstest.Context(t, 5*time.Second)
	mockcall.MustRemoteCall(t, ctx, cfg.Nodes()[0], "hello")
	if got := streams.Load(); got != 1 {
		t.Errorf("stream interceptor ran %d times; want 1", got)
	}
}

// TestServersSynctest verifies that Servers with SkipGoleak runs inside a
// synctest bubble.
func TestServersSynctest(t *testing.T) {
	gorumstest.SkipIntegration(t)
	synctest.Test(t, func(t *testing.T) {
		addrs := gorumstest.Servers(t, 3, gorumstest.EchoServer, gorumstest.SkipGoleak())
		cfg, closeFn, err := gorums.NewConfig(gorums.NodeList(addrs), gorumstest.DialOptions(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeFn)
		ctx := gorumstest.Context(t, 2*time.Second)
		resp, err := mockcall.QuorumCall(ctx, cfg, "hello").Majority()
		if err != nil {
			t.Fatalf("QuorumCall: %v", err)
		}
		if got, want := resp.GetValue(), "echo: hello"; got != want {
			t.Errorf("QuorumCall = %q, want %q", got, want)
		}
	})
}

// TestServersLeakCheckAfterLaterHelper verifies that the goroutine-leak check
// of a test runs after the servers of every helper call have stopped.
func TestServersLeakCheckAfterLaterHelper(t *testing.T) {
	gorumstest.Servers(t, 1, nil)
	gorumstest.LocalServers(t, 1)
	gorumstest.Node(t, nil)
}

// TestServersSkipGoleakLaterHelper verifies that SkipGoleak in a later helper
// call disables the goroutine-leak check that an earlier call registered.
func TestServersSkipGoleakLaterHelper(t *testing.T) {
	gorumstest.SkipIntegration(t)
	synctest.Test(t, func(t *testing.T) {
		gorumstest.Servers(t, 1, nil)
		gorumstest.LocalServers(t, 1, gorumstest.SkipGoleak())
	})
}

// TestServersUnsupportedOption verifies that Servers panics on an Option that
// applies to a configuration, which Servers does not create.
func TestServersUnsupportedOption(t *testing.T) {
	tests := []struct {
		name string
		opt  gorumstest.Option
		want string
	}{
		{name: "DialOption", opt: gorumstest.DialOptions(t), want: "DialOption"},
		{name: "NodeSource", opt: gorums.NodeList([]string{"127.0.0.1:1"}), want: "nodeList"},
		{name: "WithPreConnect", opt: gorumstest.WithPreConnect(t, func(func()) {}), want: "preConnectProvider"},
		{name: "Unstarted", opt: gorumstest.Unstarted(), want: "unstartedProvider"},
		{name: "Int", opt: 42, want: "int"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				got := fmt.Sprint(recover())
				if !strings.Contains(got, "unsupported Servers Option type") || !strings.Contains(got, tt.want) {
					t.Errorf("Servers panic = %q; want it to name the unsupported type %s", got, tt.want)
				}
			}()
			gorumstest.Servers(t, 1, nil, tt.opt)
		})
	}
}

// TestServersEchoServer verifies that EchoServer replies with the request
// value prefixed by "echo: ".
func TestServersEchoServer(t *testing.T) {
	node := gorumstest.Node(t, gorumstest.EchoServer)
	ctx := gorumstest.Context(t, 5*time.Second)
	resp, err := mockcall.RemoteCall(ctx, node, "hello")
	if err != nil {
		t.Fatalf("RemoteCall: %v", err)
	}
	if got, want := resp.GetValue(), "echo: hello"; got != want {
		t.Errorf("RemoteCall = %q, want %q", got, want)
	}
}

// TestLocalServersOptions verifies that LocalServers applies a ServerOption to
// every server, a DialOption to every server's outbound configuration, and a
// LocalServerOption as given.
func TestLocalServersOptions(t *testing.T) {
	const n = 2
	var mu sync.Mutex
	peerChanges := 0
	var perServer []gorums.ID
	var dialLog bytes.Buffer
	gorumstest.LocalServers(t, n,
		gorums.WithPeerChange(func(gorums.Config) {
			mu.Lock()
			defer mu.Unlock()
			peerChanges++
		}),
		gorums.WithDialLogger(log.New(&dialLog, "", 0)),
		gorums.WithLocalOptionFunc(func(id gorums.ID) gorums.ServerOption {
			mu.Lock()
			defer mu.Unlock()
			perServer = append(perServer, id)
			return nil
		}),
	)

	mu.Lock()
	defer mu.Unlock()
	if peerChanges < n {
		t.Errorf("WithPeerChange callback ran %d times; want at least %d, one per server", peerChanges, n)
	}
	if got := strings.Count(dialLog.String(), "ready"); got != n {
		t.Errorf("dial logger recorded %d \"ready\" lines; want %d, one per server", got, n)
	}
	if want := []gorums.ID{1, 2}; !slices.Equal(perServer, want) {
		t.Errorf("WithLocalOptionFunc called for %v; want %v", perServer, want)
	}
}

// TestLocalServersUnsupportedOption verifies that LocalServers panics on an
// Option of a type it cannot apply.
func TestLocalServersUnsupportedOption(t *testing.T) {
	var stopServers func(...int)
	tests := []struct {
		name string
		opt  gorumstest.Option
		want string
	}{
		{name: "Int", opt: 42, want: "int"},
		{name: "NodeSource", opt: gorums.NodeList([]string{"127.0.0.1:1"}), want: "nodeList"},
		{name: "WithStopFunc", opt: gorumstest.WithStopFunc(t, &stopServers), want: "stopFuncProvider"},
		{name: "WithPreConnect", opt: gorumstest.WithPreConnect(t, func(func()) {}), want: "preConnectProvider"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				got := fmt.Sprint(recover())
				if !strings.Contains(got, "unsupported LocalServers Option type") || !strings.Contains(got, tt.want) {
					t.Errorf("LocalServers panic = %q; want it to name the unsupported type %s", got, tt.want)
				}
			}()
			gorumstest.LocalServers(t, 1, tt.opt)
		})
	}
}

// TestLocalServersUnstarted verifies that the servers of LocalServers with
// Unstarted form a connected peer group once the caller starts them, and that
// each ListenAndServe call returns nil after the server stops.
func TestLocalServersUnstarted(t *testing.T) {
	const n = 3
	srvs := gorumstest.LocalServers(t, n, gorumstest.Unstarted())
	for i, srv := range srvs {
		if srv.Addr() == "" {
			t.Errorf("server %d has no address before it serves", i+1)
		}
		srv.RegisterHandler(mock.TestMethod, gorumstest.EchoHandler("echo"))
	}
	errs := make(chan error, n)
	for _, srv := range srvs {
		go func() { errs <- srv.ListenAndServe() }()
	}
	gorumstest.WaitForPeers(t, srvs)
	ctx := gorumstest.Context(t, 5*time.Second)
	if _, err := mockcall.QuorumCall(ctx, srvs[0].PeerConfig(), "hello").All(); err != nil {
		t.Errorf("QuorumCall: %v", err)
	}
	for _, srv := range srvs {
		srv.Stop()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Errorf("ListenAndServe: %v", err)
		}
	}
}

// acceptRecorder is a listener that counts its Accept calls.
type acceptRecorder struct {
	net.Listener
	accepts *atomic.Int32
}

func (lis acceptRecorder) Accept() (net.Conn, error) {
	lis.accepts.Add(1)
	return lis.Listener.Accept()
}

// TestLocalServersSynctest verifies that LocalServers with SkipGoleak runs
// inside a synctest bubble, and that its servers accept connections only
// after the caller starts them when Unstarted is given.
func TestLocalServersSynctest(t *testing.T) {
	gorumstest.SkipIntegration(t)
	tests := []struct {
		name      string
		opts      []gorumstest.Option
		unstarted bool
	}{
		{name: "Started"},
		{name: "Unstarted", opts: []gorumstest.Option{gorumstest.Unstarted()}, unstarted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var accepts atomic.Int32
				listen := gorumstest.ListenFunc(t)
				opts := append([]gorumstest.Option{
					gorumstest.SkipGoleak(),
					gorums.WithLocalListeners(func() (net.Listener, error) {
						lis, err := listen()
						return acceptRecorder{Listener: lis, accepts: &accepts}, err
					}),
				}, tt.opts...)
				srvs := gorumstest.LocalServers(t, 3, opts...)
				for _, srv := range srvs {
					srv.RegisterHandler(mock.TestMethod, gorumstest.EchoHandler("echo"))
				}
				// Every serving server has called Accept when Wait returns.
				synctest.Wait()
				if unstarted := accepts.Load() == 0; unstarted != tt.unstarted {
					t.Errorf("servers called Accept %d times; want unstarted = %t", accepts.Load(), tt.unstarted)
				}
				if tt.unstarted {
					for _, srv := range srvs {
						go srv.ListenAndServe()
					}
				}
				gorumstest.WaitForPeers(t, srvs)
				ctx := gorumstest.Context(t, 2*time.Second)
				if _, err := mockcall.QuorumCall(ctx, srvs[0].PeerConfig(), "hello").All(); err != nil {
					t.Errorf("QuorumCall: %v", err)
				}
			})
		})
	}
}

// errorRecorder is a [testing.TB] that records Errorf instead of failing the
// test, so a test can check that a helper fails the test.
type errorRecorder struct {
	testing.TB
	mu   sync.Mutex
	msgs []string
}

func (r *errorRecorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, fmt.Sprintf(format, args...))
}

func (r *errorRecorder) messages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.msgs)
}

// TestServerLoggerFailsTest verifies that servers from LocalServers, and
// servers built with ServerLogger, fail the test when a handler returns an
// error after send, and that a later WithServerLogger option replaces the
// test logger.
func TestServerLoggerFailsTest(t *testing.T) {
	errorAfterSend := func(_ gorums.ServerContext, _ *gorums.Message, send func(proto.Message)) error {
		send(pb.String("reply"))
		return errors.New("error after send")
	}
	var logs bytes.Buffer
	tests := []struct {
		name       string
		server     func(tb testing.TB) *gorums.Server
		wantFailed bool
	}{
		{
			name: "ServerLogger",
			server: func(tb testing.TB) *gorums.Server {
				srv := gorums.NewServer(gorumstest.ServerLogger(tb))
				t.Cleanup(srv.Stop)
				return srv
			},
			wantFailed: true,
		},
		{
			name:       "LocalServers",
			server:     func(tb testing.TB) *gorums.Server { return gorumstest.LocalServers(tb, 1)[0] },
			wantFailed: true,
		},
		{
			name: "LocalServersWithServerLogger",
			server: func(tb testing.TB) *gorums.Server {
				return gorumstest.LocalServers(tb, 1, gorums.WithServerLogger(log.New(&logs, "", 0)))[0]
			},
			wantFailed: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs.Reset()
			rec := &errorRecorder{TB: t}
			srv := tt.server(rec)
			srv.RegisterHandler(mock.TestMethod, errorAfterSend)
			req := stream.Message_builder{Method: mock.TestMethod}.Build()
			srv.HandleRequest(t.Context(), 0, req, time.Now(), func() {}, func(*stream.Message) {})

			msgs := rec.messages()
			if tt.wantFailed {
				if len(msgs) != 1 || !strings.Contains(msgs[0], "programming error") {
					t.Errorf("test failures = %q, want one programming error", msgs)
				}
				return
			}
			if len(msgs) != 0 {
				t.Errorf("test failures = %q, want none", msgs)
			}
			if !strings.Contains(logs.String(), "programming error") {
				t.Errorf("log = %q, want a programming error", logs.String())
			}
		})
	}
}
