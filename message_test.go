package gorums_test

import (
	"testing"

	"github.com/relab/gorums"
	"github.com/relab/gorums/cmd/protoc-gen-gorums/dev"
	"github.com/relab/gorums/gorumstest"
	"github.com/relab/gorums/internal/stream"
	"github.com/relab/gorums/internal/testutils/mock"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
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

// TestMessageMarshalRequest checks that MarshalRequest and UnmarshalRequest keep
// the method, message, and metadata of a request. The message ID belongs to the
// call, so the decoded request has no message ID.
//
// An interceptor can replace the Proto and share the wire message. The test
// therefore checks that the bytes hold the Proto, not the payload that arrived.
func TestMessageMarshalRequest(t *testing.T) {
	ctx := metadata.AppendToOutgoingContext(t.Context(), "k", "v")
	in := gorumstest.Request(t, ctx, mock.TestMethod, pb.String("raw"))
	in.SetMessageSeqNo(42)

	out := &gorums.Message{Proto: pb.String("normalized"), Message: in.Message}
	data, err := out.MarshalRequest()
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
	if v := got.As[*pb.StringValue]().GetValue(); v != "normalized" {
		t.Errorf("message = %q, want %q", v, "normalized")
	}
	entries := got.GetEntry()
	if len(entries) != 1 || entries[0].GetKey() != "k" || entries[0].GetValue() != "v" {
		t.Errorf("metadata entries = %v, want one entry k=v", entries)
	}
	if id := got.GetMessageSeqNo(); id != 0 {
		t.Errorf("message ID = %d, want 0", id)
	}
}

// TestMessageMarshalRequestErrors checks that MarshalRequest rejects a request
// that no server can run. A message of the wrong type is an important case,
// because its bytes can decode as the input type with wrong field values.
func TestMessageMarshalRequestErrors(t *testing.T) {
	tests := []struct {
		name   string
		method string
		msg    proto.Message
	}{
		{name: "NoMethod", method: "", msg: pb.String("x")},
		{name: "UnknownMethod", method: "unknown.Service.Method", msg: pb.String("x")},
		{name: "WrongType", method: mock.TestMethod, msg: pb.Int32(42)},
		{name: "NoMessage", method: mock.TestMethod, msg: nil},
		{name: "InvalidUTF8", method: mock.TestMethod, msg: pb.String("\xff")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := &gorums.Message{Proto: tt.msg, Message: gorumstest.Request(t, t.Context(), tt.method, nil).Message}
			if data, err := in.MarshalRequest(); err == nil {
				t.Errorf("MarshalRequest = %q, want an error", data)
			}
		})
	}
	t.Run("OnlyProto", func(t *testing.T) {
		in := &gorums.Message{Proto: pb.String("x")}
		if data, err := in.MarshalRequest(); err == nil {
			t.Errorf("MarshalRequest = %q, want an error", data)
		}
	})
}

// TestMessageUnmarshalRequestErrors checks that UnmarshalRequest returns an error
// for bytes from which the program cannot run a request.
func TestMessageUnmarshalRequestErrors(t *testing.T) {
	unknown, err := proto.Marshal(stream.Message_builder{Method: "unknown.Service.Method"}.Build())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	tests := []struct {
		name string
		data []byte
	}{
		{name: "NotARequest", data: []byte{0xff}},
		{name: "NoMethod", data: nil},
		{name: "UnknownMethod", data: unknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if req, err := gorums.UnmarshalRequest(tt.data); err == nil {
				t.Errorf("UnmarshalRequest = %v, want an error", req)
			}
		})
	}
}
