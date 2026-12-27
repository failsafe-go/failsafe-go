package adaptivelimiter

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/failsafe-go/failsafe-go/internal"
	"github.com/failsafe-go/failsafe-go/priority"
)

func TestPriorityLimiter_AcquirePermitWithPriority(t *testing.T) {
	t.Run("with no rejection threshold", func(t *testing.T) {
		limiter := NewBuilder[any]().BuildPrioritized(NewPrioritizer())
		permit, err := limiter.AcquirePermitWithPriority(context.Background(), priority.Low)
		assert.NotNil(t, permit)
		assert.NoError(t, err)
	})

	t.Run("above prioritizer rejection threshold", func(t *testing.T) {
		// Given
		p := NewPrioritizer().(*internal.BasePrioritizer[*queueStats])
		limiter := NewBuilder[any]().BuildPrioritized(p)
		p.RejectionThresh.Store(200)

		// When
		permit, err := limiter.AcquirePermitWithPriority(context.Background(), priority.High)

		// Then
		assert.NotNil(t, permit)
		assert.NoError(t, err)
	})

	t.Run("below prioritizer rejection threshold", func(t *testing.T) {
		// Given
		p := NewPrioritizer().(*internal.BasePrioritizer[*queueStats])
		limiter := NewBuilder[any]().
			WithLimits(1, 1, 1).
			WithQueueing(1, 1).
			BuildPrioritized(p)
		limiter.AcquirePermit(context.Background()) // fill the limiter
		p.RejectionThresh.Store(200)

		// When
		permit, err := limiter.AcquirePermitWithPriority(context.Background(), priority.Low)

		// Then
		assert.Nil(t, permit)
		assert.Error(t, err, ErrExceeded)
	})

	// Asserts that AcquirePermitWithPriority fails after the max number of executions is queued, even if the execution is
	// within the rejection threshold.
	t.Run("above max queued executions", func(t *testing.T) {
		p := NewPrioritizer()
		limiter := NewBuilder[any]().
			WithLimits(1, 1, 1).
			WithQueueing(1, 1).
			BuildPrioritized(p)
		shouldAcquireWithPriority(t, limiter, priority.High)    // fill the limiter
		go shouldAcquireWithPriority(t, limiter, priority.High) // fill the queue
		assertQueued(t, limiter, 1)

		permit, err := limiter.AcquirePermitWithPriority(context.Background(), priority.High)
		assert.Nil(t, permit)
		assert.Error(t, err, ErrExceeded)
	})
}

func TestPriorityLimiter_CanAcquirePermit(t *testing.T) {
	t.Run("with usage tracker", func(t *testing.T) {
		// Given
		tracker := priority.NewUsageTracker(time.Minute, 10)
		p := NewPrioritizerBuilder().
			WithUsageTracker(tracker).
			Build().(*internal.BasePrioritizer[*queueStats])
		limiter := NewBuilder[any]().
			WithLimits(1, 1, 1).
			WithQueueing(1, 1).
			BuildPrioritized(p)
		shouldAcquireWithPriority(t, limiter, priority.High) // fill the limiter
		p.RejectionThresh.Store(275)

		tracker.RecordUsage("user1", 100)
		tracker.RecordUsage("user2", 200)
		tracker.Calibrate()

		// When / Then - user 1's level is above the threshold
		mediumCtx := priority.ContextWithPriority(context.Background(), priority.Medium)
		userCtx := priority.ContextWithUser(mediumCtx, "user1")
		assert.True(t, limiter.CanAcquirePermit(userCtx))

		// When / Then - user 2's level is below the threshold
		userCtx = priority.ContextWithUser(mediumCtx, "user2")
		assert.False(t, limiter.CanAcquirePermit(userCtx))
	})
}

func TestPriorityLimiter_SharedThreshold(t *testing.T) {
	p := NewPrioritizer().(*internal.BasePrioritizer[*queueStats])
	busy := NewBuilder[any]().WithLimits(1, 1, 1).WithQueueing(1, 1).BuildPrioritized(p)
	idle := NewBuilder[any]().WithLimits(1, 1, 1).BuildPrioritized(p)
	p.RejectionThresh.Store(200)

	// A full limiter can still absorb a burst before its queue starts rejecting.
	defer shouldAcquireWithPriority(t, busy, priority.High).Drop()
	assert.True(t, busy.CanAcquirePermitWithLevel(100))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := busy.AcquirePermitWithLevel(ctx, 300)
		done <- err
	}()
	assertQueued(t, busy, 1)

	// Only the overloaded limiter should reject low levels and contribute samples.
	assert.False(t, busy.CanAcquirePermitWithLevel(100))
	assert.True(t, busy.CanAcquirePermitWithLevel(200))
	low := priority.ContextWithLevel(context.Background(), 100)
	_, err := busy.AcquirePermitWithMaxWait(low, 0)
	assert.ErrorIs(t, err, ErrExceeded)
	assert.Equal(t, 100, p.LevelTracker.GetLevel(1))
	assert.True(t, idle.CanAcquirePermit(low))
	permit, err := idle.AcquirePermitWithMaxWait(low, 0)
	require.NoError(t, err)
	permit.Drop()
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

func TestPriorityLimiter_AcquirePermitWithMaxWaitAndRecord(t *testing.T) {
	// Given
	limiter := NewBuilder[any]().WithLimits(1, 1, 1).BuildPrioritized(NewPrioritizer())

	// When
	permit, err := limiter.AcquirePermitWithMaxWait(context.Background(), 0)

	// Then
	assert.NoError(t, err)
	assert.Equal(t, 1, limiter.Inflight())
	permit.Record()
	assert.Equal(t, 0, limiter.Inflight())
}

// Asserts that levels are recorded while the limiter is full, whether or not the request is admitted, so the
// Prioritizer's threshold reflects offered traffic rather than just what survived.
func TestPriorityLimiter_RecordsRejectedLevels(t *testing.T) {
	// Given a full limiter that rejects levels below the midpoint of the Medium range
	p := NewPrioritizer().(*internal.BasePrioritizer[*queueStats])
	limiter := NewBuilder[any]().WithLimits(1, 1, 1).BuildPrioritized(p)
	shouldAcquireWithPriority(t, limiter, priority.High) // fill the limiter
	minLevel, maxLevel := priority.Medium.MinLevel(), priority.Medium.MaxLevel()
	span := maxLevel - minLevel
	midpoint := minLevel + span/2
	p.RejectionThresh.Store(int32(midpoint))

	// When levels are offered evenly across the range. Admitted requests use a canceled context so they don't block.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := range 2000 {
		level := minLevel + i%(span+1)
		permit, err := limiter.AcquirePermitWithLevel(canceledCtx, level)
		assert.Nil(t, permit)
		if level < midpoint {
			assert.ErrorIs(t, err, ErrExceeded)
		} else {
			assert.ErrorIs(t, err, context.Canceled)
		}
	}

	// Then the recorded median should match the offered median, not the higher median of admitted levels
	assert.InDelta(t, midpoint, p.LevelTracker.GetLevel(0.5), float64(span)/10)
}

func shouldAcquireWithPriority[R any](t *testing.T, limiter PriorityLimiter[R], priority priority.Priority) Permit {
	permit, err := limiter.AcquirePermitWithPriority(context.Background(), priority)
	require.NotNil(t, permit)
	require.NoError(t, err)
	return permit
}
