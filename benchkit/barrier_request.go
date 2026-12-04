package benchkit

import (
	"fmt"
	"slices"

	"github.com/relab/gorums"
	"google.golang.org/protobuf/proto"
)

// validate returns an error if r is invalid.
func (r *BarrierRequest) validate() error {
	if r.GetRound() >= r.GetRounds() {
		return fmt.Errorf("benchkit: barrier %d: round %d of %d rounds", r.GetBarrier(), r.GetRound(), r.GetRounds())
	}
	if uint64(r.GetBarrier()) > uint64(len(r.GetSchedule())) {
		return fmt.Errorf("benchkit: barrier %d of a schedule of %d benchmarks", r.GetBarrier(), len(r.GetSchedule()))
	}
	return nil
}

// mismatch returns an error if r does not match the first call of the barrier.
// caller is the node that sent r.
func (r *BarrierRequest) mismatch(first *BarrierRequest, caller gorums.ID) error {
	if r.GetRounds() != first.GetRounds() {
		return fmt.Errorf("benchkit: barrier %d: node %d runs %d rounds, an earlier peer runs %d", r.GetBarrier(), caller, r.GetRounds(), first.GetRounds())
	}
	if !slices.Equal(r.GetSchedule(), first.GetSchedule()) {
		return fmt.Errorf("benchkit: barrier %d: node %d runs benchmarks %q, an earlier peer runs %q", r.GetBarrier(), caller, r.GetSchedule(), first.GetSchedule())
	}
	return nil
}

// final reports whether r is the final barrier of its schedule.
func (r *BarrierRequest) final() bool {
	return uint64(r.GetBarrier()) == uint64(len(r.GetSchedule()))
}

// next returns the name of the benchmark that starts after the barrier of r.
// It returns "" for the final barrier.
func (r *BarrierRequest) next() string {
	if r.final() {
		return ""
	}
	return r.GetSchedule()[r.GetBarrier()]
}

// nextState returns the next barrier state if r is newer than current, or
// current if r is the same barrier as current. It returns an error if r is for
// an earlier barrier, which has ended.
func (r *BarrierRequest) nextState(current *barrierState) (*barrierState, error) {
	switch {
	case current == nil || r.GetBarrier() > current.first.GetBarrier():
		return &barrierState{
			first:  proto.CloneOf(r),
			rounds: make(map[uint32]*barrierRound),
			failed: make(chan struct{}),
		}, nil
	case r.GetBarrier() < current.first.GetBarrier():
		return nil, fmt.Errorf("benchkit: barrier %d has ended", r.GetBarrier())
	}
	return current, nil
}
