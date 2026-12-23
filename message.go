package gorums

import (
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
