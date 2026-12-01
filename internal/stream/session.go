package stream

import (
	"cmp"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"
)

// BidiStream abstracts both client-side and server-side bidirectional streams.
// Both grpc.BidiStreamingClient[Message, Message] and
// grpc.BidiStreamingServer[Message, Message] satisfy this interface.
type BidiStream interface {
	Send(*Message) error
	Recv() (*Message, error)
}

// session is a channel's state for one gRPC stream. A session sends queued
// requests on the stream, routes the frames received from the stream, and
// holds the two-way calls awaiting responses on the stream. An inbound channel
// has one session. An outbound channel starts a new session for each stream
// that the channel opens.
type session struct {
	*endpoint
	stream BidiStream
	done   <-chan struct{} // closed when the session ends
	cancel context.CancelFunc

	// serverRequests reports whether the peer's requests carry
	// server-initiated IDs, as they do on a stream this side dialed.
	serverRequests bool
	// outbound is set for a stream that this side dialed.
	outbound bool

	pending pendingCalls

	drain      chan struct{} // closed when the session starts draining
	draining   atomic.Bool
	flush      chan struct{} // closed to stop the send loop once the queue is empty
	peerClosed atomic.Bool   // the peer closed its side of the stream
	accepted   atomic.Bool   // the server accepted the stream

	// verdict is closed when the server accepts the stream or receiving
	// ends. refusal is set before that if the server refused the stream.
	verdict chan struct{}
	refusal error
	// handoff decides which goroutine disposes of the pending calls when a
	// stream ends before the server accepted it.
	handoff atomic.Int32
	// onAccept, if non-nil, is called when the server accepts the stream.
	onAccept func()

	// suspect is set on a session opened after a refusal, before the server
	// accepted any stream.
	suspect bool
}

// Values of [session.handoff].
const (
	streamFresh      int32 = iota // not accepted yet, and neither a send nor receiving failed
	streamSendFailed              // a send failed first; receiving disposes of the pending calls
	streamAccepted                // the server accepted the stream
	streamClosed                  // receiving ended; receiving disposes of the pending calls
)

// newSession returns a session of e over stream that ends when ctx ends or cancel
// is called.
func newSession(ctx context.Context, cancel context.CancelFunc, e *endpoint, stream BidiStream, serverRequests, outbound bool) *session {
	return &session{
		endpoint:       e,
		stream:         stream,
		done:           ctx.Done(),
		cancel:         cancel,
		serverRequests: serverRequests,
		outbound:       outbound,
		drain:          make(chan struct{}),
		flush:          make(chan struct{}),
		verdict:        make(chan struct{}),
	}
}

// sendLoop sends req, if non-nil, and then requests from the send queue,
// until the session ends or starts draining, or until the queue is empty after
// a flush. It returns the request it took from the queue but did not send, or
// nil.
//
// The send loop is the stream's only sender, and nothing is sent on the stream
// after it returns. On a stream that this side dialed, it therefore closes this
// side of the stream when it returns, which tells the server that no more
// requests follow.
func (s *session) sendLoop(req *NodeRequest) *NodeRequest {
	if cs, ok := s.stream.(interface{ CloseSend() error }); ok {
		defer func() { _ = cs.CloseSend() }()
	}
	for {
		if req == nil {
			select {
			case <-s.done:
				return nil
			case <-s.drain:
				return nil
			case r := <-s.queue.ch:
				req = &r
			case <-s.flush:
				select {
				case r := <-s.queue.ch:
					req = &r
				default:
					return nil
				}
			}
		}
		if s.ended() || s.draining.Load() {
			return req
		}
		if err := req.Ctx.Err(); err != nil {
			req.sendErrorResponse(s.id, err)
			req = nil
			continue
		}
		if req.wantServerResponse() && !s.pending.add(req.Msg.GetMessageSeqNo(), *req) {
			if !s.peerClosed.Load() {
				return req // the session ended concurrently
			}
			// The peer closed its side of the stream and cannot reply.
			req.sendErrorResponse(s.id, ErrStreamDown)
			req = nil
			continue
		}
		if !s.send(*req) {
			return nil
		}
		req = nil
	}
}

// send sends req on the stream and reports whether the stream is still usable.
// A two-way request must already be pending; a one-way request is confirmed
// once it is sent.
func (s *session) send(req NodeRequest) bool {
	sendStart := time.Now()
	s.sendStart.Store(sendStart.UnixNano())
	err := s.stream.Send(req.Msg)
	s.sendStart.Store(0)
	if err != nil {
		receiveDecides := s.sendFailed(err)
		if !req.wantServerResponse() {
			if receiveDecides {
				// The stream is canceled, so receiving ends promptly and
				// tells whether the server refused the stream.
				<-s.verdict
				err = cmp.Or(s.refusal, err)
			}
			req.sendErrorResponse(s.id, cmp.Or(req.Ctx.Err(), err))
		}
		return false
	}
	if timing := req.timing; timing != nil {
		timing.sample.SendQueue = sendStart.Sub(timing.ready)
		timing.observe(timing.sample)
	}
	if s.healthy() {
		s.recordHealth(nil)
	}
	if req.wantSendConfirmation() {
		req.deliver(response{NodeID: s.id})
	}
	return true
}

// healthy returns true if a completed send shows that the stream works. A
// send completes locally, even on a stream that the server will refuse. So for
// a suspect session, which follows a refused stream, a send shows that the
// stream works only after the server has accepted the stream.
func (s *session) healthy() bool {
	return !s.suspect || s.accepted.Load()
}

// sendFailed ends the session after a send failed with err. If the session
// is outbound and receiving has ended or err is io.EOF, the receive loop
// disposes of pending calls, and sendFailed returns true. Otherwise, pending
// calls fail as in [session.failPending], and sendFailed returns false.
func (s *session) sendFailed(err error) bool {
	if s.outbound {
		for {
			state := s.handoff.Load()
			if state == streamClosed {
				s.cancel()
				return true
			}
			if !errors.Is(err, io.EOF) {
				break
			}
			if state == streamAccepted {
				// Send returns io.EOF once the stream has ended, so receiving
				// ends promptly with the stream's status.
				return true
			}
			if s.handoff.CompareAndSwap(streamFresh, streamSendFailed) {
				s.cancel()
				return true
			}
		}
	}
	s.fail(err)
	return false
}

// receive routes the frames received on the stream until receiving fails, then
// ends the session and returns the receive error.
func (s *session) receive() error {
	err := s.receiveFrames()
	s.receiveFailed(err)
	return err
}

// receiveFrames routes the frames received on the stream until receiving
// fails, and returns the receive error.
func (s *session) receiveFrames() error {
	for {
		msg, err := s.stream.Recv()
		receivedAt := time.Now()
		if err != nil {
			return err
		}
		s.recordHealth(nil)
		if !s.accepted.Load() {
			s.accept()
		}
		s.handle(msg, receivedAt)
	}
}

// accept records that the server accepted the stream: its acceptance header or
// its first frame arrived. Only the receiving goroutine calls it, once.
func (s *session) accept() {
	s.accepted.Store(true)
	s.handoff.Store(streamAccepted)
	close(s.verdict)
	if s.onAccept != nil {
		s.onAccept()
	}
}

// receiveFailed ends the session after a receive failed with err, and fails
// its pending calls as in [session.failPending]. It records err as the
// channel's health, except when the session is draining and the server ended
// the stream after it handled every request sent on it.
func (s *session) receiveFailed(err error) {
	prev := s.handoff.Swap(streamClosed)
	if prev != streamAccepted {
		if s.outbound && isRefusal(err) {
			s.refusal = err
		}
		close(s.verdict)
	}
	if s.refusal != nil || prev == streamSendFailed {
		// A refusal, or the status of a stream whose failed send ended the
		// session, is recorded even though the session has ended.
		s.recordHealth(err)
		s.end(err)
		return
	}
	if s.draining.Load() && errors.Is(err, io.EOF) {
		// The server ended the stream after it handled every request sent
		// on the stream. A pending call lost its reply.
		s.end(err)
		return
	}
	s.fail(err)
}

// handle routes one received frame. A frame in the peer's ID space is a new
// request, queued for the handler; it is dropped if there is no handler. A
// frame in this side's ID space is a response to a pending call. If no call is
// pending for it, the frame is dropped. An error frame with no pending call, or
// for a call whose context has ended, is counted and logged as an unmatched
// error. The receivedAt time is the time at which the receive loop got msg
// from the stream; the handler of a request reads it as its receive time.
func (s *session) handle(msg *Message, receivedAt time.Time) {
	msgID := msg.GetMessageSeqNo()
	if isServerSequenceNumber(msgID) == s.serverRequests {
		if s.handler != nil {
			ctx := msg.appendToIncomingContext(s.ctx)
			s.requests.push(s.ctx, func(release func()) {
				if h, ok := s.handler.(TimedHandler); ok {
					start, method := time.Now(), msg.GetMethod()
					h.HandleRequest(ctx, s.id, msg, receivedAt, release, func(reply *Message) {
						s.queueReply(reply, h.replyTiming(s.id, method, receivedAt, start))
					})
					return
				}
				s.handler.HandleRequest(ctx, s.id, msg, receivedAt, release, s.reply)
			})
		}
		return
	}
	req, ok := s.pending.take(msgID)
	if !ok {
		if err := msg.errorStatus(); err != nil {
			s.unmatchedErrors.record(s.id, msg, err)
		}
		return
	}
	resp := response{NodeID: s.id, Value: msg, Err: msg.errorStatus(), Latency: time.Since(req.sendTime)}
	switch {
	case resp.Err == nil:
		s.latency.observe(req.Msg.GetMethod(), resp.Latency)
	case req.Ctx.Err() != nil:
		// The caller is done, so it does not observe the error.
		s.unmatchedErrors.record(s.id, msg, resp.Err)
	}
	req.deliver(resp)
}

// fail ends the session. It records err as the channel's health unless the
// session has already ended. Pending calls fail as in [session.failPending].
func (s *session) fail(err error) {
	if !s.ended() {
		s.recordHealth(err)
	}
	s.end(err)
}

// end ends the session after err, which may be nil, and fails its pending
// calls as in [session.failPending]. It is idempotent.
func (s *session) end(err error) {
	s.cancel()
	for _, req := range s.pending.drain() {
		s.failPending(req.NodeRequest, err)
	}
}

// ended reports whether the session has ended.
func (s *session) ended() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// refused returns the refusal that ended the stream, or nil if the stream was
// not refused or receiving has not yet decided.
func (s *session) refused() error {
	select {
	case <-s.verdict:
		return s.refusal
	default:
		return nil
	}
}

// outcome returns true if the server accepted the stream, and the refusal if
// the server refused the stream. A refused stream was never accepted. If the
// session has ended, outcome first waits until receiving has decided.
func (s *session) outcome() (accepted bool, refusal error) {
	if s.ended() {
		// The session canceled the stream, so receiving ends promptly. It may
		// still deliver a buffered header or frame, which accepts the stream.
		<-s.verdict
		refusal = s.refusal
	}
	return s.accepted.Load(), refusal
}

// failPending fails a call that was pending when the session ended after err.
// If the server refused the stream, the call fails with the refusal. On an
// outbound session, the call fails with err if err is due to resource
// exhaustion, and with [ErrNodeClosed] if the channel is closed. Otherwise,
// the call fails with [ErrStreamDown]. The server may have handled it, so
// each call is sent at most once.
func (s *session) failPending(req NodeRequest, err error) {
	switch refusal := s.refused(); {
	case refusal != nil:
		req.sendErrorResponse(s.id, refusal)
	case s.outbound && isResourceExhausted(err):
		req.sendErrorResponse(s.id, err)
	case s.outbound && s.ctx.Err() != nil:
		req.sendErrorResponse(s.id, ErrNodeClosed)
	default:
		req.sendErrorResponse(s.id, ErrStreamDown)
	}
}

// startDrain stops the session from taking requests from the send queue. The
// send loop then returns and closes this side of the stream. The session ends
// when the server ends the stream.
func (s *session) startDrain() {
	if s.draining.CompareAndSwap(false, true) {
		close(s.drain)
	}
}
