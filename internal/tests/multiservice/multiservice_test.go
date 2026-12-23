package multiservice_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
	"github.com/relab/gorums/internal/tests/multiservice"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

type alphaSrv struct{}

func (alphaSrv) Heartbeat(_ gorums.ServerContext, in *multiservice.Request) (*multiservice.Response, error) {
	return multiservice.Response_builder{Value: "alpha:" + in.GetValue()}.Build(), nil
}

func (alphaSrv) Read(_ gorums.ServerContext, in *multiservice.Request) (*multiservice.Response, error) {
	return multiservice.Response_builder{Value: "alpha-read:" + in.GetValue()}.Build(), nil
}

type betaSrv struct{}

func (betaSrv) Heartbeat(_ gorums.ServerContext, in *multiservice.Request) (*multiservice.Response, error) {
	return multiservice.Response_builder{Value: "beta:" + in.GetValue()}.Build(), nil
}

func (betaSrv) Write(_ gorums.ServerContext, in *multiservice.Request) (*multiservice.Response, error) {
	return multiservice.Response_builder{Value: "beta-write:" + in.GetValue()}.Build(), nil
}

// TestMultiServiceSharedConfig checks that two services of one proto file
// share one server and one configuration, and that each call reaches the
// service that declares it, also when both services have a method of the
// same name.
func TestMultiServiceSharedConfig(t *testing.T) {
	config := gorumstest.Config(t, 3, func(_ int) gorumstest.ServerIface {
		srv := gorums.NewServer()
		multiservice.RegisterAlphaServer(srv, alphaSrv{})
		multiservice.RegisterBetaServer(srv, betaSrv{})
		return srv
	})
	alpha := multiservice.NewAlphaClient(config)
	beta := multiservice.NewBetaClient(config)
	req := multiservice.Request_builder{Value: "ping"}.Build()

	tests := []struct {
		name string
		call func(t *testing.T) (*multiservice.Response, error)
		want string
	}{
		{
			name: "AlphaHeartbeat",
			call: func(t *testing.T) (*multiservice.Response, error) {
				return alpha.Heartbeat(gorumstest.Context(t, time.Second), req).Majority()
			},
			want: "alpha:ping",
		},
		{
			name: "BetaHeartbeat",
			call: func(t *testing.T) (*multiservice.Response, error) {
				return beta.Heartbeat(gorumstest.Context(t, time.Second), req).Majority()
			},
			want: "beta:ping",
		},
		{
			name: "AlphaRead",
			call: func(t *testing.T) (*multiservice.Response, error) {
				return multiservice.NewAlphaNodeClient(config.Nodes()[0]).Read(gorumstest.Context(t, time.Second), req)
			},
			want: "alpha-read:ping",
		},
		{
			name: "BetaWrite",
			call: func(t *testing.T) (*multiservice.Response, error) {
				return beta.Write(gorumstest.Context(t, time.Second), req).Majority()
			},
			want: "beta-write:ping",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := tt.call(t)
			if err != nil {
				t.Fatalf("call failed: %v", err)
			}
			if got := resp.GetValue(); got != tt.want {
				t.Errorf("response = %q, want %q", got, tt.want)
			}
		})
	}
}

// tracingRegistrar is a [gorums.ServiceRegistrar] that wraps each service
// handler, and registers the wrapper on srv. The registrar records the registered
// methods. The wrapper adds an event to trace for each call.
type tracingRegistrar struct {
	srv     *gorums.Server
	methods []string
	trace   *[]string
}

func (r *tracingRegistrar) RegisterHandler(method string, handler gorums.Handler) {
	r.methods = append(r.methods, method)
	r.srv.RegisterHandler(method, func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		*r.trace = append(*r.trace, "registrar")
		return handler(ctx, in, send)
	})
}

// TestMultiServiceRegistrar checks an application that registers one service on a
// registrar and another service directly on the server. The registrar must
// receive only the methods of its own service.
//
// The server's interceptors must run before the registrar's handler, so that an
// interceptor can reject a call before the registrar acts on the call.
func TestMultiServiceRegistrar(t *testing.T) {
	var trace []string // the calls run one at a time
	var registrar *tracingRegistrar
	node := gorumstest.Node(t, func(int) gorumstest.ServerIface {
		srv := gorums.NewServer(gorums.WithServerInterceptors(
			func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
				trace = append(trace, "interceptor")
				return next(ctx, in, send)
			},
		))
		registrar = &tracingRegistrar{srv: srv, trace: &trace}
		multiservice.RegisterAlphaServer(srv, alphaSrv{})
		multiservice.RegisterBetaServer(registrar, betaSrv{})
		return srv
	})
	if want := []string{"multiservice.Beta.Heartbeat", "multiservice.Beta.Write"}; !slices.Equal(registrar.methods, want) {
		t.Errorf("registered methods = %q, want %q", registrar.methods, want)
	}

	req := multiservice.Request_builder{Value: "ping"}.Build()
	tests := []struct {
		name      string
		call      func() (*multiservice.Response, error)
		want      string
		wantTrace []string
	}{
		{
			name: "Server",
			call: func() (*multiservice.Response, error) {
				return multiservice.NewAlphaClient(gorums.Config{node}).Heartbeat(gorumstest.Context(t, time.Second), req).First()
			},
			want:      "alpha:ping",
			wantTrace: []string{"interceptor"},
		},
		{
			name: "Registrar",
			call: func() (*multiservice.Response, error) {
				return multiservice.NewBetaClient(gorums.Config{node}).Heartbeat(gorumstest.Context(t, time.Second), req).First()
			},
			want:      "beta:ping",
			wantTrace: []string{"interceptor", "registrar"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			trace = nil
			resp, err := tt.call()
			if err != nil {
				t.Fatalf("call failed: %v", err)
			}
			if got := resp.GetValue(); got != tt.want {
				t.Errorf("response = %q, want %q", got, tt.want)
			}
			if !slices.Equal(trace, tt.wantTrace) {
				t.Errorf("trace = %q, want %q", trace, tt.wantTrace)
			}
		})
	}
}

// clientBetaSrv is a Beta service that records the client of each write. The
// request's metadata identifies the client.
type clientBetaSrv struct {
	betaSrv
	clients []string
}

func (s *clientBetaSrv) Write(ctx gorums.ServerContext, in *multiservice.Request) (*multiservice.Response, error) {
	s.clients = append(s.clients, metadata.ValueFromIncomingContext(ctx, "client-id")...)
	return s.betaSrv.Write(ctx, in)
}

// replica is a [gorums.ServiceRegistrar] that stores the service handlers. On
// srv, the replica registers a handler that passes each request to order. The
// order function runs the request on every replica.
type replica struct {
	srv      *gorums.Server
	handlers map[string]gorums.Handler
	order    func(data []byte) (proto.Message, error)
}

func (r *replica) RegisterHandler(method string, handler gorums.Handler) {
	r.handlers[method] = handler
	r.srv.RegisterHandler(method, func(_ gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
		data, err := in.MarshalRequest()
		if err != nil {
			return err
		}
		resp, err := r.order(data)
		if err != nil {
			return err
		}
		send(resp)
		return nil
	})
}

// execute decodes a request from data and runs the service's handler.
func (r *replica) execute(ctx context.Context, data []byte) (proto.Message, error) {
	req, err := gorums.UnmarshalRequest(data)
	if err != nil {
		return nil, err
	}
	return r.handlers[req.GetMethod()].Run(ctx, req)
}

// TestMultiServiceRegistrarReplicates checks that a registrar can replicate a
// service. The client calls one of two replicas. Both replicas must run the
// request with its message and metadata, and the client must get the reply.
func TestMultiServiceRegistrarReplicates(t *testing.T) {
	var replicas []*replica
	order := func(data []byte) (resp proto.Message, err error) {
		for _, r := range replicas {
			if resp, err = r.execute(t.Context(), data); err != nil {
				return nil, err
			}
		}
		return resp, nil
	}
	impls := []*clientBetaSrv{{}, {}}
	config := gorumstest.Config(t, len(impls), func(i int) gorumstest.ServerIface {
		r := &replica{srv: gorums.NewServer(), handlers: make(map[string]gorums.Handler), order: order}
		replicas = append(replicas, r)
		multiservice.RegisterBetaServer(r, impls[i])
		return r.srv
	})

	ctx := metadata.AppendToOutgoingContext(gorumstest.Context(t, time.Second), "client-id", "c1")
	req := multiservice.Request_builder{Value: "ping"}.Build()
	resp, err := multiservice.NewBetaClient(config[:1]).Write(ctx, req).First()
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, want := resp.GetValue(), "beta-write:ping"; got != want {
		t.Errorf("response = %q, want %q", got, want)
	}
	for i, impl := range impls {
		if want := []string{"c1"}; !slices.Equal(impl.clients, want) {
			t.Errorf("replica %d: clients = %q, want %q", i, impl.clients, want)
		}
	}
}
