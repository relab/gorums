package gorums_test

import (
	"reflect"
	"testing"

	"github.com/relab/gorums"
	"github.com/relab/gorums/cmd/protoc-gen-gorums/dev"
	"github.com/relab/gorums/internal/testutils/mock"
	"google.golang.org/grpc/metadata"
	pb "google.golang.org/protobuf/types/known/wrapperspb"
)

func TestMessageAs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		msg        *gorums.Message
		wantNil    bool
		wantResult int64
	}{
		{
			name:       "Success",
			msg:        &gorums.Message{Proto: dev.Response_builder{Result: 42}.Build()},
			wantNil:    false,
			wantResult: 42,
		},
		{
			name:    "NilMessage",
			msg:     nil,
			wantNil: true,
		},
		{
			name:    "WrongType",
			msg:     &gorums.Message{Proto: dev.Request_builder{Value: "request"}.Build()},
			wantNil: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := tc.msg.As[*dev.Response]()
			if tc.wantNil {
				if req != nil {
					t.Errorf("%v.As[*dev.Response]() returned %v, want nil", tc.msg, req)
				}
				return
			}
			if req == nil {
				t.Errorf("%v.As[*dev.Response]() returned nil, want *dev.Response", tc.msg)
			}
			if got := req.GetResult(); got != tc.wantResult {
				t.Errorf("GetResult() = %d, want %d", got, tc.wantResult)
			}
		})
	}
}

// TestMessageRequestRoundTrip checks that a request survives MarshalRequest and
// UnmarshalRequest with its method, message, and metadata, and without the
// message ID of the call that carried it.
func TestMessageRequestRoundTrip(t *testing.T) {
	ctx := metadata.AppendToOutgoingContext(t.Context(), "k", "v")
	msg := pb.String("x")
	req, err := gorums.NewRequest(ctx, mock.TestMethod, msg)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if got := req.GetMethod(); got != mock.TestMethod {
		t.Errorf("NewRequest: method = %q, want %q", got, mock.TestMethod)
	}
	if req.Proto != msg {
		t.Errorf("NewRequest: Proto = %v, want the message passed in", req.Proto)
	}

	data, err := req.MarshalRequest()
	if err != nil {
		t.Fatalf("MarshalRequest: %v", err)
	}
	got, err := gorums.UnmarshalRequest(data)
	if err != nil {
		t.Fatalf("UnmarshalRequest: %v", err)
	}
	if m := got.GetMethod(); m != mock.TestMethod {
		t.Errorf("method = %q, want %q", m, mock.TestMethod)
	}
	if v := got.As[*pb.StringValue]().GetValue(); v != "x" {
		t.Errorf("message value = %q, want %q", v, "x")
	}
	entries := got.GetEntry()
	if len(entries) != 1 || entries[0].GetKey() != "k" || entries[0].GetValue() != "v" {
		t.Errorf("metadata entries = %v, want one entry k=v", entries)
	}
	if seq := got.GetMessageSeqNo(); seq != 0 {
		t.Errorf("message ID = %d, want 0", seq)
	}
}

// TestMessageUnmarshalRequestRejects checks that UnmarshalRequest returns an error
// for bytes that are not a request, and for a method that is not registered.
func TestMessageUnmarshalRequestRejects(t *testing.T) {
	unknown, err := gorums.NewRequest(t.Context(), "unknown.Service.Method", pb.String("x"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	unknownData, err := unknown.MarshalRequest()
	if err != nil {
		t.Fatalf("MarshalRequest: %v", err)
	}
	tests := []struct {
		name string
		data []byte
	}{
		{name: "NotARequest", data: []byte{0xff, 0xff}},
		{name: "UnknownMethod", data: unknownData},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := gorums.UnmarshalRequest(tc.data); err == nil {
				t.Error("UnmarshalRequest returned no error")
			}
		})
	}
}

// TestMessageMarshalRequestWithoutWireMessage checks that a message built without a
// wire message cannot be marshaled as a request, since it has no method.
func TestMessageMarshalRequestWithoutWireMessage(t *testing.T) {
	tests := []struct {
		name string
		msg  *gorums.Message
	}{
		{name: "Nil", msg: nil},
		{name: "OnlyProto", msg: &gorums.Message{Proto: pb.String("x")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.msg.MarshalRequest(); err == nil {
				t.Error("MarshalRequest returned no error")
			}
		})
	}
}

// TestMessageMarshalRequestUsesProto checks that MarshalRequest marshals the
// request's current Proto, not the payload that the request arrived with. An
// interceptor may change the request before an application stores or orders
// it, and the handler that Apply runs must see that change.
func TestMessageMarshalRequestUsesProto(t *testing.T) {
	req, err := gorums.NewRequest(t.Context(), mock.TestMethod, pb.String("raw"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Proto = pb.String("normalized")
	data, err := req.MarshalRequest()
	if err != nil {
		t.Fatalf("MarshalRequest: %v", err)
	}
	got, err := gorums.UnmarshalRequest(data)
	if err != nil {
		t.Fatalf("UnmarshalRequest: %v", err)
	}
	if v := got.As[*pb.StringValue]().GetValue(); v != "normalized" {
		t.Errorf("decoded request value = %q, want %q", v, "normalized")
	}
}

// TestMessageMethodSet checks that Message, which embeds the wire message,
// gains none of the runtime's internal helpers or fields as methods: an
// application could call them, and they would become part of Gorums' API.
func TestMessageMethodSet(t *testing.T) {
	typ := reflect.TypeFor[*gorums.Message]()
	for _, name := range []string{"AppendToIncomingContext", "GetReceiverId", "SetReceiverId"} {
		if _, ok := typ.MethodByName(name); ok {
			t.Errorf("gorums.Message has method %s, want none", name)
		}
	}
}
