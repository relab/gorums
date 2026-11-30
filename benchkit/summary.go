package benchkit

import (
	"time"

	"golang.org/x/exp/stats"
	"google.golang.org/protobuf/proto"
)

// Summary is one Result reduced over a trimmed read-time window. The benchmark
// binary records the whole run; presentation tools call Summarize to exclude
// the startup transient without re-running anything.
// The validity flags state which fields carry meaningful data, so callers never
// infer validity from zero values.
type Summary struct {
	// Throughput is the ops/s over the kept window: recomputed from the kept
	// ThroughputInterval events, or the stored whole-run value when the Result
	// carries no events. Always valid, and additive across nodes.
	Throughput float64

	// CV is the coefficient of variation (σ/μ) of the throughputs of the kept
	// intervals that last at least half the configured interval; meaningful
	// iff CVValid (at least two such intervals). The run's final partial
	// interval is usually far shorter, and its rate is mostly noise.
	CV      float64
	CVValid bool

	// Latencies holds the kept raw per-op samples in nanoseconds; meaningful
	// iff LatencyValid (false for HDR runs, which retain no raw samples).
	// The trim cut is applied only for client-measured exact runs, where one
	// op yields one in-order sample; server-measured runs keep the whole-run
	// samples (their order does not map to the op count).
	Latencies    []int64
	LatencyValid bool

	// Histogram is the whole-run latency distribution for HDR runs, which
	// retain no raw samples; nil otherwise. The trim does not apply to it —
	// the histogram has no time dimension — so statistics derived from it
	// describe the whole run.
	Histogram *LatencyHistogram

	// Metrics holds the named metrics of the Result over the kept window,
	// sorted by name.
	Metrics []SummaryMetric
}

// SummaryMetric is one named metric of a Result over the read-time window that
// [Summarize] keeps. Exactly one of Dist and Counter is set.
type SummaryMetric struct {
	// Name is the metric name, which matches [a-z][a-z0-9_]*.
	Name string

	// Unit is "ns" for a series and the recorded unit for a counter.
	Unit string

	// MeasurementMode is SERVER_MEASURED for a one-way latency series taken
	// across two clocks, and CLIENT_MEASURED for a quantity that one node
	// measured on its own clock.
	MeasurementMode MeasurementMode

	// Dist is the distribution of a series. A client-measured series in exact
	// mode is cut at the same ticker interval as the primary series, using the
	// series' tick counts; a series without tick counts, a server-measured
	// series, and an hdr histogram describe the whole run.
	Dist *LatencyDist

	// HDR is true for a series recorded as an hdr histogram, and false for a
	// series of raw samples and for a counter. An exact series that the trim
	// empties stays exact.
	HDR bool

	// Counter is the value of a counter over the whole run.
	Counter *CounterValue
}

// CheckMerge returns an error naming the metric and both descriptions when
// other has another unit, kind, measurement mode, or stats mode than m. Merge
// the distributions of two series with [LatencyDist.Merge] and the values of
// two counters with [CounterValue.Merge] only when it returns nil.
func (m SummaryMetric) CheckMerge(other SummaryMetric) error {
	return checkMetricMerge(m.Name, m.description(), other.description())
}

// WithoutValues returns a metric with the name, unit, kind, measurement mode,
// and stats mode of m and no values, ready to merge into.
func (m SummaryMetric) WithoutValues() SummaryMetric {
	empty := SummaryMetric{Name: m.Name, Unit: m.Unit, MeasurementMode: m.MeasurementMode, HDR: m.HDR}
	if m.Dist != nil {
		empty.Dist = &LatencyDist{}
	} else {
		empty.Counter = CounterValue_builder{}.Build()
	}
	return empty
}

// Reduce returns m in the form the plot data stores: a series as its mean and
// p50, p95, and p99 in microseconds and its sample count, and a counter as its
// value. A series without samples gets an empty summary, so that its kind
// survives.
func (m SummaryMetric) Reduce() *MetricSummary {
	b := MetricSummary_builder{Name: m.Name, Unit: m.Unit}
	switch {
	case m.Dist == nil:
		b.Counter = proto.CloneOf(m.Counter)
	case m.Dist.Empty():
		b.Distribution = LatencySummary_builder{}.Build()
	default:
		meanUS, p50US, p95US, p99US := m.Dist.StatsUS()
		b.Distribution = LatencySummary_builder{
			MeanUs: meanUS, P50Us: p50US, P95Us: p95US, P99Us: p99US, Samples: m.Dist.Count(),
		}.Build()
	}
	return b.Build()
}

// Values returns the values of x in the order of the stat columns of its
// kind: the mean and p50, p95, and p99 latencies of a series in microseconds,
// or the sum and max of a counter. It returns nil for a series without
// samples, whose statistics are not meaningful.
func (x *MetricSummary) Values() []float64 {
	if c := x.GetCounter(); c != nil {
		return []float64{float64(c.GetSum()), float64(c.GetMax())}
	}
	d := x.GetDistribution()
	if d.GetSamples() == 0 {
		return nil
	}
	return []float64{d.GetMeanUs(), d.GetP50Us(), d.GetP95Us(), d.GetP99Us()}
}

// description returns the kind, measurement mode, and unit of m, and the stats
// mode of a series, for error messages.
func (m SummaryMetric) description() string {
	return metricDescription(m.Dist != nil, m.HDR, m.MeasurementMode, m.Unit)
}

// Summarize derives one Result's throughput, throughput coefficient of
// variation, and latency samples over the window that excludes the first trim
// of the run. When the Result carries an interval event stream, throughput is
// recomputed over the intervals at or after trim and the CV is the σ/μ of
// the per-interval throughputs of those that last at least half the
// configured interval. The latency slice is cut at the sample index
// implied by the dropped intervals' cumulative op counts only for
// client-measured exact runs, where one op yields one in-order sample;
// server-measured samples arrive out of band and clock-corrected, so they keep
// whole-run percentiles. When there are no events, the stored whole-run
// throughput and latencies are used and the CV is invalid. HDR runs carry no
// raw samples; their whole-run distribution passes through as Histogram.
// Named metrics pass through as Metrics, with the cut of [SummaryMetric.Dist].
func Summarize(r *Result, trim time.Duration) Summary {
	cfg := r.GetConfig()
	exact := cfg.GetStatsMode() == StatsMode_EXACT
	clientMeasured := cfg.GetMeasurementMode() == MeasurementMode_CLIENT_MEASURED
	latencies := r.GetLatencies()
	events := r.GetEvents()
	if len(events) == 0 {
		return Summary{Throughput: r.GetThroughput(), Latencies: latencies,
			LatencyValid: exact, Histogram: r.GetHistogram(),
			Metrics: summarizeMetrics(r.GetMetrics(), 0)}
	}

	trimNs := trim.Nanoseconds()
	// Shorter intervals stay out of the CV. Round half up for an odd interval.
	n := cfg.GetInterval()
	minCVDurNs := max(n/2+n%2, 1)
	var keptOps uint64
	var keptDurNs int64
	var cutOps uint64 // ops in dropped intervals -> latency sample-index cut
	var cutTicks int  // dropped intervals -> named-series tick-count cut
	var tputs []float64
	for _, ev := range events {
		tp := ev.GetThroughput()
		if tp == nil {
			continue
		}
		if ev.GetOffset() < trimNs {
			cutOps += tp.GetOps()
			cutTicks++
			continue
		}
		keptOps += tp.GetOps()
		keptDurNs += tp.GetDuration()
		if tp.GetDuration() >= minCVDurNs {
			tputs = append(tputs, float64(tp.GetOps())/(float64(tp.GetDuration())/1e9))
		}
	}

	throughput := r.GetThroughput()
	if keptDurNs > 0 {
		throughput = float64(keptOps) / (float64(keptDurNs) / 1e9)
	}
	// The index-map cut is exact only when each op produced one in-order sample.
	// Compare in uint64: converting cutOps to int first can wrap negative on a
	// 32-bit int, which would pass the bound and then panic on the slice.
	if clientMeasured && exact && cutOps > 0 && cutOps <= uint64(len(latencies)) {
		latencies = latencies[cutOps:]
	}
	return Summary{
		Throughput:   throughput,
		CV:           coeffVar(tputs),
		CVValid:      len(tputs) >= 2,
		Latencies:    latencies,
		LatencyValid: exact,
		Histogram:    r.GetHistogram(),
		Metrics:      summarizeMetrics(r.GetMetrics(), cutTicks),
	}
}

// summarizeMetrics returns metrics as SummaryMetrics, each client-measured
// series with raw samples cut after the samples of the first cutTicks ticker
// intervals. Each throughput event is one tick, and the ticks of a series
// count its samples in the same order, so the cut drops the same intervals as
// the cut of the primary series.
func summarizeMetrics(metrics []*Metric, cutTicks int) []SummaryMetric {
	var out []SummaryMetric
	for _, m := range metrics {
		out = append(out, m.summary(cutTicks))
	}
	return out
}

// summary returns x as a SummaryMetric, with a client-measured series of raw
// samples cut as [summarizeMetrics] describes.
func (x *Metric) summary(cutTicks int) SummaryMetric {
	sm := SummaryMetric{Name: x.GetName(), Unit: x.GetUnit(), MeasurementMode: x.GetMeasurementMode()}
	d := x.GetDistribution()
	if d == nil {
		sm.Counter = x.GetCounter()
		return sm
	}
	samples := d.GetSamples()
	ticks := d.GetTickCounts()
	if x.GetMeasurementMode() == MeasurementMode_CLIENT_MEASURED && cutTicks > 0 && cutTicks <= len(ticks) {
		// Compare in uint64, as for the primary cut.
		if cut := ticks[cutTicks-1]; cut <= uint64(len(samples)) {
			samples = samples[cut:]
		}
	}
	sm.Dist = &LatencyDist{}
	sm.HDR = d.GetHistogram() != nil
	sm.Dist.addSamples(samples)
	sm.Dist.addHistogram(d.GetHistogram())
	return sm
}

// coeffVar returns the coefficient of variation (sample stddev / mean) of xs,
// or 0 when fewer than two samples exist or the mean is zero.
func coeffVar(xs []float64) float64 {
	if len(xs) < 2 {
		return 0
	}
	mean, stddev := stats.MeanAndStdDev(xs)
	if mean == 0 {
		return 0
	}
	return stddev / mean
}
