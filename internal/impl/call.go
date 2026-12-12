package impl

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/relab/gorums/internal/conn"
	"github.com/relab/gorums/internal/stream"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Call is exported and documented as gorums.Call.
type Call[Req, Resp proto.Message] struct {
	*Responses[Resp]
	ctx *CallContext[Req, Resp]
}

// ClientInterceptor is exported and documented as gorums.ClientInterceptor.
type ClientInterceptor[Req, Resp proto.Message] func(ctx *CallContext[Req, Resp], next ResponseSeq[Resp]) ResponseSeq[Resp]

// MapRequest is exported and documented as gorums.MapRequest.
func MapRequest[Req, Resp proto.Message](fn func(Req, *Node) Req) ClientInterceptor[Req, Resp] {
	return func(ctx *CallContext[Req, Resp], next ResponseSeq[Resp]) ResponseSeq[Resp] {
		if fn != nil {
			ctx.mapRequests(fn)
		}
		return next
	}
}

// MapResponse is exported and documented as gorums.MapResponse.
func MapResponse[Req, Resp proto.Message](fn func(Resp, *Node) Resp) ClientInterceptor[Req, Resp] {
	return func(ctx *CallContext[Req, Resp], next ResponseSeq[Resp]) ResponseSeq[Resp] {
		if fn == nil {
			return next
		}
		// Wrap the response iterator with the transformation logic.
		return func(yield func(NodeResponse[Resp]) bool) {
			for resp := range next {
				// We only apply the transformation if there is no error.
				// Errors are passed through as-is.
				if resp.Err == nil {
					if node := ctx.Node(resp.NodeID); node != nil {
						resp.Value = fn(resp.Value, node)
					}
				}
				if !yield(resp) {
					return
				}
			}
		}
	}
}

// Intercept registers interceptors for this call, applied in call-site order.
// It returns the same handle for fluent chaining:
//
//	resp, err := client.ReadQC(ctx, req).Intercept(logging, audit).Majority()
//
// Intercept must be called before any method that dispatches the call: a
// terminal method, [Call.Async], [Responses.Correctable], or
// [Responses.Results]. Calling it after the call was dispatched panics. Nil
// interceptors are ignored.
func (c *Call[Req, Resp]) Intercept(ics ...ClientInterceptor[Req, Resp]) *Call[Req, Resp] {
	c.ctx.intercept(ics...)
	// The interceptors may have wrapped the response sequence; re-sync the
	// embedded Responses so its terminal methods observe the wrapped sequence.
	c.Responses.seq = c.ctx.responseSeq
	return c
}

// Async sends the requests now and returns the dispatched responses, so a
// single goroutine can keep several quorum calls in flight, in send order:
//
//	a := client.WriteQC(ctx, reqA).Async()
//	b := client.WriteQC(ctx, reqB).Async()
//	_, errA := a.Majority()
//	_, errB := b.Majority()
//
// Any terminal method collects the replies later. A call buffers one reply per
// node, and a streaming call buffers ten. A streaming call whose nodes send
// more replies holds up the node's receive path until the caller reads them or
// the context ends, so read the replies of such a call soon, or use
// [Responses.Correctable].
//
// Async dispatches the call. Calling Async or [Call.Intercept] after the call
// was dispatched panics.
func (c *Call[Req, Resp]) Async() *Responses[Resp] {
	if c.ctx.dispatched.Swap(true) {
		panic("gorums: Call.Async called after the call was dispatched")
	}
	c.ctx.sendOnce.Do(c.ctx.send)
	return c.Responses
}

// OnewayCall is exported and documented as gorums.OnewayCall.
type OnewayCall[Req proto.Message] struct {
	ctx     *CallContext[Req, *emptypb.Empty]
	unicast bool
}

// Intercept registers interceptors for this one-way call, applied in call-site
// order, and returns the same handle for fluent chaining. It must be called
// before [OnewayCall.Send] or [OnewayCall.Async]; calling it after dispatch
// panics. Nil interceptors are ignored. Only request transforms (see
// [MapRequest]) take effect for one-way calls, since no responses are collected.
func (c *OnewayCall[Req]) Intercept(ics ...ClientInterceptor[Req, *emptypb.Empty]) *OnewayCall[Req] {
	c.ctx.intercept(ics...)
	return c
}

// Send tries to dispatch the one-way call for each destination. A destination
// whose send queue is full rejects the call with [stream.ErrSendQueueFull],
// and Send continues with the remaining destinations. Queued calls may still
// be waiting to be dispatched when Send returns.
//
// Send returns:
//   - nil, if every destination that was not skipped accepted the call;
//   - the context's error, if the context had already ended; nothing is sent;
//   - [ErrNoNode] for a missing unicast node, [ErrEmptyConfig] for an empty
//     multicast configuration, or [ErrScatterCount] if the scatter request
//     count differs from the number of nodes;
//   - for unicast, the node's dispatch error, such as [stream.ErrNodeClosed];
//   - for multicast, a [conn.QuorumCallError] with cause [ErrSendFailure] that
//     holds one error per failing node.
//
// Send checks the context before dispatch. Queued calls stay queued when the
// context ends, so the caller may cancel it as soon as Send returns.
// [Node.LastErr] reports the node's stream health.
//
// Calling Send or [OnewayCall.Async] again on the same call panics.
func (c *OnewayCall[Req]) Send() error {
	if err := c.dispatch(); err != nil {
		return err
	}
	return c.result(c.ctx.admit(context.WithoutCancel(c.ctx.Context)))
}

// Async tries to dispatch the one-way call for each destination and returns
// a handle for waiting until dispatch finishes. A destination whose send queue
// is full rejects the call with [stream.ErrSendQueueFull], and Async continues
// with the remaining destinations. Queued calls may still be waiting to be dispatched when Async
// returns, so a goroutine can start several calls before waiting for them:
//
//	h := client.WriteMulticast(ctx, msg).Async()
//	// ... dispatch more calls ...
//	err := h.Wait()
//
// The handle's [OnewayAsync.Wait] method reports dispatch errors. Keep the
// handle if the caller needs those errors.
//
// The call's context bounds the wait for dispatch. When the context ends,
// Gorums discards calls still in a send queue. Some calls may still reach
// their handlers after cancellation.
//
// Calling [OnewayCall.Send] or Async again on the same call panics.
func (c *OnewayCall[Req]) Async() *OnewayAsync {
	if err := c.dispatch(); err != nil {
		return &OnewayAsync{collect: func() error { return err }}
	}
	c.ctx.responseChan = make(chan NodeResponse[*stream.Message], c.ctx.config.Size())
	failed := c.ctx.admit(c.ctx.Context)
	return &OnewayAsync{collect: func() error { return c.collect(failed) }}
}

// dispatch marks the call as dispatched and returns the error that the call
// reports instead of sending, if any: the error that the handle holds, or the
// error of a context that has already ended. It panics if the call was already
// dispatched.
func (c *OnewayCall[Req]) dispatch() error {
	if c.ctx.dispatched.Swap(true) {
		panic("gorums: OnewayCall.Send or OnewayCall.Async called more than once on the same handle")
	}
	if c.ctx.err != nil {
		return c.ctx.err
	}
	return c.ctx.Err()
}

// collect waits for the outcome of every accepted request and returns the
// result of the call. The failed responses hold the admission failures. If the
// context ends first, each node whose request has no outcome fails with the
// context error.
func (c *OnewayCall[Req]) collect(failed []NodeResponse[*stream.Message]) error {
	// pending holds the nodes whose accepted request has no outcome yet.
	pending := make([]ID, 0, c.ctx.config.Size()-len(failed))
	for _, n := range c.ctx.config {
		if !slices.ContainsFunc(failed, func(r NodeResponse[*stream.Message]) bool { return r.NodeID == n.ID() }) {
			pending = append(pending, n.ID())
		}
	}
	for range len(pending) {
		r, err := c.receive()
		if err != nil {
			for _, id := range pending {
				failed = append(failed, NodeResponse[*stream.Message]{NodeID: id, Err: err})
			}
			break
		}
		pending = slices.DeleteFunc(pending, func(id ID) bool { return id == r.NodeID })
		if r.Err != nil {
			failed = append(failed, r)
		}
	}
	return c.result(failed)
}

// result returns the error of a one-way call whose failed responses hold one
// error per failed node. A skipped node ([ErrSkipNode]) is left out, so that
// unicast and multicast treat a skip the same way. Unicast returns its single
// error. Multicast returns the errors in a [conn.QuorumCallError] with cause
// [ErrSendFailure].
func (c *OnewayCall[Req]) result(failed []NodeResponse[*stream.Message]) error {
	if c.unicast {
		if len(failed) == 0 || errors.Is(failed[0].Err, ErrSkipNode) {
			return nil
		}
		return failed[0].Err
	}
	var errs []conn.NodeError
	for _, r := range failed {
		if !errors.Is(r.Err, ErrSkipNode) {
			errs = append(errs, conn.NewNodeError(r.NodeID, r.Err))
		}
	}
	if len(errs) > 0 {
		return conn.NewQuorumCallError(ErrSendFailure, errs)
	}
	return nil
}

// receive returns the next send confirmation. A confirmation already buffered
// is returned even if the context has ended, so a call whose sends completed
// reports them after its context is done. The context error is returned only
// when no confirmation is available.
func (c *OnewayCall[Req]) receive() (NodeResponse[*stream.Message], error) {
	select {
	case r := <-c.ctx.responseChan:
		return r, nil
	default:
	}
	select {
	case r := <-c.ctx.responseChan:
		return r, nil
	case <-c.ctx.Done():
		return NodeResponse[*stream.Message]{}, c.ctx.Err()
	}
}

// OnewayAsync is exported and documented as gorums.OnewayAsync.
type OnewayAsync struct {
	collect func() error
	once    sync.Once
	err     error
}

// Wait waits for a one-way call to finish dispatching to each destination.
// The call's context bounds the wait. One-way calls have no application reply.
//
// Wait returns any dispatch errors. If the context ends during the wait, Wait
// reports the context error for each destination whose dispatch is still
// pending, alongside any known errors.
//
// A stalled destination can block Wait until the context ends. Release locks
// needed for protocol progress before calling Wait. A server handler that
// relays requests in FIFO order calls Async before ServerContext.Release
// and Wait afterwards.
//
// Wait may be called more than once, also concurrently, and returns the same
// result each time.
func (a *OnewayAsync) Wait() error {
	a.once.Do(func() { a.err = a.collect() })
	return a.err
}
