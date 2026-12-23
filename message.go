package gorums

import (
	"fmt"

	"github.com/relab/gorums/internal/impl"
	"github.com/relab/gorums/internal/stream"
	"google.golang.org/protobuf/proto"
)

// Message is a request that a server handler or interceptor receives. A Message
// holds the decoded proto message and the wire message. Handlers and interceptors
// must not modify a Message. To change a request, make a new Message from the
// received Message.
//
// This statement replaces the decoded message:
//
//	out := &gorums.Message{Proto: changed, Message: in.Message}
//
// These statements remove the metadata entries from a clone of the wire message:
//
//	out := &gorums.Message{Proto: in.Proto, Message: proto.CloneOf(in.Message)}
//	out.SetEntry(nil)
type Message struct {
	Proto proto.Message
	*stream.Message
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

// MarshalRequest encodes the request m, so that an application can store or order
// the request. [UnmarshalRequest] decodes the bytes, and [Handler.Run] runs the
// decoded request.
//
// The bytes hold the method, the Proto, and the metadata entries of m. The
// metadata entries are the metadata that the client attached to the call, and can
// include credentials. The message ID belongs to the call, so the decoded request
// has no message ID.
func (m *Message) MarshalRequest() ([]byte, error) {
	payload, err := impl.MarshalRequest(m.GetMethod(), m.Proto)
	if err != nil {
		return nil, err
	}
	req := &stream.Message{}
	req.SetMethod(m.GetMethod())
	req.SetPayload(payload)
	if entries := m.GetEntry(); len(entries) != 0 {
		req.SetEntry(entries)
	}
	return proto.Marshal(req)
}

// UnmarshalRequest decodes the request in data. An application uses it to load a
// stored request, or when a protocol delivers an ordered request. [Handler.Run]
// runs the decoded request.
func UnmarshalRequest(data []byte) (*Message, error) {
	req := &stream.Message{}
	if err := proto.Unmarshal(data, req); err != nil {
		return nil, fmt.Errorf("gorums: unmarshaling request: %w", err)
	}
	msg, err := impl.UnmarshalRequest(req)
	if err != nil {
		return nil, err
	}
	return &Message{Proto: msg, Message: req}, nil
}
