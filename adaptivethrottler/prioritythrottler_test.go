package adaptivethrottler

import (
	"testing"

	"github.com/stretchr/testify/assert"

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

// Asserts that levels are recorded whether or not the request is admitted. The Prioritizer picks its
// rejection threshold from the levels the tracker has seen, so recording only admitted levels hides the
// low ones being shed: the threshold drifts above the offered traffic and keeps shedding after the
// backend recovers.
func TestPriorityThrottler_RecordsRejectedLevels(t *testing.T) {
	// Given a throttler shedding most of a steady stream of Medium traffic
	p := NewPrioritizer().(*internal.BasePrioritizer[*throttlerStats])
	throttler := NewBuilder[any]().WithMaxRejectionRate(0.9).BuildPrioritized(p)
	p.RejectionThresh.Store(int32(priority.Medium.MaxLevel()))

	// When the same traffic is offered repeatedly
	for range 2000 {
		throttler.TryAcquirePermitWithPriority(priority.Medium)
	}

	// Then the recorded levels span what was offered rather than only the admitted top slice.
	// Medium spreads evenly over its range, so its p90 sits near the top of that range; sampling
	// admissions alone pushes every quantile higher.
	span := priority.Medium.MaxLevel() - priority.Medium.MinLevel()
	expected := priority.Medium.MinLevel() + span*9/10
	assert.LessOrEqual(t, p.LevelTracker.GetLevel(0.9), expected+2,
		"p90 of recorded levels should track the offered traffic, not just admissions")
}
