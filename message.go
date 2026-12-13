package gorums

import (
	"github.com/relab/gorums/internal/stream"
	"google.golang.org/protobuf/proto"
)

// Message is a request as a server handler or interceptor receives it. It holds
// both the decoded proto message and the wire message.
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
