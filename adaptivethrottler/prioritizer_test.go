package adaptivethrottler

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// Asserts that throttlers sharing a prioritizer each reject executions based on their own failures.
func TestPrioritizer_SharedByThrottlers(t *testing.T) {
	// Given a failing and a healthy throttler that have seen the same levels
	p := NewPrioritizer()
	builder := NewBuilder[any]().WithFailureRateThreshold(.1, 10, time.Minute).WithMaxRejectionRate(1)
	failing := builder.BuildPrioritized(p)
	healthy := builder.BuildPrioritized(p)
	for level := range 500 {
		assert.True(t, failing.TryAcquirePermitWithLevel(level))
		assert.True(t, healthy.TryAcquirePermitWithLevel(level))
		if level%2 == 0 {
			failing.RecordFailure()
		} else {
			failing.RecordSuccess()
		}
		healthy.RecordSuccess()
	}

	// When
	p.Calibrate()

	// Then only the failing throttler should reject low priorities
	assert.False(t, failing.TryAcquirePermitWithLevel(100))
	assert.True(t, failing.TryAcquirePermitWithLevel(400))
	assert.True(t, healthy.TryAcquirePermitWithLevel(100))

	// And the prioritizer should report the highest rejection rate
	assert.Positive(t, failing.RejectionRate())
	assert.Zero(t, healthy.RejectionRate())
	assert.Equal(t, failing.RejectionRate(), p.RejectionRate())
}
