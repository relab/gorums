package stream

import (
	"context"
	"time"
)

// NodeRequest is a message to send to a node, together with how to report its outcome.
type NodeRequest struct {
	Ctx          context.Context
	Msg          *Message
	Streaming    bool
	Oneway       bool
	ResponseChan chan<- response
	timing       *replyTiming
}

// wantServerResponse reports whether the request expects server responses:
// two-way calls (RPC, quorum call) and streaming calls (correctable).
func (r NodeRequest) wantServerResponse() bool {
	return r.ResponseChan != nil && !r.Oneway
}

// wantSendConfirmation reports whether the request expects confirmation that
// it was sent: one-way calls (unicast, multicast) with a response channel.
func (r NodeRequest) wantSendConfirmation() bool {
	return r.Oneway && r.ResponseChan != nil
}

// deliver sends resp on the request's response channel, preferring delivery
// even if the request's context has ended. If the channel is full, it waits
// until the context ends. It reports whether resp was delivered.
func (r NodeRequest) deliver(resp response) bool {
	select {
	case r.ResponseChan <- resp:
		return true
	default:
	}
	select {
	case r.ResponseChan <- resp:
		return true
	case <-r.Ctx.Done():
		return false
	}
}

// sendErrorResponse sends a response with err on the request's response
// channel, if it has one.
func (r NodeRequest) sendErrorResponse(nodeID ID, err error) {
	if r.ResponseChan != nil {
		r.deliver(response{NodeID: nodeID, Err: err})
	}
}

// ID identifies a node. A channel with ID 0 belongs to a peer that has no ID.
type ID = uint32

// NodeResponse is exported and documented as gorums.NodeResponse.
type NodeResponse[T any] struct {
	NodeID  ID
	Value   T
	Err     error
	Latency time.Duration
}

// response is a type alias for NodeResponse[*Message] to avoid long type names.
type response = NodeResponse[*Message]
