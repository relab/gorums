package benchkit

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// TestMeasurementAbandonStopsTicker verifies that Abandon stops the ticker's
// background goroutine instead of leaking it. Regression test for the
// pattern where MeasureLatency, ServerMeasured, and the symmetric multicast
// runner all returned early on a workload failure without stopping the
// ticker that StartMeasurement had already started; Abandon (or the
// unexported stop, for callers within benchkit) closes the ticker's done
// channel and waits for its goroutine to exit before returning.
func TestMeasurementAbandonStopsTicker(t *testing.T) {
	m := StartMeasurement(Options{Interval: time.Millisecond})
	m.Abandon()

	select {
	case _, open := <-m.ticker.done:
		if open {
			t.Error("ticker.done received a value instead of being closed")
		}
	default:
		t.Error("ticker.done is not closed; Abandon did not stop the ticker goroutine")
	}
}

// TestMeasurementAttachMetrics verifies that Attach adds the metrics of the
// client Stats to the attached result, and that it returns an error for a name
// on both sides and for a server-measured series on the client Stats, which
// has no clock offsets.
func TestMeasurementAttachMetrics(t *testing.T) {
	serverResult := func() *Result {
		return Result_builder{Metrics: []*Metric{seriesMetric("deliver", MeasurementMode_SERVER_MEASURED, 5)}}.Build()
	}
	t.Run("Union", func(t *testing.T) {
		m := StartMeasurement(Options{})
		m.Stats.Series("encode").Add(time.Microsecond)
		m.Stats.Counter("uploaded", "B").Add(10)
		r := serverResult()
		if err := m.Attach(r); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		if got, want := metricNames(r), []string{"deliver", "encode", "uploaded"}; !slices.Equal(got, want) {
			t.Errorf("metric names = %v, want %v", got, want)
		}
	})
	t.Run("SameName", func(t *testing.T) {
		m := StartMeasurement(Options{})
		m.Stats.Series("deliver").Add(time.Microsecond)
		if err := m.Attach(serverResult()); err == nil || !strings.Contains(err.Error(), `"deliver"`) {
			t.Errorf("Attach = %v, want an error naming \"deliver\"", err)
		}
	})
	t.Run("ClientServerMeasured", func(t *testing.T) {
		m := StartMeasurement(Options{})
		m.Stats.Series("echo").AddBySender(1, time.Microsecond)
		if err := m.Attach(serverResult()); err == nil || !strings.Contains(err.Error(), `"echo"`) {
			t.Errorf("Attach = %v, want an error naming \"echo\"", err)
		}
	})
}

// TestMeasurementFinishRejectsServerMeasuredMetric verifies that Finish
// returns an error for a server-measured series on the client Stats, which no
// clock offset corrects, and returns the result for a client-measured series.
func TestMeasurementFinishRejectsServerMeasuredMetric(t *testing.T) {
	m := StartMeasurement(Options{})
	m.Stats.Series("echo").AddBySender(1, time.Microsecond)
	if _, err := m.Finish(); err == nil || !strings.Contains(err.Error(), `"echo"`) {
		t.Errorf("Finish = %v, want an error naming \"echo\"", err)
	}

	m = StartMeasurement(Options{})
	m.Stats.Series("echo").Add(time.Microsecond)
	r, err := m.Finish()
	if err != nil {
		t.Fatalf("Finish = %v, want nil for a client-measured series", err)
	}
	if got, want := metricNames(r), []string{"echo"}; !slices.Equal(got, want) {
		t.Errorf("metric names = %v, want %v", got, want)
	}
}

// TestMeasurementInterval verifies that Finish and Attach record the ticker
// interval in the result, so that Summarize leaves the final stub interval out
// of the CV of a result that has not passed through the harness. Each run has
// two full intervals with one op each and a final op 1 ms later.
func TestMeasurementInterval(t *testing.T) {
	tests := []struct {
		name   string
		record func(m *Measurement)
		result func(m *Measurement) (*Result, error)
	}{
		{
			name:   "Finish",
			record: func(m *Measurement) { m.Stats.AddLatency(time.Millisecond) },
			result: func(m *Measurement) (*Result, error) { return m.Finish() },
		},
		{
			name:   "Attach",
			record: func(m *Measurement) { m.Stats.AddOp() },
			result: func(m *Measurement) (*Result, error) {
				r := Result_builder{}.Build()
				return r, m.Attach(r)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := StartMeasurement(Options{Interval: time.Second})
				// Record in the middle of each interval, away from the ticks.
				time.Sleep(time.Second / 2)
				tt.record(m)
				time.Sleep(time.Second)
				tt.record(m)
				time.Sleep(time.Second/2 + time.Millisecond)
				tt.record(m)
				r, err := tt.result(m)
				if err != nil {
					t.Fatalf("result: %v", err)
				}
				if got, want := r.GetConfig().GetInterval(), time.Second.Nanoseconds(); got != want {
					t.Errorf("Interval = %d, want %d", got, want)
				}
				s := Summarize(r, 0)
				if !s.CVValid || s.CV != 0 {
					t.Errorf("CV = %v (valid %v), want 0 (valid)", s.CV, s.CVValid)
				}
			})
		})
	}
}
