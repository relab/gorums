package gorums

import (
	"github.com/relab/gorums/internal/impl"
	"github.com/relab/gorums/internal/stream"
	"google.golang.org/protobuf/proto"
)

// Call is the handle for a lazily dispatched quorum call.
// A terminal method such as Majority, First, or Threshold dispatches
// the call and returns its result. In a streaming quorum call,
// the server can send multiple responses, and the response iterator continues
// until the context is canceled or the caller stops iterating.
// Register interceptors with [Call.Intercept] before the call is dispatched.
// A Call may be dispatched once.
type Call[Req, Resp proto.Message] = impl.Call[Req, Resp]

// OnewayCall is the handle for a lazily dispatched one-way multicast or
// unicast call. [impl.OnewayCall.Send] or [impl.OnewayCall.Async] dispatches
// the call, and it can be dispatched only once.
type OnewayCall[Req proto.Message] = impl.OnewayCall[Req]

// OnewayAsync is a handle returned by [impl.OnewayCall.Async].
// See [impl.OnewayAsync.Wait].
type OnewayAsync = impl.OnewayAsync

// CallContext provides an interceptor with the context and state of a call.
// An interceptor reads the call through the accessors [CallContext.Request],
// [CallContext.Config], [CallContext.Method], [CallContext.Nodes],
// [CallContext.Node], and [CallContext.Size].
type CallContext[Req, Resp proto.Message] = impl.CallContext[Req, Resp]

// ClientInterceptor can change a call's requests and transform its responses.
type ClientInterceptor[Req, Resp proto.Message] = impl.ClientInterceptor[Req, Resp]

// MapRequest returns an interceptor that sets the request of each node to
// fn(req, node). Intercept calls fn at once, for each node in configuration
// order. Returning nil for a node skips that node with [ErrSkipNode].
func MapRequest[Req, Resp proto.Message](fn func(Req, *Node) Req) ClientInterceptor[Req, Resp] {
	return impl.MapRequest[Req, Resp](fn)
}

// MapResponse returns an interceptor that replaces each successful response
// with fn(resp, node). Node errors pass through unchanged.
func MapResponse[Req, Resp proto.Message](fn func(Resp, *Node) Resp) ClientInterceptor[Req, Resp] {
	return impl.MapResponse[Req](fn)
}

// Responses holds the responses of a quorum call. A terminal method such as
// First, Majority, or Threshold waits for enough responses and returns the
// result, and [Responses.Results] yields each response as it arrives.
type Responses[Resp proto.Message] = impl.Responses[Resp]

// Agreement contains a representative value and the successful node
// responses that established it. Responses are retained in arrival order.
// [Responses.Matching] returns an Agreement.
type Agreement[Resp proto.Message] = impl.Agreement[Resp]

// Correctable is the result of a quorum call that updates as responses arrive.
// Its level is the number of successful responses so far.
type Correctable[Resp any] = impl.Correctable[Resp]

// ResponseSeq yields the responses from a quorum call.
type ResponseSeq[T proto.Message] = impl.ResponseSeq[T]

// AggregateFunc aggregates the responses of a quorum call into a result of
// type Out, which may differ from the response type. It receives the call's
// single-use response sequence, decides how to handle each node error, and
// decides when to stop. [Responses.Aggregate] runs an AggregateFunc.
type AggregateFunc[Resp proto.Message, Out any] = impl.AggregateFunc[Resp, Out]

// NodeResponse contains a node's response value or error, and the round-trip
// time of the response.
type NodeResponse[T any] = stream.NodeResponse[T]
