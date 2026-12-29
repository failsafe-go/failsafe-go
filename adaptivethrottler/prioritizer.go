package adaptivethrottler

import (
	"github.com/failsafe-go/failsafe-go/internal"
	"github.com/failsafe-go/failsafe-go/priority"
)

// NewPrioritizer returns a new Prioritizer.
//
// Throttlers that share a Prioritizer each reject executions based on their own failure rate, so failures for one
// throttler do not cause rejections by another. The levels of recent executions are shared by all of the throttlers, and
// are used to convert each throttler's rejection rate to a threshold. If a throttler handles very different priorities
// than others, such as only high priorities, it should use a separate Prioritizer, else it may not reject enough
// executions.
//
// The Prioritizer's RejectionRate and RejectionThreshold are the highest among its throttlers.
func NewPrioritizer() priority.Prioritizer {
	return NewPrioritizerBuilder().Build()
}

// NewPrioritizerBuilder returns a new PrioritizerBuilder. See NewPrioritizer for details on sharing a Prioritizer.
func NewPrioritizerBuilder() priority.PrioritizerBuilder {
	return &internal.BasePrioritizerConfig[*throttlerStats]{
		RejectionStats: highestRejectionRate,
	}
}

// highestRejectionRate returns the stats for the throttler with the highest rejection rate. At least one statsFunc is
// required.
func highestRejectionRate(statsFuncs []func() *throttlerStats) *throttlerStats {
	highest := statsFuncs[0]()
	for _, statsFn := range statsFuncs[1:] {
		if stats := statsFn(); stats.rejectionRate > highest.rejectionRate {
			highest = stats
		}
	}
	return highest
}
