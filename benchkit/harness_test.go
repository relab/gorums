package benchkit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relab/gorums"
	"github.com/relab/gorums/gorumstest"
)

// TestRunPhase exercises the generalized RunPhase skeleton: error propagation,
// the no-op boundary conditions (zero workers, past deadline), and the
// multi-doOp fan-out where each doOp gets its own pool of workers.
func TestRunPhase(t *testing.T) {
	errBoom := errors.New("boom")

	tests := []struct {
		name    string
		numG    int
		numOps  int  // number of doOps to fan out across
		past    bool // endTime already elapsed before the phase starts
		failing bool // doOps return errBoom on first call
		wantErr error
		// wantInvoked is true when at least one doOp must have run.
		wantInvoked bool
	}{
		{name: "PastDeadlineRunsNothing", numG: 4, numOps: 1, past: true, wantErr: nil, wantInvoked: false},
		{name: "ZeroWorkersRunsNothing", numG: 0, numOps: 3, wantErr: nil, wantInvoked: false},
		{name: "SingleDoOpRuns", numG: 1, numOps: 1, wantErr: nil, wantInvoked: true},
		{name: "FanOutRunsEveryDoOp", numG: 2, numOps: 3, wantErr: nil, wantInvoked: true},
		{name: "ErrorPropagates", numG: 1, numOps: 1, failing: true, wantErr: errBoom, wantInvoked: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// invoked is a bit vector: bit i is set once doOp i has run.
			// allBits is the value with every doOp's bit set.
			var invoked atomic.Int32
			allBits := int32(1)<<tt.numOps - 1
			doOps := make([]func() error, tt.numOps)

			// The workers run unpaced in a tight loop; under GOMAXPROCS=1 they
			// are not guaranteed to all be scheduled within a short window, so
			// cancel the phase once every doOp has run at least once (bounded
			// by the generous ceiling below). cancel is idempotent, so calling
			// it from every doOp once all bits are set is harmless.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			for i := range doOps {
				bit := int32(1) << i
				doOps[i] = func() error {
					if invoked.Or(bit)|bit == allBits {
						cancel()
					}
					if tt.failing {
						return errBoom
					}
					return nil
				}
			}

			start := time.Now()
			// A generous ceiling; cancel above ends passing cases promptly, so
			// this only bounds how long a genuinely stuck doOp is waited for.
			endTime := start.Add(2 * time.Second)
			if tt.past {
				endTime = start.Add(-time.Millisecond)
			}
			err := RunPhase(ctx, tt.numG, 0, start, endTime, doOps...)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("RunPhase err = %v, want %v", err, tt.wantErr)
			}

			got := invoked.Load()
			if anyRan := got != 0; anyRan != tt.wantInvoked {
				t.Errorf("any doOp invoked = %v, want %v", anyRan, tt.wantInvoked)
			}
			// On the non-failing path every doOp must have run, since ctx is
			// only cancelled once all have.
			if tt.wantInvoked && !tt.failing && got != allBits {
				t.Errorf("not every doOp was invoked: bits=%03b want=%03b", got, allBits)
			}
		})
	}
}

// TestRunPhaseStopsOnContextCancel verifies that cancellation promptly stops
// closed-loop workers.
func TestRunPhaseStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var ops atomic.Int64
	start := time.Now()
	endTime := start.Add(2 * time.Second)
	err := RunPhase(ctx, 4, 0, start, endTime, func() error {
		if ops.Add(1) == 1 {
			cancel()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunPhase err = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("RunPhase returned after %v; want prompt stop on cancel, not spin to endTime", elapsed)
	}
	if n := ops.Load(); n > 1000 {
		t.Errorf("ops after cancel = %d, want a handful (workers must stop, not spin)", n)
	}
}

// TestRunPhaseRunOverStopsWorker verifies that a doOp returning ErrRunOver
// stops its worker cleanly: the phase ends promptly without treating the
// sentinel as a fault, so RunPhase returns nil.
func TestRunPhaseRunOverStopsWorker(t *testing.T) {
	var ops atomic.Int64
	start := time.Now()
	err := RunPhase(context.Background(), 2, 0, start, start.Add(2*time.Second), func() error {
		ops.Add(1)
		return ErrRunOver
	})
	if err != nil {
		t.Fatalf("RunPhase err = %v, want nil (ErrRunOver is a clean stop, not a fault)", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("RunPhase returned after %v; want prompt stop on ErrRunOver", elapsed)
	}
	// Each of the 2 workers stops on its first ErrRunOver.
	if n := ops.Load(); n != 2 {
		t.Errorf("ops = %d, want 2 (one per worker before stopping)", n)
	}
}

// setupOp returns a [SetupFunc] whose every worker runs op.
func setupOp(op func() error) SetupFunc {
	return func(context.Context, Config, Options, *Stats) func() error { return op }
}

// TestMeasureLatencyNamedSeries verifies that the operations of every
// configuration record into the Stats of one window, so a named series that
// they share holds the samples of all of them in the Result.
func TestMeasureLatencyNamedSeries(t *testing.T) {
	var recorded atomic.Int64
	setup := func(_ context.Context, _ Config, _ Options, stats *Stats) func() error {
		admit := stats.Series("admit_first")
		return func() error {
			admit.Add(time.Microsecond)
			recorded.Add(1)
			return nil
		}
	}
	unreachable := gorumstest.UnreachableConfig(t)
	configs := slices.Values([]Config{unreachable, unreachable})
	opts := Options{Workers: 1, Duration: 20 * time.Millisecond}
	result, err := MeasureLatency(t.Context(), opts, configs, setup)
	if err != nil {
		t.Fatalf("MeasureLatency: %v", err)
	}
	metric := metricByName(result, "admit_first")
	if metric == nil {
		t.Fatalf("Result metrics = %v, want admit_first", result.GetMetrics())
	}
	if got, want := len(metric.GetDistribution().GetSamples()), int(recorded.Load()); got != want || got == 0 {
		t.Errorf("admit_first samples = %d, want %d > 0", got, want)
	}
	if got := metric.GetMeasurementMode(); got != MeasurementMode_CLIENT_MEASURED {
		t.Errorf("admit_first mode = %v, want %v", got, MeasurementMode_CLIENT_MEASURED)
	}
}

// TestClientMeasuredNamedMetrics verifies that the operation of a
// client-measured run records a named series and a counter into the Stats of
// the window, and that both appear in the Result next to the primary latency.
func TestClientMeasuredNamedMetrics(t *testing.T) {
	setup := func(_ context.Context, _ Config, _ Options, stats *Stats) func() error {
		admit := stats.Series("admit_quorum")
		bytes := stats.Counter("uploaded", "B")
		return func() error {
			admit.Add(time.Microsecond)
			bytes.Add(10)
			return nil
		}
	}
	run := ClientMeasured(gorumstest.UnreachableConfig(t), setup)
	result, err := run(t.Context(), Options{Workers: 1, Duration: 20 * time.Millisecond})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	ops := result.GetTotalOps()
	if ops == 0 {
		t.Fatal("TotalOps = 0, want > 0")
	}
	if got := len(metricByName(result, "admit_quorum").GetDistribution().GetSamples()); uint64(got) != ops {
		t.Errorf("admit_quorum samples = %d, want TotalOps = %d", got, ops)
	}
	if got := metricByName(result, "uploaded").GetCounter().GetSum(); got != 10*ops {
		t.Errorf("uploaded = %d, want %d", got, 10*ops)
	}
}

// TestMeasureLatencyRunOverNotRecorded verifies that ErrRunOver stops its
// worker without changing the success or failure counts.
func TestMeasureLatencyRunOverNotRecorded(t *testing.T) {
	opts := Options{Workers: 2, Duration: 2 * time.Second}
	var calls atomic.Int64
	setup := setupOp(func() error {
		if calls.Add(1) > 3 {
			return ErrRunOver
		}
		return nil
	})
	start := time.Now()
	configs := slices.Values([]Config{gorumstest.UnreachableConfig(t)})
	result, err := MeasureLatency(context.Background(), opts, configs, setup)
	if err != nil {
		t.Fatalf("MeasureLatency err = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("MeasureLatency returned after %v; want prompt stop on ErrRunOver", elapsed)
	}
	if got := result.GetTotalOps(); got != 3 {
		t.Errorf("TotalOps = %d, want 3 (only pre-run-over ops recorded)", got)
	}
	if got := result.GetFailedOps(); got != 0 {
		t.Errorf("FailedOps = %d, want 0 (run over is not a failure)", got)
	}
}

// TestRunOffsetCorrected verifies the estimate→measure→estimate→aggregate
// sequencing and that an error at any stage short-circuits the remaining
// stages, leaving later stages uncalled.
func TestRunOffsetCorrected(t *testing.T) {
	errEst := errors.New("estimate failed")
	errMeasure := errors.New("measure failed")
	errReplies := errors.New("buildReplies failed")

	// validReplies yields a single non-empty reply so AggregateServerResults
	// succeeds on the happy path.
	validReplies := func() map[uint32]*Result {
		return map[uint32]*Result{1: Result_builder{TotalOps: 4, Latencies: []int64{1, 2, 3, 4}}.Build()}
	}

	tests := []struct {
		name string
		// failAtEstimate: 0 never, 1 first call, 2 second call.
		failAtEstimate int
		failMeasure    bool
		failReplies    bool
		emptyReplies   bool // buildReplies returns an empty map → aggregate ErrIncomplete
		wantErr        error
		wantEstimate   int // expected estimate() call count
		wantMeasure    int // expected measure() call count
		wantReplies    int // expected buildReplies() call count
		wantTotalOps   uint64
	}{
		{name: "HappyPath", wantErr: nil, wantEstimate: 2, wantMeasure: 1, wantReplies: 1, wantTotalOps: 4},
		{name: "EstimateBeforeErrors", failAtEstimate: 1, wantErr: errEst, wantEstimate: 1, wantMeasure: 0, wantReplies: 0},
		{name: "MeasureErrors", failMeasure: true, wantErr: errMeasure, wantEstimate: 1, wantMeasure: 1, wantReplies: 0},
		{name: "EstimateAfterErrors", failAtEstimate: 2, wantErr: errEst, wantEstimate: 2, wantMeasure: 1, wantReplies: 0},
		{name: "BuildRepliesErrors", failReplies: true, wantErr: errReplies, wantEstimate: 2, wantMeasure: 1, wantReplies: 1},
		{name: "EmptyRepliesIncomplete", emptyReplies: true, wantErr: gorums.ErrIncomplete, wantEstimate: 2, wantMeasure: 1, wantReplies: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var estimateCalls, measureCalls, repliesCalls int
			estimate := func() (int, error) {
				estimateCalls++
				if tt.failAtEstimate == estimateCalls {
					return 0, errEst
				}
				return estimateCalls, nil
			}
			measure := func() error {
				measureCalls++
				if tt.failMeasure {
					return errMeasure
				}
				return nil
			}
			buildReplies := func(before, after int) (map[uint32]*Result, error) {
				repliesCalls++
				if tt.failReplies {
					return nil, errReplies
				}
				if tt.emptyReplies {
					return nil, nil
				}
				return validReplies(), nil
			}

			r, err := RunOffsetCorrected(estimate, measure, buildReplies)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("RunOffsetCorrected err = %v, want %v", err, tt.wantErr)
			}
			if estimateCalls != tt.wantEstimate {
				t.Errorf("estimate calls = %d, want %d", estimateCalls, tt.wantEstimate)
			}
			if measureCalls != tt.wantMeasure {
				t.Errorf("measure calls = %d, want %d", measureCalls, tt.wantMeasure)
			}
			if repliesCalls != tt.wantReplies {
				t.Errorf("buildReplies calls = %d, want %d", repliesCalls, tt.wantReplies)
			}
			if tt.wantErr == nil && r.GetTotalOps() != tt.wantTotalOps {
				t.Errorf("TotalOps = %d, want %d", r.GetTotalOps(), tt.wantTotalOps)
			}
		})
	}
}

// TestRunMeasureSinglePhase verifies that runMeasure runs a single phase when
// rate ramp options are zero.
func TestRunMeasureSinglePhase(t *testing.T) {
	var ops atomic.Int64
	s := NewStats(StatsMode_EXACT)
	tk := NewTicker(0, s)
	tk.Start(0)
	opts := Options{Workers: 2, Rate: 0, Duration: 100 * time.Millisecond}
	if err := runMeasure(context.Background(), tk, opts, func() error {
		ops.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("runMeasure: %v", err)
	}
	tk.Stop()
	if ops.Load() == 0 {
		t.Error("runMeasure: no ops executed in single-phase mode")
	}
}

// TestOptionsStartRate verifies the offered rate of the first measurement
// phase: opts.Rate normally, but RateStep when ramping is enabled and Rate is
// unset, so a ramped run climbs from the first step instead of starting
// unlimited and dropping.
func TestOptionsStartRate(t *testing.T) {
	ramp := Options{RateStep: 50, RateStepMax: 200}
	rampWithRate := ramp
	rampWithRate.Rate = 100

	tests := []struct {
		name string
		opts Options
		want int
	}{
		{"NoRampUnlimitedStaysUnlimited", Options{}, 0},
		{"NoRampUsesRate", Options{Rate: 7}, 7},
		{"RampWithRateKeepsRate", rampWithRate, 100},
		{"RampUnlimitedStartsAtRateStep", ramp, 50},
		{"PartialRampStaysUnlimited", Options{RateStep: 50}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.opts.startRate(); got != tt.want {
				t.Errorf("startRate() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestRunMeasureRampUnlimitedStartsAtRateStep verifies that a ramp configured
// with Rate=0 starts at RateStep and climbs to RateStepMax: the START marker
// carries RateStep and the RATE_STEP markers carry increasing rates above it.
func TestRunMeasureRampUnlimitedStartsAtRateStep(t *testing.T) {
	opts := Options{
		Workers:     1,
		Rate:        0, // unlimited; ramp must override the start rate
		Duration:    300 * time.Millisecond,
		Interval:    time.Hour, // capture phase markers without background ticks
		RateStep:    50,
		RateStepMax: 200,
	}
	m := StartMeasurement(opts)
	if err := runMeasure(context.Background(), m.ticker, opts, func() error { return nil }); err != nil {
		t.Fatalf("runMeasure: %v", err)
	}
	m.ticker.Stop()

	events := m.ticker.Events()
	if ph := events[0].GetPhase(); ph == nil || ph.GetPhase() != PhaseMarker_START || ph.GetRate() != 50 {
		t.Errorf("events[0] = %v, want START with rate 50", events[0])
	}
	var rates []int64
	for _, ev := range events {
		if ph := ev.GetPhase(); ph != nil && ph.GetPhase() == PhaseMarker_RATE_STEP {
			rates = append(rates, ph.GetRate())
		}
	}
	// 4 levels (50, 100, 150, 200) over 300ms → 3 transitions.
	if len(rates) != 3 || rates[0] != 100 || rates[1] != 150 || rates[2] != 200 {
		t.Errorf("RATE_STEP rates = %v, want [100 150 200]", rates)
	}
}

// TestOptionsOfferedOps verifies the number of sends the offered-load schedule
// asks of one send target: rate × duration, summed per level when ramping, and
// 0 for an unlimited (closed-loop) run.
func TestOptionsOfferedOps(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		want float64
	}{
		{"Unlimited", Options{Duration: time.Second}, 0},
		{"Paced", Options{Rate: 100, Duration: 2 * time.Second}, 200},
		// Levels 100, 200, 300 × 1s each.
		{"Ramp", Options{RateStep: 100, RateStepMax: 300, Duration: 3 * time.Second}, 600},
		// Levels 200, 300, 400 × 1s each.
		{"RampWithStartRate", Options{Rate: 200, RateStep: 100, RateStepMax: 400, Duration: 3 * time.Second}, 900},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.opts.OfferedOps(); got != tt.want {
				t.Errorf("OfferedOps() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestPaceWarning verifies that a warning is produced exactly when a paced run
// attempted markedly fewer sends than its offered-load schedule asked for, and
// that the message names the worker-sizing fix.
func TestPaceWarning(t *testing.T) {
	tests := []struct {
		name     string
		sent     uint64
		offered  float64
		wantWarn bool
	}{
		{"OnSchedule", 100, 100, false},
		{"WithinTolerance", 96, 100, false},
		{"Behind", 50, 100, true},
		{"JustBelowTolerance", 94, 100, true},
		{"NoSchedule", 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := PaceWarning("", tt.sent, tt.offered)
			if got := msg != ""; got != tt.wantWarn {
				t.Fatalf("PaceWarning(\"\", %d, %v) = %q, want warning: %v", tt.sent, tt.offered, msg, tt.wantWarn)
			}
			if tt.wantWarn && !strings.Contains(msg, "-workers") {
				t.Errorf("warning %q does not mention -workers", msg)
			}
		})
	}
}

// TestPaceWarnings verifies that a ramped run is checked level by level, so a
// top level that falls behind is reported even when the run as a whole stays
// within tolerance, and that a single-level run keeps the whole-run message.
func TestPaceWarnings(t *testing.T) {
	tests := []struct {
		name      string
		levels    []paceLevel
		targets   int
		wantRates []string // one substring per expected warning, in order
	}{
		{
			name:    "SingleLevelOnSchedule",
			levels:  []paceLevel{{rate: 100, dur: time.Second, sent: 100}},
			targets: 1,
		},
		{
			name:      "SingleLevelBehind",
			levels:    []paceLevel{{rate: 100, dur: time.Second, sent: 50}},
			targets:   1,
			wantRates: []string{"50 of 100 scheduled sends"},
		},
		{
			// The whole run sends 2900 of 3000 (97%), above tolerance, but the
			// top level sends only 900 of 1000 (90%).
			name: "RampTopLevelBehind",
			levels: []paceLevel{
				{rate: 1000, dur: time.Second, sent: 1000},
				{rate: 2000, dur: 500 * time.Millisecond, sent: 1000},
				{rate: 1000, dur: time.Second, sent: 900},
			},
			targets:   1,
			wantRates: []string{"at 1000 ops/s"},
		},
		{
			name: "RampScalesBySendTargets",
			levels: []paceLevel{
				{rate: 100, dur: time.Second, sent: 300},
				{rate: 200, dur: time.Second, sent: 450},
			},
			targets:   3,
			wantRates: []string{"at 200 ops/s"},
		},
		{
			name: "RampOnSchedule",
			levels: []paceLevel{
				{rate: 100, dur: time.Second, sent: 100},
				{rate: 200, dur: time.Second, sent: 199},
			},
			targets: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msgs := paceWarnings(tt.levels, tt.targets)
			if len(msgs) != len(tt.wantRates) {
				t.Fatalf("paceWarnings() = %q, want %d warning(s)", msgs, len(tt.wantRates))
			}
			for i, msg := range msgs {
				if !strings.Contains(msg, tt.wantRates[i]) {
					t.Errorf("warning %q does not contain %q", msg, tt.wantRates[i])
				}
				if !strings.Contains(msg, "-workers") {
					t.Errorf("warning %q does not mention -workers", msg)
				}
			}
		})
	}
}

// TestRunScheduleReportsLevels verifies that runSchedule reports every
// offered-load level with its rate, and that the reported level durations
// add up to the run's Duration.
func TestRunScheduleReportsLevels(t *testing.T) {
	tests := []struct {
		name      string
		opts      Options
		wantRates []int
	}{
		{"SingleLevel", Options{Workers: 1, Rate: 100, Duration: 60 * time.Millisecond}, []int{100}},
		{"Ramp", Options{Workers: 1, Duration: 100 * time.Millisecond, RateStep: 50, RateStepMax: 200}, []int{50, 100, 150, 200}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts.Interval = time.Hour // phase markers only, no background ticks
			m := StartMeasurement(tt.opts)
			var rates []int
			var total time.Duration
			levelDone := func(rate int, dur time.Duration) {
				rates = append(rates, rate)
				total += dur
			}
			if err := runSchedule(context.Background(), m.ticker, tt.opts, levelDone, func() error { return nil }); err != nil {
				t.Fatalf("runSchedule: %v", err)
			}
			m.ticker.Stop()
			if !slices.Equal(rates, tt.wantRates) {
				t.Errorf("level rates = %v, want %v", rates, tt.wantRates)
			}
			if total != tt.opts.Duration {
				t.Errorf("level durations sum to %v, want %v", total, tt.opts.Duration)
			}
		})
	}
}

// TestOptionsRampSteps verifies the number of offered-load levels derived from
// the ramp options: one per RateStep increment from the start rate up to and
// including RateStepMax, with a partial final increment still counting as a
// level.
func TestOptionsRampSteps(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		want int
	}{
		{"ExactSpan", Options{RateStep: 50, RateStepMax: 200}, 4},                 // 50,100,150,200
		{"WithStartRate", Options{Rate: 100, RateStep: 100, RateStepMax: 300}, 3}, // 100,200,300
		{"PartialLastStep", Options{RateStep: 100, RateStepMax: 250}, 3},          // 100,200,250
		{"StartAtMax", Options{Rate: 200, RateStep: 50, RateStepMax: 200}, 1},     // 200
		{"StartAboveMax", Options{Rate: 500, RateStep: 50, RateStepMax: 200}, 1},  // 500
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.opts.rampSteps(); got != tt.want {
				t.Errorf("rampSteps() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestRunMeasureRampEmitsRateStepEvents verifies that runMeasure emits the
// expected number of RATE_STEP phase markers when ramping is configured.
func TestRunMeasureRampEmitsRateStepEvents(t *testing.T) {
	s := NewStats(StatsMode_EXACT)
	// Interval longer than the run: the buffer captures the synchronously emitted
	// phase markers (START, RATE_STEP, STOP) without any background ticks firing.
	tk := NewTicker(time.Hour, s)

	tk.Start(100) // start marker at rate 100

	opts := Options{
		Workers:     1,
		Rate:        100,
		Duration:    300 * time.Millisecond,
		RateStep:    100,
		RateStepMax: 300,
	}
	var opsCount atomic.Int64
	if err := runMeasure(context.Background(), tk, opts, func() error {
		opsCount.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("runMeasure: %v", err)
	}
	tk.Stop() // STOP

	// Count RATE_STEP phase markers: 3 levels (100, 200, 300) → 2 transitions.
	var rateSteps int
	for _, ev := range tk.Events() {
		if ph := ev.GetPhase(); ph != nil && ph.GetPhase() == PhaseMarker_RATE_STEP {
			rateSteps++
		}
	}
	if rateSteps != 2 {
		t.Errorf("rateSteps = %d, want 2", rateSteps)
	}
	if opsCount.Load() == 0 {
		t.Error("no ops executed during ramp")
	}
}

// validOptions returns a minimal Options value that passes Validate, so each
// test case below only needs to override the field under test.
func validOptions() Options {
	return Options{Workers: 1, Duration: time.Second}
}

// TestOptionsValidate verifies the generic option constraints [Run] enforces
// before executing any benchmark: bad flag values must fail fast with a
// specific message instead of panicking or silently producing a zero-work
// run.
func TestOptionsValidate(t *testing.T) {
	tests := []struct {
		name    string
		opts    Options
		wantErr bool
	}{
		{"Valid", validOptions(), false},
		{"ZeroWorkers", func() Options { o := validOptions(); o.Workers = 0; return o }(), true},
		{"NegativeWorkers", func() Options { o := validOptions(); o.Workers = -1; return o }(), true},
		{"ZeroDuration", func() Options { o := validOptions(); o.Duration = 0; return o }(), true},
		{"NegativeDuration", func() Options { o := validOptions(); o.Duration = -time.Second; return o }(), true},
		{"NegativePayload", func() Options { o := validOptions(); o.Payload = -1; return o }(), true},
		{"NegativeRate", func() Options { o := validOptions(); o.Rate = -1; return o }(), true},
		{"NegativeInterval", func() Options { o := validOptions(); o.Interval = -time.Second; return o }(), true},
		{"NegativeCallTimeout", func() Options { o := validOptions(); o.CallTimeout = -time.Second; return o }(), true},
		{"NegativeRateStep", func() Options { o := validOptions(); o.RateStep = -1; return o }(), true},
		{"NegativeRateStepMax", func() Options { o := validOptions(); o.RateStepMax = -1; return o }(), true},
		{"RateStepWithoutMax", func() Options { o := validOptions(); o.RateStep = 10; return o }(), true},
		{"RateStepMaxWithoutStep", func() Options { o := validOptions(); o.RateStepMax = 10; return o }(), true},
		{"RateStepMaxBelowStep", func() Options { o := validOptions(); o.RateStep = 100; o.RateStepMax = 50; return o }(), true},
		{"ValidRamp", func() Options { o := validOptions(); o.RateStep = 50; o.RateStepMax = 200; return o }(), false},
		{"EmptyStreamMode", func() Options { o := validOptions(); o.StreamMode = ""; return o }(), false},
		{"DualStreamMode", func() Options { o := validOptions(); o.StreamMode = "dual"; return o }(), false},
		{"DedupStreamMode", func() Options { o := validOptions(); o.StreamMode = "dedup"; return o }(), false},
		{"InvalidStreamMode", func() Options { o := validOptions(); o.StreamMode = "bogus"; return o }(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.opts.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// TestRunRejectsInvalidOptions verifies that Run refuses to execute any
// benchmark when opts fails Validate.
func TestRunRejectsInvalidOptions(t *testing.T) {
	opts := validOptions()
	opts.Workers = 0
	var ran bool
	benches := []Bench{{Name: "Bench", Run: func(context.Context, Options) (*Result, error) {
		ran = true
		return &Result{}, nil
	}}}
	_, err := Run(t.Context(), regexp.MustCompile(".*"), benches, opts)
	if err == nil {
		t.Fatal("Run with invalid options = nil error, want error")
	}
	if ran {
		t.Error("Run invoked the benchmark despite invalid options")
	}
}

// TestRunRejectsDuplicateNames verifies that [Run] returns an error before it
// runs any benchmark when two benchmarks have the same name.
func TestRunRejectsDuplicateNames(t *testing.T) {
	var ran bool
	run := func(context.Context, Options) (*Result, error) {
		ran = true
		return &Result{}, nil
	}
	benches := []Bench{{Name: "A", Run: run}, {Name: "B", Run: run}, {Name: "A", Run: run}}
	_, err := Run(t.Context(), regexp.MustCompile(".*"), benches, validOptions())
	if err == nil || !strings.Contains(err.Error(), `"A"`) {
		t.Errorf("Run error = %v, want an error that names the duplicate %q", err, "A")
	}
	if ran {
		t.Error("Run invoked a benchmark despite the duplicate name")
	}
}

// TestRunCanceled verifies that [Run] passes its context to each benchmark, so
// a cancel ends a running benchmark at once, and that Run then returns an error
// that wraps the cancel.
func TestRunCanceled(t *testing.T) {
	opts := validOptions()
	opts.Duration = time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	benches := []Bench{{Name: "Bench", Run: func(ctx context.Context, opts Options) (*Result, error) {
		benchCtx, benchCancel := BenchContext(ctx, opts)
		defer benchCancel()
		cancel()
		<-benchCtx.Done()
		return &Result{}, nil
	}}}
	start := time.Now()
	_, err := Run(ctx, regexp.MustCompile(".*"), benches, opts)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Run took %v, want the cancel to end the benchmark at once", elapsed)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error = %v, want it to wrap %v", err, context.Canceled)
	}
}

// TestRunNoMatchingBenchmark verifies that a selector matching no benchmark
// fails instead of returning an empty, successful result set — a selector
// typo should not look like a clean zero-benchmark run.
func TestRunNoMatchingBenchmark(t *testing.T) {
	benches := []Bench{{Name: "QuorumCall", Run: func(context.Context, Options) (*Result, error) {
		return &Result{}, nil
	}}}
	_, err := Run(t.Context(), regexp.MustCompile("^NoSuchBenchmark$"), benches, validOptions())
	if err == nil {
		t.Fatal("Run with no matching benchmark = nil error, want error")
	}
}

// TestRunStampsFullConfig verifies that [Run] stamps every semantic option
// onto the result's [RunConfig], including QuorumSize, MaxAsync, RateStep,
// RateStepMax, and CallTimeout: two runs with different quorum size or
// rate-ramp settings must not serialize identical configs.
func TestRunStampsFullConfig(t *testing.T) {
	opts := Options{
		Workers:     2,
		Duration:    time.Second,
		Payload:     16,
		Rate:        100,
		Interval:    50 * time.Millisecond,
		QuorumSize:  3,
		MaxAsync:    500,
		RateStep:    50,
		RateStepMax: 200,
		CallTimeout: 20 * time.Millisecond,
		StatsMode:   StatsMode_HDR,
		StreamMode:  "dedup",
		NumNodes:    4,
		Remote:      true,
	}
	benches := []Bench{{Name: "Bench", Run: func(context.Context, Options) (*Result, error) { return &Result{}, nil }}}
	results, err := Run(t.Context(), regexp.MustCompile(".*"), benches, opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	cfg := results[0].GetConfig()
	checks := []struct {
		name string
		got  any
		want any
	}{
		{"NumNodes", cfg.GetNumNodes(), int32(4)},
		{"Mode", cfg.GetMode(), "remote"},
		{"Workers", cfg.GetWorkers(), int32(2)},
		{"Payload", cfg.GetPayload(), int32(16)},
		{"Rate", cfg.GetRate(), int64(100)},
		{"Interval", cfg.GetInterval(), int64(50 * time.Millisecond)},
		{"QuorumSize", cfg.GetQuorumSize(), int32(3)},
		{"MaxAsync", cfg.GetMaxAsync(), int32(500)},
		{"RateStep", cfg.GetRateStep(), int64(50)},
		{"RateStepMax", cfg.GetRateStepMax(), int64(200)},
		{"CallTimeout", cfg.GetCallTimeout(), int64(20 * time.Millisecond)},
		{"StatsMode", cfg.GetStatsMode(), StatsMode_HDR},
		{"StreamMode", cfg.GetStreamMode(), "dedup"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("RunConfig.%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

// TestClientMeasuredCountsErrorsWithoutAborting verifies that client-measured
// operations count errors while allowing the run to complete.
func TestClientMeasuredCountsErrorsWithoutAborting(t *testing.T) {
	var calls atomic.Int64
	run := ClientMeasured(gorumstest.UnreachableConfig(t),
		setupOp(func() error {
			// Fail every other op; persistent errors must not abort.
			if calls.Add(1)%2 == 0 {
				return errors.New("quorum call failed")
			}
			return nil
		}))
	result, err := run(t.Context(), Options{Workers: 1, Duration: 30 * time.Millisecond})
	if err != nil {
		t.Fatalf("run aborted on op error: %v", err)
	}
	if result.GetTotalOps() == 0 {
		t.Error("TotalOps = 0, want > 0 (successful ops must still be recorded)")
	}
	if result.GetFailedOps() == 0 {
		t.Error("FailedOps = 0, want > 0 (op errors must be counted)")
	}
}

// TestClientMeasuredQuiesce verifies that the WithQuiesce hook runs after the
// measurement window closes (every op already recorded) and that a quiesce
// error fails the run.
func TestClientMeasuredQuiesce(t *testing.T) {
	var opsDone atomic.Int64
	var opsAtQuiesce int64
	quiesceCalls := 0
	run := ClientMeasured(gorumstest.UnreachableConfig(t),
		setupOp(func() error {
			opsDone.Add(1)
			return nil
		}),
		WithQuiesce(func(context.Context) error {
			quiesceCalls++
			opsAtQuiesce = opsDone.Load()
			return nil
		}))

	result, err := run(t.Context(), Options{Workers: 2, Duration: 20 * time.Millisecond})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if quiesceCalls != 1 {
		t.Fatalf("quiesce calls = %d, want 1", quiesceCalls)
	}
	if opsAtQuiesce != opsDone.Load() {
		t.Errorf("ops at quiesce = %d, want %d (window must be closed before quiesce)",
			opsAtQuiesce, opsDone.Load())
	}
	if result.GetTotalOps() == 0 {
		t.Error("TotalOps = 0, want > 0")
	}

	errDrain := errors.New("drain failed")
	failing := ClientMeasured(gorumstest.UnreachableConfig(t),
		setupOp(func() error { return nil }),
		WithQuiesce(func(context.Context) error { return errDrain }))
	if _, err := failing(t.Context(), Options{Workers: 1, Duration: time.Millisecond}); !errors.Is(err, errDrain) {
		t.Errorf("run with failing quiesce = %v, want %v", err, errDrain)
	}
}

// TestClientMeasuredVerify verifies the WithVerify hook: in a local run there
// are no remote Stop replies, so the hook receives a nil map, and a non-nil
// verify error fails the run.
func TestClientMeasuredVerify(t *testing.T) {
	verifyCalls := 0
	var gotReplies map[uint32]*Result
	setup := setupOp(func() error { return nil })
	run := ClientMeasured(gorumstest.UnreachableConfig(t), setup,
		WithVerify(func(replies map[uint32]*Result) error {
			verifyCalls++
			gotReplies = replies
			return nil
		}))
	if _, err := run(t.Context(), Options{Workers: 1, Duration: time.Millisecond}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if verifyCalls != 1 {
		t.Fatalf("verify calls = %d, want 1", verifyCalls)
	}
	if gotReplies != nil {
		t.Errorf("verify replies = %v, want nil in local mode", gotReplies)
	}

	errVerify := errors.New("ops diverged")
	failing := ClientMeasured(gorumstest.UnreachableConfig(t), setup,
		WithVerify(func(map[uint32]*Result) error { return errVerify }))
	if _, err := failing(t.Context(), Options{Workers: 1, Duration: time.Millisecond}); !errors.Is(err, errVerify) {
		t.Errorf("run with failing verify = %v, want %v", err, errVerify)
	}
}

// TestOptionsServerOptions verifies which server options a run's configuration
// implies. These carry the stream topology and the queue sizes to the server;
// a zero queue size keeps the Gorums default, so it adds no option.
func TestOptionsServerOptions(t *testing.T) {
	tests := []struct {
		name           string
		opts           Options
		wantCount      int
		wantQueueCount int
		wantDedup      bool
	}{
		{
			name:      "NothingConfigured",
			wantCount: 0,
		},
		{
			name:      "DedupOnly",
			opts:      Options{StreamMode: "dedup"},
			wantCount: 1, wantDedup: true,
		},
		{
			name:      "SendQueueOnly",
			opts:      Options{SendQueue: 256},
			wantCount: 1, wantQueueCount: 1,
		},
		{
			name:      "DedupAndQueues",
			opts:      Options{StreamMode: "dedup", SendQueue: 256, RecvQueue: 16},
			wantCount: 3, wantQueueCount: 2, wantDedup: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := len(tt.opts.ServerOptions()); got != tt.wantCount {
				t.Errorf("ServerOptions() length = %d, want %d", got, tt.wantCount)
			}
			if got := len(tt.opts.QueueOptions()); got != tt.wantQueueCount {
				t.Errorf("QueueOptions() length = %d, want %d", got, tt.wantQueueCount)
			}
			if got := tt.opts.StreamDedupOption() != nil; got != tt.wantDedup {
				t.Errorf("StreamDedupOption() non-nil = %v, want %v", got, tt.wantDedup)
			}
		})
	}
}

// TestListBenches verifies that ListBenches renders one aligned line per
// bench naming its description, and nothing for an empty list.
func TestListBenches(t *testing.T) {
	var buf bytes.Buffer
	ListBenches(&buf, []Bench{
		{Name: "QuorumCall", Description: "quorum call workload"},
		{Name: "Multicast", Description: "multicast workload"},
	})
	out := buf.String()
	for _, want := range []string{"QuorumCall:", "quorum call workload", "Multicast:", "multicast workload"} {
		if !strings.Contains(out, want) {
			t.Errorf("ListBenches output missing %q; got:\n%s", want, out)
		}
	}

	var empty bytes.Buffer
	ListBenches(&empty, nil)
	if empty.Len() != 0 {
		t.Errorf("ListBenches(nil) wrote %q, want empty output", empty.String())
	}
}

// TestStopRemoteMetrics verifies that StopRemote merges the metrics of the
// server replies by name into the client result, and returns an error for a
// server-measured series, since a client-measured run has no clock offsets.
func TestStopRemoteMetrics(t *testing.T) {
	ctrls := make([]*Control, 2)
	cfg := gorumstest.Config(t, len(ctrls), func(i int) gorumstest.ServerIface {
		srv := gorums.NewServer()
		ctrls[i] = NewControl()
		RegisterControlServer(srv, ctrls[i])
		return srv
	})
	opts := Options{Remote: true}
	ctx := gorumstest.Context(t, 10*time.Second)

	if err := StartRemote(ctx, cfg, opts); err != nil {
		t.Fatalf("StartRemote: %v", err)
	}
	for i, c := range ctrls {
		c.Stats().Counter("relayed", "blocks").Add(uint64(i + 1))
	}
	result := Result_builder{Metrics: []*Metric{counterMetric("sent", "B", 4)}}.Build()
	if _, err := StopRemote(ctx, cfg, opts, result); err != nil {
		t.Fatalf("StopRemote: %v", err)
	}
	if got, want := metricNames(result), []string{"relayed", "sent"}; !slices.Equal(got, want) {
		t.Fatalf("metric names = %v, want %v", got, want)
	}
	c := metricByName(result, "relayed").GetCounter()
	if c.GetSum() != 3 || c.GetMax() != 2 || c.GetNodes() != 2 {
		t.Errorf("relayed = (sum %d, max %d, nodes %d), want (3, 2, 2)", c.GetSum(), c.GetMax(), c.GetNodes())
	}

	if err := StartRemote(ctx, cfg, opts); err != nil {
		t.Fatalf("StartRemote: %v", err)
	}
	ctrls[0].Stats().Series("deliver").AddBySender(1, time.Microsecond)
	if _, err := StopRemote(ctx, cfg, opts, &Result{}); err == nil || !strings.Contains(err.Error(), `"deliver"`) {
		t.Errorf("StopRemote = %v, want an error naming \"deliver\"", err)
	}
}

// TestRunRejectsUnstampedServerMeasuredMetric verifies that Run fails a
// benchmark whose result holds a server-measured series when neither
// Measurement.Finish nor Measurement.Attach built the result, since no
// lifecycle corrected the series, and that Run accepts the same series in a
// result that Attach built.
func TestRunRejectsUnstampedServerMeasuredMetric(t *testing.T) {
	serverStats := func() *Stats {
		s := NewStats(StatsMode_EXACT)
		s.Series("deliver").AddBySender(1, time.Microsecond)
		return s
	}
	tests := []struct {
		name    string
		run     func(context.Context, Options) (*Result, error)
		wantErr bool
	}{
		{name: "Unstamped", run: func(context.Context, Options) (*Result, error) {
			return serverStats().GetResult(), nil
		}, wantErr: true},
		{name: "Attached", run: func(context.Context, Options) (*Result, error) {
			m := StartMeasurement(Options{})
			r := serverStats().GetResult()
			if err := m.Attach(r); err != nil {
				return nil, err
			}
			return r, nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bench := Bench{Name: "Deliver", Run: tt.run}
			_, err := Run(t.Context(), regexp.MustCompile("Deliver"), []Bench{bench}, Options{Workers: 1, Duration: time.Millisecond})
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), `"deliver"`) {
					t.Errorf("Run = %v, want an error naming \"deliver\"", err)
				}
				return
			}
			if err != nil {
				t.Errorf("Run = %v, want nil", err)
			}
		})
	}
}

// skewedControl is a [Control] whose clock runs skew ahead of the client's
// clock, as seen by ClockSync.
type skewedControl struct {
	*Control
	skew time.Duration
}

// ClockSync returns the server's wall-clock time shifted by the skew.
func (c skewedControl) ClockSync(gorums.ServerContext, *ClockSyncRequest) (*ClockSyncResponse, error) {
	return ClockSyncResponse_builder{ServerTime: time.Now().Add(c.skew).UnixNano()}.Build(), nil
}

// TestClientMeasuredClockSync verifies that WithClockSync lets a remote
// client-measured run keep a server-measured series that the servers record,
// corrected for each server's clock offset, while the primary series stays
// client-measured. Each server's clock runs ahead by its own skew, so a
// server records the true delivery time plus its skew; the result and the
// verify hook must both hold the true delivery time. Without the option, the
// series is an error; in local mode, the option collects no server metrics
// and synchronizes no clocks.
func TestClientMeasuredClockSync(t *testing.T) {
	const deliver = 5 * time.Millisecond
	skews := []time.Duration{3 * time.Millisecond, -2 * time.Millisecond}
	nearDeliver := func(t *testing.T, where string, samples []int64) {
		t.Helper()
		for _, s := range samples {
			if d := time.Duration(s) - deliver; d < -time.Millisecond || d > time.Millisecond {
				t.Errorf("%s deliver sample = %v, want within 1ms of %v", where, time.Duration(s), deliver)
			}
		}
	}
	tests := []struct {
		name        string
		remote      bool
		opts        []LifecycleOption
		wantErr     string
		wantDeliver bool
	}{
		{name: "Remote", remote: true, opts: []LifecycleOption{WithClockSync()}, wantDeliver: true},
		{name: "RemoteNoOption", remote: true, wantErr: `"deliver"`},
		{name: "Local", opts: []LifecycleOption{WithClockSync()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrls := make([]*Control, len(skews))
			cfg := gorumstest.Config(t, len(ctrls), func(i int) gorumstest.ServerIface {
				srv := gorums.NewServer()
				ctrls[i] = NewControl()
				RegisterControlServer(srv, skewedControl{Control: ctrls[i], skew: skews[i]})
				return srv
			})
			recorded := make([]atomic.Bool, len(ctrls))
			setup := setupOp(func() error {
				for i, c := range ctrls {
					if recorded[i].CompareAndSwap(false, true) {
						c.Stats().Series("deliver").AddBySender(0, deliver+skews[i])
					}
				}
				return nil
			})
			var verified map[uint32]*Result
			opts := append(slices.Clone(tt.opts), WithVerify(func(replies map[uint32]*Result) error {
				verified = replies
				return nil
			}))
			run := ClientMeasured(cfg, setup, opts...)
			ctx := gorumstest.Context(t, 10*time.Second)
			result, err := run(ctx, Options{Remote: tt.remote, Workers: 1, Duration: 20 * time.Millisecond})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("run = %v, want an error containing %s", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if got := result.GetConfig().GetMeasurementMode(); got != MeasurementMode_CLIENT_MEASURED {
				t.Errorf("measurement mode = %v, want CLIENT_MEASURED", got)
			}
			m := metricByName(result, "deliver")
			if !tt.wantDeliver {
				if m != nil {
					t.Errorf("deliver = %v, want no deliver metric in local mode", m)
				}
				return
			}
			if m.GetMeasurementMode() != MeasurementMode_SERVER_MEASURED {
				t.Errorf("deliver mode = %v, want SERVER_MEASURED", m.GetMeasurementMode())
			}
			samples := m.GetDistribution().GetSamples()
			if len(samples) != len(ctrls) {
				t.Fatalf("deliver samples = %v, want %d samples", samples, len(ctrls))
			}
			nearDeliver(t, "result", samples)
			if len(verified) != len(ctrls) {
				t.Fatalf("verify hook got %d replies, want %d", len(verified), len(ctrls))
			}
			for id, reply := range verified {
				nearDeliver(t, fmt.Sprintf("node %d reply", id), metricByName(reply, "deliver").GetDistribution().GetSamples())
			}
		})
	}
}
