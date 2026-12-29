package adaptivethrottler

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/failsafe-go/failsafe-go/internal"
	"github.com/failsafe-go/failsafe-go/priority"
)

func TestPriorityThrottler_AcquirePermitWithPriority(t *testing.T) {
	t.Run("with no rejection threshold", func(t *testing.T) {
		throttler := NewBuilder[any]().BuildPrioritized(NewPrioritizer())
		err := throttler.AcquirePermitWithPriority(priority.Low)
		assert.NoError(t, err)
	})

	t.Run("above prioritizer rejection threshold", func(t *testing.T) {
		// Given
		p := NewPrioritizer().(*internal.BasePrioritizer[*throttlerStats])
		throttler := NewBuilder[any]().BuildPrioritized(p)
		p.RejectionThresh.Store(200)

		// When
		err := throttler.AcquirePermitWithPriority(priority.High)

		// Then
		assert.NoError(t, err)
	})

	t.Run("below prioritizer rejection threshold", func(t *testing.T) {
		// Given
		p := NewPrioritizer().(*internal.BasePrioritizer[*throttlerStats])
		throttler := NewBuilder[any]().WithMaxRejectionRate(1).BuildPrioritized(p)
		p.RejectionThresh.Store(200)

		// When
		err := throttler.AcquirePermitWithPriority(priority.Low)

		// Then
		assert.Error(t, err, ErrExceeded)
	})
}

// Asserts that executions with no priority or level can still be rejected, even when no other executions have one.
func TestPriorityThrottler_RejectsWithNoPriority(t *testing.T) {
	// Given a throttler whose executions are all failing
	p := NewPrioritizer()
	throttler := NewBuilder[any]().BuildPrioritized(p)
	for range 200 {
		throttler.TryAcquirePermit(context.Background())
		throttler.RecordFailure()
	}

	// When
	p.Calibrate()
	rejected := 0
	for range 200 {
		if !throttler.TryAcquirePermit(context.Background()) {
			rejected++
		}
	}

	// Then most executions should be rejected
	assert.Greater(t, rejected, 100)
}

// Asserts that levels are recorded whether or not the request is admitted, so the Prioritizer's threshold reflects
// offered traffic rather than just what survived.
func TestPriorityThrottler_RecordsRejectedLevels(t *testing.T) {
	// Given a throttler shedding most of the offered traffic below the midpoint of the Medium range
	p := NewPrioritizer().(*internal.BasePrioritizer[*throttlerStats])
	throttler := NewBuilder[any]().BuildPrioritized(p)
	minLevel, maxLevel := priority.Medium.MinLevel(), priority.Medium.MaxLevel()
	span := maxLevel - minLevel
	midpoint := minLevel + span/2
	p.RejectionThresh.Store(int32(midpoint))

	// When levels are offered evenly across the range, repeatedly
	for i := range 2000 {
		throttler.TryAcquirePermitWithLevel(minLevel + i%(span+1))
	}

	// Then the recorded median should match the offered median, not the higher median of admitted levels
	assert.InDelta(t, midpoint, p.LevelTracker.GetLevel(0.5), float64(span)/10)
}

// Asserts that rejected requests are recorded as executions, so that the rejection rate keeps rising until the load that
// reaches the backend fits the failure rate threshold.
func TestPriorityThrottler_RecordsRejectionsAsExecutions(t *testing.T) {
	// Given a throttler rejecting most requests
	p := NewPrioritizer().(*internal.BasePrioritizer[*throttlerStats])
	throttler := NewBuilder[any]().BuildPrioritized(p).(*priorityThrottler[any])
	p.RejectionThresh.Store(int32(priority.Medium.MaxLevel()))

	// When requests are offered
	rejected := 0
	for range 200 {
		if throttler.TryAcquirePermitWithLevel(priority.Medium.MinLevel()) {
			continue
		}
		rejected++
	}

	// Then every rejection should be counted, and none of the admissions, which are recorded by the executor
	require.Positive(t, rejected)
	assert.Equal(t, uint(rejected), throttler.ExecutionCount())
	assert.Equal(t, uint(0), throttler.SuccessCount())
}
