package gorums

import (
	"testing"

	"github.com/relab/gorums/internal/conn"
	"google.golang.org/grpc/metadata"
)

// TestNewServerToleratesNilOptions verifies that NewServer skips nil
// ServerOptions rather than panicking, so callers that thread an optional
// option (for example [NewLocalServers]) can pass nil.
func TestNewServerToleratesNilOptions(t *testing.T) {
	srv := NewServer(nil, WithServerRecvQueue(8), nil) //nolint:gocritic // nil in several positions is the case under test
	if srv == nil {
		t.Fatal("NewServer returned nil")
	}
	srv.Stop()
}

// TestWithDialQueueOptions verifies that WithDialSendQueue and
// WithDialRecvQueue each set one queue size of outbound channels, and that an
// unset size keeps its default.
func TestWithDialQueueOptions(t *testing.T) {
	tests := []struct {
		name     string
		opts     []DialOption
		wantRecv uint
		wantSend uint
	}{
		{name: "Unset", wantRecv: DefaultRecvQueueSize, wantSend: DefaultSendQueueSize},
		{name: "SendOnly", opts: []DialOption{WithDialSendQueue(64)}, wantRecv: DefaultRecvQueueSize, wantSend: 64},
		{name: "RecvOnly", opts: []DialOption{WithDialRecvQueue(128)}, wantRecv: 128, wantSend: DefaultSendQueueSize},
		{name: "Both", opts: []DialOption{WithDialRecvQueue(128), WithDialSendQueue(64)}, wantRecv: 128, wantSend: 64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := conn.NewDialOptions()
			for _, opt := range tt.opts {
				opt(&opts)
			}
			if opts.RecvQueueSize != tt.wantRecv {
				t.Errorf("RecvQueueSize = %d, want %d", opts.RecvQueueSize, tt.wantRecv)
			}
			if opts.SendQueueSize != tt.wantSend {
				t.Errorf("SendQueueSize = %d, want %d", opts.SendQueueSize, tt.wantSend)
			}
		})
	}
}

// TestWithServerQueueOptions verifies that WithServerSendQueue and
// WithServerRecvQueue each set one queue size of the server, and that an
// unset size keeps its default.
func TestWithServerQueueOptions(t *testing.T) {
	tests := []struct {
		name     string
		opts     []ServerOption
		wantRecv uint
		wantSend uint
	}{
		{name: "Unset", wantRecv: DefaultRecvQueueSize, wantSend: DefaultSendQueueSize},
		{name: "SendOnly", opts: []ServerOption{WithServerSendQueue(64)}, wantRecv: DefaultRecvQueueSize, wantSend: 64},
		{name: "RecvOnly", opts: []ServerOption{WithServerRecvQueue(128)}, wantRecv: 128, wantSend: DefaultSendQueueSize},
		{name: "Both", opts: []ServerOption{WithServerRecvQueue(128), WithServerSendQueue(64)}, wantRecv: 128, wantSend: 64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := newServerOptions(tt.opts...)
			if opts.recvQueueSize != tt.wantRecv {
				t.Errorf("recvQueueSize = %d, want %d", opts.recvQueueSize, tt.wantRecv)
			}
			if opts.sendQueueSize != tt.wantSend {
				t.Errorf("sendQueueSize = %d, want %d", opts.sendQueueSize, tt.wantSend)
			}
		})
	}
}

// TestQueueOptionsPanicOnZero verifies that each queue-size option panics when
// given a size of 0.
func TestQueueOptionsPanicOnZero(t *testing.T) {
	tests := []struct {
		name string
		call func()
	}{
		{name: "WithDialSendQueue", call: func() { WithDialSendQueue(0) }},
		{name: "WithDialRecvQueue", call: func() { WithDialRecvQueue(0) }},
		{name: "WithServerSendQueue", call: func() { WithServerSendQueue(0) }},
		{name: "WithServerRecvQueue", call: func() { WithServerRecvQueue(0) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("%s(0) did not panic", tt.name)
				}
			}()
			tt.call()
		})
	}
}

// TestWithMetadataJoinsInsteadOfOverwrites verifies that WithMetadata joins its
// argument with any previously set metadata rather than overwriting it. This is
// important when withServer is applied before a user-supplied WithMetadata,
// because the node-id key set by withServer must survive the subsequent
// WithMetadata call.
func TestWithMetadataJoinsInsteadOfOverwrites(t *testing.T) {
	const nodeIDKey = "x-gorums-node-id"

	opts := conn.NewDialOptions()

	// Simulate what withServer does: set node-id metadata first.
	opts.Metadata = metadata.Join(opts.Metadata, metadata.Pairs(nodeIDKey, "42"))

	// Now apply a user-supplied WithMetadata; it must not clobber the node-id.
	WithMetadata(metadata.Pairs("x-custom", "hello"))(&opts)

	if vals := opts.Metadata.Get(nodeIDKey); len(vals) == 0 {
		t.Errorf("WithMetadata overwrote %q metadata set by withServer; got none", nodeIDKey)
	}
	if vals := opts.Metadata.Get("x-custom"); len(vals) == 0 {
		t.Errorf("WithMetadata did not retain user-supplied key %q", "x-custom")
	}
}
