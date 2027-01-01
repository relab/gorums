package unimplemented_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
	"github.com/relab/gorums/internal/tests/unimplemented"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// timeout bounds each call and each wait for a server to receive a request.
const timeout = 5 * time.Second

// partialSrv implements one method of each call type and inherits the others.
type partialSrv struct {
	unimplemented.UnimplementedPartialTestServer
	received chan string
}

func (partialSrv) Read(_ gorums.ServerContext, req *unimplemented.Request) (*unimplemented.Response, error) {
	return unimplemented.Response_builder{Value: req.GetValue()}.Build(), nil
}

func (partialSrv) ReadStream(_ gorums.ServerContext, req *unimplemented.Request, send func(*unimplemented.Response)) {
	send(unimplemented.Response_builder{Value: req.GetValue()}.Build())
}

func (s partialSrv) Store(_ gorums.ServerContext, req *unimplemented.Request) {
	s.received <- req.GetValue()
}

var _ unimplemented.PartialTestServer = partialSrv{}

// errorLog is a server interceptor that records the error of each handler,
// keyed by method name.
type errorLog struct {
	mu   sync.Mutex
	errs map[string]error
}

func (l *errorLog) intercept(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
	err := next(ctx, in, send)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs[in.GetMethod()] = err
	return err
}

func (l *errorLog) code(method string) (codes.Code, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	err, ok := l.errs["unimplemented.PartialTest."+method]
	return status.Code(err), ok
}

// newNode returns a node of a server that runs a [partialSrv].
func newNode(t *testing.T, opts ...gorums.ServerOption) (*gorums.Node, partialSrv) {
	t.Helper()
	impl := partialSrv{received: make(chan string, 1)}
	node := gorumstest.Node(t, func(int) gorumstest.ServerIface {
		srv := gorums.NewServer(opts...)
		unimplemented.RegisterPartialTestServer(srv, impl)
		return srv
	})
	return node, impl
}

func request(value string) *unimplemented.Request {
	return unimplemented.Request_builder{Value: value}.Build()
}

// TestUnimplementedTwoWay verifies that an overridden method replies and an
// inherited method replies with codes.Unimplemented.
func TestUnimplementedTwoWay(t *testing.T) {
	node, _ := newNode(t)
	client := unimplemented.NewPartialTestNodeClient(node)
	ctx := gorumstest.Context(t, timeout)

	resp, err := client.Read(ctx, request("read"))
	if err != nil || resp.GetValue() != "read" {
		t.Errorf("Read() = (%v, %v), want value %q", resp, err, "read")
	}
	_, err = client.Audit(ctx, request("audit"))
	if got := status.Code(err); got != codes.Unimplemented {
		t.Errorf("Audit() error = %v, want code %v", err, codes.Unimplemented)
	}
}

// firstReply returns the first reply of a call, which must arrive before ctx
// ends. A streaming call stays open until ctx ends, even after each node has
// replied with an error, so a terminal method cannot show that the error came
// at once.
func firstReply(t *testing.T, ctx context.Context, call *gorums.Call[*unimplemented.Request, *unimplemented.Response]) (string, error) {
	t.Helper()
	for reply := range call.Results() {
		if ctx.Err() != nil {
			break
		}
		return reply.Value.GetValue(), reply.Err
	}
	t.Fatalf("no reply before %v", ctx.Err())
	return "", nil
}

// TestUnimplementedStream verifies that an inherited server-streaming method
// replies with codes.Unimplemented.
func TestUnimplementedStream(t *testing.T) {
	node, _ := newNode(t)
	client := unimplemented.NewPartialTestClient(gorums.Config{node})
	ctx := gorumstest.Context(t, timeout)

	value, err := firstReply(t, ctx, client.ReadStream(ctx, request("stream")))
	if err != nil || value != "stream" {
		t.Errorf("ReadStream() = (%q, %v), want value %q", value, err, "stream")
	}
	_, err = firstReply(t, ctx, client.Watch(ctx, request("watch")))
	if got := status.Code(err); got != codes.Unimplemented {
		t.Errorf("Watch() error = %v, want code %v", err, codes.Unimplemented)
	}
}

// TestUnimplementedOneway verifies that an inherited one-way method sends an
// error reply, which the caller's node records, while the send succeeds.
func TestUnimplementedOneway(t *testing.T) {
	node, impl := newNode(t)
	ctx := gorumstest.Context(t, timeout)

	client := unimplemented.NewPartialTestClient(gorums.Config{node})
	if err := client.Store(ctx, request("store")).Send(); err != nil {
		t.Fatalf("Store() = %v", err)
	}
	if got := gorumstest.Collect(t, timeout, 1, impl.received); len(got) != 1 || got[0] != "store" {
		t.Errorf("Store received %q, want %q", got, "store")
	}
	nodeClient := unimplemented.NewPartialTestNodeClient(node)
	if err := nodeClient.Publish(ctx, request("publish")).Send(); err != nil {
		t.Fatalf("Publish() = %v", err)
	}
	if !gorumstest.WaitUntil(t, timeout, func() bool { return node.UnmatchedErrors() == 1 }) {
		t.Errorf("UnmatchedErrors() = %d, want 1", node.UnmatchedErrors())
	}
}

// TestUnimplementedInterceptor verifies that an interceptor receives the error
// of an inherited method of each call type.
func TestUnimplementedInterceptor(t *testing.T) {
	log := &errorLog{errs: make(map[string]error)}
	node, _ := newNode(t, gorums.WithServerInterceptors(log.intercept))
	nodeClient := unimplemented.NewPartialTestNodeClient(node)
	client := unimplemented.NewPartialTestClient(gorums.Config{node})
	ctx := gorumstest.Context(t, timeout)

	_, _ = nodeClient.Audit(ctx, request("audit"))
	_, _ = firstReply(t, ctx, client.Watch(ctx, request("watch")))
	if err := nodeClient.Publish(ctx, request("publish")).Send(); err != nil {
		t.Fatalf("Publish() = %v", err)
	}
	for _, method := range []string{"Audit", "Watch", "Publish"} {
		var got codes.Code
		if !gorumstest.WaitUntil(t, timeout, func() bool {
			code, ok := log.code(method)
			got = code
			return ok
		}) {
			t.Errorf("interceptor saw no %s request", method)
			continue
		}
		if got != codes.Unimplemented {
			t.Errorf("interceptor %s error code = %v, want %v", method, got, codes.Unimplemented)
		}
	}
}

// recorder is a [gorums.ServiceRegistrar] that stores the handlers of a
// service.
type recorder map[string]gorums.Handler

func (r recorder) RegisterHandler(method string, handler gorums.Handler) { r[method] = handler }

// TestUnimplementedRun verifies that [gorums.Handler.Run] returns the error of
// an inherited method of each call type.
func TestUnimplementedRun(t *testing.T) {
	handlers := recorder{}
	unimplemented.RegisterPartialTestServer(handlers, partialSrv{})
	for _, method := range []string{"Audit", "Watch", "Publish"} {
		t.Run(method, func(t *testing.T) {
			name := "unimplemented.PartialTest." + method
			msg := gorums.Message{Proto: request("run")}
			_, err := handlers[name].Run(t.Context(), &msg)
			if got := status.Code(err); got != codes.Unimplemented {
				t.Errorf("Run() error = %v, want code %v", err, codes.Unimplemented)
			}
		})
	}
}
