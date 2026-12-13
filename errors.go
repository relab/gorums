package gorums

import (
	"github.com/relab/gorums/internal/conn"
	"github.com/relab/gorums/internal/impl"
	"github.com/relab/gorums/internal/stream"
)

// ErrIncomplete is the error of a quorum call that receives too few successful
// responses to reach its quorum. It is returned as the cause of a
// [QuorumCallError] that holds the node errors. Test for it with [errors.Is].
var ErrIncomplete = impl.ErrIncomplete

// ErrSendFailure is the error of a multicast that fails to dispatch to one or
// more nodes. It is returned as the cause of a [QuorumCallError] that holds one
// error per failing node. Test for it with [errors.Is].
var ErrSendFailure = impl.ErrSendFailure

// ErrTypeMismatch is the node error of a response whose type differs from the
// call's response type.
var ErrTypeMismatch = impl.ErrTypeMismatch

// ErrStreamDown is returned for a call whose node's stream is unavailable or
// breaks before the call's response arrives. The server may have handled a
// call that fails with ErrStreamDown, so a caller that retries the call must
// tolerate that the request reaches the server's handler twice.
// It is a gRPC status error with the Unavailable code; test for it with
// [errors.Is], also inside a [QuorumCallError]. The code alone does not tell
// it apart from other node errors.
var ErrStreamDown = stream.ErrStreamDown

// ErrNodeClosed is returned for a call enqueued after its node was closed.
// It is a gRPC status error with the Unavailable code; test for it with
// [errors.Is]. The code alone does not tell it apart from other node errors.
var ErrNodeClosed = stream.ErrNodeClosed

// ErrNoNode is the error of a remote call or unicast on a nil node.
// It is a gRPC status error with the InvalidArgument code; test for it with
// [errors.Is]. The code alone does not tell it apart from other
// InvalidArgument errors.
var ErrNoNode = impl.ErrNoNode

// ErrEmptyConfig is the error of a quorum call or multicast on an empty
// configuration.
// It is a gRPC status error with the InvalidArgument code; test for it with
// [errors.Is]. The code alone does not tell it apart from other
// InvalidArgument errors.
var ErrEmptyConfig = impl.ErrEmptyConfig

// ErrScatterCount is the error of a scatter call whose number of requests
// differs from the size of its configuration.
// It is a gRPC status error with the InvalidArgument code; test for it with
// [errors.Is]. The code alone does not tell it apart from other
// InvalidArgument errors.
var ErrScatterCount = impl.ErrScatterCount

// ErrSendQueueFull is the error of a request that a node cannot admit because
// its send queue is full.
// It is a gRPC status error with the Unavailable code; test for it with
// [errors.Is]. The code alone does not tell it apart from other node errors.
var ErrSendQueueFull = stream.ErrSendQueueFull

// ErrSendStalled is reported by [Node.LastErr] while a send to the node has
// been blocked for a second or longer.
var ErrSendStalled = stream.ErrSendStalled

// ErrSkipNode is the error of a node whose request is nil, so the call sends
// nothing to the node. The terminal methods count a skipped node as neither a
// response nor an error, and [Responses.Results] yields its response with
// ErrSkipNode.
var ErrSkipNode = impl.ErrSkipNode

// ErrStopped is returned by [Server.WaitForPeers], [Server.WaitForClients],
// and [Server.WaitForAll] when the server is stopped before the condition is met.
var ErrStopped = conn.ErrStopped

// QuorumCallError is the error of a failed quorum call or multicast.
// [errors.Is] matches its cause, such as [ErrIncomplete] or [ErrSendFailure],
// and each node error. [QuorumCallError.NodeErrors] yields each failed node's
// ID and error.
type QuorumCallError = conn.QuorumCallError
