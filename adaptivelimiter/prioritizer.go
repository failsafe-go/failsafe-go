package adaptivelimiter

import (
	"github.com/failsafe-go/failsafe-go/internal"
	"github.com/failsafe-go/failsafe-go/priority"
)

// rejectionRateAge is how many calibrations rejection rates are smoothed over. A queue can fill or drain between
// calibrations, so without smoothing, the rejection threshold can alternate between rejecting everything and nothing.
const rejectionRateAge = 5

// NewPrioritizer returns a new Prioritizer.
func NewPrioritizer() priority.Prioritizer {
	return NewPrioritizerBuilder().Build()
}

// NewPrioritizerBuilder returns a new PrioritizerBuilder.
func NewPrioritizerBuilder() PrioritizerBuilder {
	return &prioritizerConfig{
		BasePrioritizerConfig: &internal.BasePrioritizerConfig[*queueStats]{
			RejectionStats:   mostOverloaded,
			RejectionRateAge: rejectionRateAge,
		},
	}
}

// PrioritizerBuilder builds Prioritizer instances.
//
// This type is not concurrency safe.
type PrioritizerBuilder interface {
	priority.PrioritizerBuilder

	// WithUsageTracker configures a usage tracker to use with the prioritizer. The usage tracker tracks per-user
	// usage, to enforce fairness when rejecting executions. By default, a permit's usage is its execution duration in
	// nanoseconds, but usage can be any measure of resource consumption when recorded via PriorityPermit.RecordUsage.
	WithUsageTracker(usageTracker priority.UsageTracker) PrioritizerBuilder
}

// BasePrioritizerConfig provides a base for implementing a PrioritizerBuilder.
type prioritizerConfig struct {
	*internal.BasePrioritizerConfig[*queueStats]
}

func (c *prioritizerConfig) WithUsageTracker(usageTracker priority.UsageTracker) PrioritizerBuilder {
	c.UsageTracker = usageTracker
	return c
}

// mostOverloaded returns the stats for the most overloaded limiter, which is the one with the highest rejection rate.
// At least one statsFunc is required.
func mostOverloaded(statsFuncs []func() *queueStats) *queueStats {
	worst := statsFuncs[0]()
	for _, statsFn := range statsFuncs[1:] {
		if stats := statsFn(); stats.ComputeRejectionRate() > worst.ComputeRejectionRate() {
			worst = stats
		}
	}
	return worst
}
