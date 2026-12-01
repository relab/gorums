package stream

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

type timedTestStream struct {
	scriptedStream
}

func (s *timedTestStream) Send(msg *Message) error {
	if msg.GetMethod() == "first" {
		time.Sleep(13 * time.Millisecond)
	} else {
		time.Sleep(5 * time.Millisecond)
	}
	return s.sendErr
}

func TestSessionRequestTiming(t *testing.T) {
	for _, releaseEarly := range []bool{false, true} {
		for _, dialed := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				var samples []RequestTiming
				handler := requestHandlerFunc(func(_ context.Context, msg *Message, release func(), send func(*Message)) {
					if msg.GetMethod() == "first" {
						send(msg)
						if releaseEarly {
							release()
						}
						time.Sleep(3 * time.Millisecond)
						return
					}
					time.Sleep(4 * time.Millisecond)
					send(msg)
					send(msg)
				})
				s := newTestSession(t, 4, TimedHandler{handler, func(v RequestTiming) { samples = append(samples, v) }}, dialed, dialed)
				s.stream = &timedTestStream{}
				go s.sendLoop(nil)
				var seq uint64
				if dialed {
					seq = ServerSequenceNumber(0)
				}
				start := time.Now()
				for i, method := range []string{"first", "second"} {
					s.handle(Message_builder{MessageSeqNo: seq + uint64(i), Method: method}.Build(), start)
				}
				time.Sleep(30 * time.Millisecond)
				s.cancel()
				synctest.Wait()
				if len(samples) != 3 {
					t.Fatalf("got %d replies, want 3", len(samples))
				}
				recv := 3 * time.Millisecond
				if releaseEarly {
					recv = 0
				}
				for i, sample := range samples[1:] {
					sendStart := time.Duration(13+i*5) * time.Millisecond
					want := RequestTiming{
						Method: "second", SenderID: 1, RequestStart: start, RecvQueue: recv,
						Work: 4 * time.Millisecond, SendQueue: sendStart - recv - 4*time.Millisecond,
					}
					if sample != want {
						t.Errorf("early release %v, dialed %v, reply %d: got %+v, want %+v", releaseEarly, dialed, i, sample, want)
					}
				}
			})
		}
	}
}

func TestSessionRequestTimingDiscard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := requestHandlerFunc(func(_ context.Context, msg *Message, _ func(), send func(*Message)) {
			send(msg)
			send(msg)
		})
		s := newTestSession(t, 1, TimedHandler{handler, func(v RequestTiming) { t.Errorf("unexpected sample %+v", v) }}, false, false)
		s.stream = &timedTestStream{scriptedStream{sendErr: errors.New("send failed")}}
		s.handle(&Message{}, time.Now())
		synctest.Wait()
		if got := s.DroppedReplies(); got != 1 {
			t.Fatalf("dropped %d, want 1", got)
		}
		if s.send(<-s.queue.ch) {
			t.Error("send succeeded")
		}
	})
}
