package stream

import "time"

// RequestTiming is exported and documented as gorums.RequestTiming.
type RequestTiming struct {
	Method       string
	SenderID     ID
	RequestStart time.Time // stream read or local request submission
	RecvQueue    time.Duration
	Work         time.Duration
	SendQueue    time.Duration
}

// TimedHandler pairs a server's handler with its observer on every transport.
type TimedHandler struct {
	RequestHandler
	Observe func(RequestTiming)
}

// replyTiming travels with one queued reply until its successful send.
type replyTiming struct {
	sample  RequestTiming
	ready   time.Time
	observe func(RequestTiming)
}

func (h TimedHandler) replyTiming(id ID, method string, read, dispatch time.Time) *replyTiming {
	ready := time.Now()
	return &replyTiming{
		sample: RequestTiming{
			Method: method, SenderID: id, RequestStart: read,
			RecvQueue: dispatch.Sub(read), Work: ready.Sub(dispatch),
		},
		ready:   ready,
		observe: h.Observe,
	}
}
