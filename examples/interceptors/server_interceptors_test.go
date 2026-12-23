package interceptors

import (
	"testing"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	pb "google.golang.org/protobuf/types/known/wrapperspb"
)

// TestMetadataInterceptor checks that the handler's context holds the metadata of
// the call and the metadata of the interceptor. The test also checks that the
// interceptor does not modify the request.
func TestMetadataInterceptor(t *testing.T) {
	in := gorumstest.Request(t, metadata.AppendToOutgoingContext(t.Context(), "k", "v"), "test.Method", pb.String("x"))
	want := proto.CloneOf(in.Message)
	ctx := gorums.ServerContext{Context: metadata.NewIncomingContext(t.Context(), metadata.Pairs("k", "v"))}
	handler := func(ctx gorums.ServerContext, _ *gorums.Message, _ func(proto.Message)) error {
		for key, value := range map[string]string{"k": "v", "customKey": "customValue"} {
			if got := metadata.ValueFromIncomingContext(ctx, key); len(got) != 1 || got[0] != value {
				t.Errorf("metadata %q = %q, want %q", key, got, value)
			}
		}
		return nil
	}
	if err := MetadataInterceptor(ctx, in, func(proto.Message) {}, handler); err != nil {
		t.Errorf("MetadataInterceptor: %v", err)
	}
	if !proto.Equal(in.Message, want) {
		t.Errorf("request = %v, want %v", in.Message, want)
	}
}
