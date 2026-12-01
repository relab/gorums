package benchkit

import (
	"context"
	"strings"
	"time"

	"github.com/relab/gorums"
)

// RequestTiming returns an observer for [gorums.WithRequestTiming]. It records
// workload replies in server_recv_queue, server_work and server_send_queue. The request
// must start and its reply must complete within the current Stats window.
// Control RPCs are excluded. Each duration uses the serving node's clock.
func (s *Stats) RequestTiming() func(gorums.RequestTiming) {
	recv := s.Series("server_recv_queue")
	work := s.Series("server_work")
	send := s.Series("server_send_queue")
	return func(t gorums.RequestTiming) {
		if strings.HasPrefix(t.Method, "benchkit.Control.") {
			return
		}
		s.mut.Lock()
		defer s.mut.Unlock()
		if s.startTime.IsZero() || !s.endTime.IsZero() || t.RequestStart.Before(s.startTime) {
			return
		}
		recv.Add(t.RecvQueue)
		work.Add(t.Work)
		send.Add(t.SendQueue)
	}
}

// WithRequestTiming includes the workload replies observed by the supplied
// peers during b.Run in its result. Each peer constructed with the
// RequestTiming option contributes its own samples.
func (b Bench) WithRequestTiming(peers ...*Peer) Bench {
	var stats []*Stats
	for _, p := range peers {
		if p.timing != nil {
			stats = append(stats, p.timing)
		}
	}
	if len(stats) == 0 {
		return b
	}
	run := b.Run
	b.Run = func(ctx context.Context, opts Options) (*Result, error) {
		for _, s := range stats {
			s.Reset(opts.StatsMode)
			s.Start()
		}
		r, err := run(ctx, opts)
		for _, s := range stats {
			s.End()
		}
		if err != nil {
			return nil, err
		}
		var timings metricMerger
		for _, s := range stats {
			if err := timings.merge(s.lockedMetrics()); err != nil {
				return nil, err
			}
		}
		if err := r.addTimingMetrics(timings.sorted()); err != nil {
			return nil, err
		}
		return r, nil
	}
	return b
}

func (r *Result) addTimingMetrics(metrics []*Metric) error {
	set := newMetricSet(r.GetMetrics())
	if err := set.union(metrics); err != nil {
		return err
	}
	r.SetMetrics(set.sorted())
	return nil
}

// barrierTiming snapshots the peer's series before the barrier releases its
// callers. At the final barrier, the peer can also close the window locally
// after its exit grace. Each barrier advances the window once.
func (s *Stats) barrierTiming(mode StatsMode, snapshots [][]*Metric) func(uint32) {
	next := uint32(0)
	return func(barrier uint32) {
		s.mut.Lock()
		defer s.mut.Unlock()
		if barrier != next || int(barrier) > len(snapshots) {
			return
		}
		next++
		if barrier > 0 {
			snapshots[barrier-1] = s.metrics()
		}
		s.resetLocked(mode)
		if int(barrier) < len(snapshots) {
			s.startTime = time.Now()
		}
	}
}
