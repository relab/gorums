package benchkit

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/relab/gorums"
)

func TestRequestTimingWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := new(Stats)
		record := s.RequestTiming()
		sample := gorums.RequestTiming{Method: "service.Call", RecvQueue: 10, Work: 20, SendQueue: 30}
		for _, mode := range []StatsMode{StatsMode_EXACT, StatsMode_HDR} {
			s.Reset(mode)
			record(sample)
			time.Sleep(time.Millisecond)
			s.Start()
			record(sample) // reply to a request from the previous window
			sample.RequestStart = time.Now()
			record(sample)
			control := sample
			control.Method = "benchkit.Control.ClockSync"
			record(control)
			s.End()
			record(sample)
			metrics := s.GetResultCorrected(map[uint32]int64{0: 1000000}).GetMetrics()
			if len(metrics) != 3 {
				t.Fatalf("got %d metrics", len(metrics))
			}
			for i, m := range metrics {
				want := []int64{10, 30, 20}[i]
				if mode == StatsMode_EXACT {
					if x := m.GetDistribution().GetSamples(); len(x) != 1 || x[0] != want {
						t.Errorf("%s = %v, want [%d]", m.GetName(), x, want)
					}
				} else if totalCount(m.GetDistribution().GetHistogram()) != 1 {
					t.Errorf("%s: missing histogram", m.GetName())
				}
			}
		}
	})
}
