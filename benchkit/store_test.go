package benchkit

import (
	"math"
	"slices"
	"testing"
	"time"
)

// hist builds a LatencyHistogram from the given nanosecond samples on the
// canonical HDR layout, so tests construct histogram inputs the same way a
// server-measured StatsMode_HDR run does. With no samples it returns nil.
func hist(samples ...int64) *LatencyHistogram {
	h := newHDRHistogram()
	for _, v := range samples {
		_ = h.RecordValue(v)
	}
	return h.snapshot()
}

// TestOffsetHistogram verifies that offsetHistogram shifts every bucket value by
// the delta (a per-server clock offset), preserves the sample count, clamps a
// shift that would drive values below zero rather than dropping samples, and
// returns nil for a nil or empty input.
func TestOffsetHistogram(t *testing.T) {
	if got := offsetHistogram(nil, 100); got != nil {
		t.Errorf("offsetHistogram(nil) = %v, want nil", got)
	}
	if got := offsetHistogram(hist(), 100); got != nil {
		t.Errorf("offsetHistogram(empty) = %v, want nil", got)
	}

	src := hist(10_000, 10_000, 10_000, 10_000) // 4 samples at 10µs

	shifted := offsetHistogram(src, 5_000) // +5µs
	if got := totalCount(shifted); got != 4 {
		t.Fatalf("count after shift = %d, want 4", got)
	}
	if got := p50(shifted); math.Abs(float64(got-15*time.Microsecond)) > 50 {
		t.Errorf("p50 after +5µs shift = %v, want ≈15µs", got)
	}

	// A negative shift larger than the samples clamps to >= 0 and never drops a
	// sample, whose count feeds throughput and the distribution.
	clamped := offsetHistogram(src, -20_000)
	if got := totalCount(clamped); got != 4 {
		t.Errorf("count after clamping shift = %d, want 4", got)
	}
}

// TestMergeHistograms verifies that mergeHistograms sums the sample counts of
// its inputs onto one canonical histogram, ignores nil and empty inputs, and
// returns nil when nothing carries samples.
func TestMergeHistograms(t *testing.T) {
	a := hist(1_000, 1_000, 1_000) // 3 samples at 1µs
	b := hist(1_000, 2_000)        // 1µs, 2µs

	merged := mergeHistograms(a, nil, b, hist()) // nil and empty inputs ignored
	if got := totalCount(merged); got != 5 {
		t.Fatalf("merged count = %d, want 5", got)
	}
	// Median of {1,1,1,1,2}µs is 1µs.
	if got := p50(merged); math.Abs(float64(got-1*time.Microsecond)) > 50 {
		t.Errorf("merged p50 = %v, want ≈1µs", got)
	}

	if got := mergeHistograms(nil, hist()); got != nil {
		t.Errorf("mergeHistograms(all empty) = %v, want nil", got)
	}
}

func TestStoreSenderStoresAdd(t *testing.T) {
	for _, mode := range []StatsMode{StatsMode_EXACT, StatsMode_HDR} {
		t.Run(mode.String(), func(t *testing.T) {
			var b senderStores
			b.add(mode, 3, 10)
			b.add(mode, 1, 20)
			b.add(mode, 3, 30)
			if len(b) != 2 {
				t.Fatalf("senders = %d, want 2", len(b))
			}
			if got := b[3].Count(); got != 2 {
				t.Errorf("sender 3 count = %d, want 2", got)
			}
			if got := b[1].Count(); got != 1 {
				t.Errorf("sender 1 count = %d, want 1", got)
			}
			_, isHDR := b[1].(*hdrStore)
			if isHDR != (mode == StatsMode_HDR) {
				t.Errorf("sender 1 store = %T, want a store for mode %v", b[1], mode)
			}
		})
	}
}

// TestStoreSenderStoresCorrected verifies that corrected combines the senders
// in node-ID order and adds each sender's clock offset; a sender absent from
// the offsets has zero offset.
func TestStoreSenderStoresCorrected(t *testing.T) {
	offsets := map[uint32]int64{1: 100, 3: -5}
	add := func(mode StatsMode) senderStores {
		var b senderStores
		b.add(mode, 3, 10)
		b.add(mode, 7, 40)
		b.add(mode, 1, 20)
		b.add(mode, 3, 30)
		return b
	}

	t.Run("EXACT", func(t *testing.T) {
		samples, hist := add(StatsMode_EXACT).corrected(StatsMode_EXACT, offsets)
		if want := []int64{120, 5, 25, 40}; !slices.Equal(samples, want) {
			t.Errorf("samples = %v, want %v", samples, want)
		}
		if hist != nil {
			t.Errorf("hist = %v, want nil", hist)
		}
	})
	t.Run("HDR", func(t *testing.T) {
		samples, hist := add(StatsMode_HDR).corrected(StatsMode_HDR, offsets)
		if samples != nil {
			t.Errorf("samples = %v, want nil", samples)
		}
		if want := []int64{5, 25, 40, 120}; !slices.Equal(hist.GetValue(), want) {
			t.Errorf("hist values = %v, want %v", hist.GetValue(), want)
		}
		if want := []uint64{1, 1, 1, 1}; !slices.Equal(hist.GetCount(), want) {
			t.Errorf("hist counts = %v, want %v", hist.GetCount(), want)
		}
	})
	t.Run("Empty", func(t *testing.T) {
		var b senderStores
		if samples, hist := b.corrected(StatsMode_EXACT, offsets); samples != nil || hist != nil {
			t.Errorf("corrected = %v, %v, want nil, nil", samples, hist)
		}
	})
}
