package gorums

import (
	"context"
	"errors"
	"fmt"

	"github.com/relab/gorums/internal/impl"
	"github.com/relab/gorums/internal/stream"
	"google.golang.org/protobuf/proto"
)

// Message is a request as a server handler or interceptor receives it. It holds
// both the decoded proto message and the wire message.
type Message struct {
	Proto proto.Message
	*stream.Message
	receiver ID // the server that received the request; 0 if none did
}

// MetadataEntry is a key-value pair in a message's metadata.
type MetadataEntry = stream.MetadataEntry

// As returns the proto message of m as type T. It returns the zero value of T
// if m is nil or its proto message is not a T.
func (m *Message) As[T proto.Message]() T {
	var zero T
	if m == nil || m.Proto == nil {
		return zero
	}
	if req, ok := m.Proto.(T); ok {
		return req
	}
	return zero
}

// NewRequest returns a request for method with msg, as a client would send it:
// its metadata is the outgoing metadata of ctx. A test can run the request with
// [Server.Apply], whose handler then gets the method and metadata as in a call
// that a server received. A handler or interceptor that a test calls directly
// gets the metadata only from the request's entries, not from its context.
func NewRequest(ctx context.Context, method string, msg proto.Message) (*Message, error) {
	wire, err := stream.NewRequest(ctx, 0, method, msg)
	if err != nil {
		return nil, err
	}
	return &Message{Proto: msg, Message: wire}, nil
}

// MarshalRequest returns the wire form of the request m: its method, message
// and metadata, and the ID of the server that received it, without the message
// ID and status of the call that carried it. The message is m.Proto, so a
// change that an interceptor made to it is kept; if m.Proto is nil, it is the
// payload that the request arrived with. An application can store, order, or
// forward the wire form, decode it with [UnmarshalRequest], and run it with
// [Server.Apply]. MarshalRequest returns an error if m has no method, as for a
// [Message] that holds only its Proto.
func (m *Message) MarshalRequest() ([]byte, error) {
	if m == nil || m.Message == nil || m.GetMethod() == "" {
		return nil, errors.New("gorums: marshal request: the message has no method")
	}
	payload := m.GetPayload()
	if m.Proto != nil {
		var err error
		if payload, err = proto.Marshal(m.Proto); err != nil {
			return nil, fmt.Errorf("gorums: marshal request: %w", err)
		}
	}
	stored := &stream.StoredRequest{}
	stored.SetMethod(m.GetMethod())
	stored.SetEntry(m.GetEntry())
	stored.SetPayload(payload)
	stored.SetReceiverId(m.receiver)
	return proto.Marshal(stored)
}

// UnmarshalRequest decodes a request from its wire form. The wire form is what
// [Message.MarshalRequest] returns. UnmarshalRequest also decodes the request's
// proto message, by the input type of the request's method. It returns an error
// if data is not a request, or if the request's method is not in the protobuf
// registry, which holds the methods of the generated packages that the program
// imports.
func UnmarshalRequest(data []byte) (*Message, error) {
	stored := &stream.StoredRequest{}
	if err := proto.Unmarshal(data, stored); err != nil {
		return nil, err
	}
	wire := &stream.Message{}
	wire.SetMethod(stored.GetMethod())
	wire.SetEntry(stored.GetEntry())
	wire.SetPayload(stored.GetPayload())
	msg, err := impl.UnmarshalRequest(wire)
	if err != nil {
		return nil, err
	}
	return &Message{Proto: msg, Message: wire, receiver: stored.GetReceiverId()}, nil
}
