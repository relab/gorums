package metadata

import (
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type testSrv struct{}

func (testSrv) IDFromMD(ctx gorums.ServerContext, _ *emptypb.Empty) (resp *NodeID, err error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil, status.Error(codes.NotFound, "metadata unavailable")
	}
	v := md.Get("id")
	if len(v) < 1 {
		return nil, status.Error(codes.NotFound, "missing metadata field: id")
	}
	id, err := strconv.ParseUint(v[0], 10, 32)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "value of id field: %q is not a number: %v", v[0], err)
	}
	return NodeID_builder{ID: uint32(id)}.Build(), nil
}

func (testSrv) WhatIP(ctx gorums.ServerContext, _ *emptypb.Empty) (resp *IPAddr, err error) {
	peerInfo, ok := peer.FromContext(ctx)
	if !ok {
		return nil, status.Error(codes.NotFound, "Peer info unavailable")
	}
	return IPAddr_builder{Addr: peerInfo.Addr.String()}.Build(), nil
}

func serverFn(_ int) gorumstest.ServerIface {
	srv := gorums.NewServer()
	RegisterMetadataTestServer(srv, &testSrv{})
	return srv
}

// TestMetadata checks that the server receives metadata set as a dial option
// for the node and metadata set per message in the outgoing context.
func TestMetadata(t *testing.T) {
	const want = uint32(1)
	md := metadata.New(map[string]string{
		"id": fmt.Sprint(want),
	})

	tests := []struct {
		name   string
		nodeMD bool
		msgMD  bool
	}{
		{name: "DialOption", nodeMD: true},
		{name: "PerMessage", msgMD: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []gorumstest.Option
			if tt.nodeMD {
				opts = append(opts, gorums.WithMetadata(md))
			}
			node := gorumstest.Node(t, serverFn, opts...)

			ctx := t.Context()
			if tt.msgMD {
				ctx = metadata.NewOutgoingContext(ctx, md)
			}
			resp, err := NewMetadataTestNodeClient(node).IDFromMD(ctx, &emptypb.Empty{})
			if err != nil {
				t.Fatalf("RPC error: %v", err)
			}
			if got := resp.GetID(); got != want {
				t.Fatalf("IDFromMD() = %d, want %d", got, want)
			}
		})
	}
}

func TestMetadataBinaryPerMessage(t *testing.T) {
	const key = "trace-bin"
	want := []string{"\xff\xfe", "\x00\x80\x01"}
	node := gorumstest.Node(t, func(int) gorumstest.ServerIface {
		check := func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
			got := metadata.ValueFromIncomingContext(ctx, key)
			if !slices.Equal(got, want) {
				return status.Errorf(codes.InvalidArgument, "%s = %q, want %q", key, got, want)
			}
			return next(ctx, in, send)
		}
		srv := gorums.NewServer(gorums.WithServerInterceptors(check))
		RegisterMetadataTestServer(srv, &testSrv{})
		return srv
	})

	ctx := gorumstest.Context(t, 5*time.Second)
	ctx = metadata.AppendToOutgoingContext(ctx, "id", "1", key, want[0], key, want[1])
	resp, err := NewMetadataTestNodeClient(node).IDFromMD(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetID(); got != 1 {
		t.Fatalf("IDFromMD() = %d, want 1", got)
	}
}

func TestPerMessageMetadataAcrossStreamTopologies(t *testing.T) {
	tests := []struct {
		name  string
		dedup bool
	}{
		{name: "Dual"},
		{name: "Dedup", dedup: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []gorumstest.Option
			if tt.dedup {
				opts = append(opts, gorums.WithStreamDedup())
			}
			servers := gorumstest.LocalServers(t, 2, opts...)
			for _, srv := range servers {
				RegisterMetadataTestServer(srv, &testSrv{})
			}
			if tt.dedup {
				ctx := gorumstest.Context(t, 10*time.Second)
				for _, srv := range servers {
					if err := srv.WaitForPeers(ctx, srv.AllPeersConnected); err != nil {
						t.Fatalf("WaitForPeers: %v", err)
					}
				}
			}

			target := gorumstest.PeerNode(t, servers[1].PeerConfig(), 1)
			if target.IsShared() != tt.dedup {
				t.Fatalf("node 1 IsShared = %t, want %t", target.IsShared(), tt.dedup)
			}

			const want = uint32(42)
			ctx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs("id", fmt.Sprint(want)))
			resp, err := NewMetadataTestNodeClient(target).IDFromMD(ctx, &emptypb.Empty{})
			if err != nil {
				t.Fatalf("IDFromMD: %v", err)
			}
			if got := resp.GetID(); got != want {
				t.Fatalf("IDFromMD() = %d, want %d", got, want)
			}
		})
	}
}

func TestMetadataPeerInfo(t *testing.T) {
	node := gorumstest.Node(t, serverFn)
	ip, err := NewMetadataTestNodeClient(node).WhatIP(t.Context(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("RPC error: %v", err)
	}

	if ip.GetAddr() == "" {
		t.Fatalf("WhatIP() == '%s', want non-empty string", ip.GetAddr())
	}
}
