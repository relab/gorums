package gorums

import (
	"github.com/relab/gorums/internal/stream"
	"google.golang.org/protobuf/proto"
)

// Message is a request as a server handler or interceptor receives it. It holds
// both the decoded proto message and the wire message. [AsProto] returns the
// proto message as its concrete type.
type Message struct {
	Proto proto.Message
	*stream.Message
}

// MetadataEntry is a key-value pair in a message's metadata.
type MetadataEntry = stream.MetadataEntry

// AsProto returns the given msg as type T. It returns the zero value of T if
// msg is nil or its proto message is not a T.
func AsProto[T proto.Message](msg *Message) T {
	var zero T
	if msg == nil || msg.Proto == nil {
		return zero
	}
	if req, ok := msg.Proto.(T); ok {
		return req
	}
	return zero
}
