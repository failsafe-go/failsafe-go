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

func TestPriorityLimiter_RecordUsage(t *testing.T) {
	tracker := priority.NewUsageTracker(time.Minute, 10)
	p := NewPrioritizerBuilder().WithUsageTracker(tracker).Build()
	limiter := NewBuilder[any]().BuildPrioritized(p)

	ctx := priority.ContextWithUser(context.Background(), "user1")
	permit, err := limiter.AcquirePermit(ctx)
	assert.NoError(t, err)

	priorityPermit, ok := permit.(PriorityPermit)
	assert.True(t, ok)
	priorityPermit.RecordUsage("user1", 123)

	usage, ok := tracker.GetUsage("user1")
	assert.True(t, ok)
	assert.Equal(t, int64(123), usage)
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

// Tests how limiters that share a prioritizer are affected by each other. See issue #156.
func TestPriorityLimiter_CanAcquirePermitWithSharedPrioritizer(t *testing.T) {
	// Given two limiters that queue up to 2 executions before they're overloaded, and 4 at most
	setup := func(t *testing.T) (p *internal.BasePrioritizer[*queueStats], a, b *priorityLimiter[any], fill func(l *priorityLimiter[any], queued int)) {
		p = NewPrioritizer().(*internal.BasePrioritizer[*queueStats])
		newLimiter := func(limit uint) *priorityLimiter[any] {
			return NewBuilder[any]().WithLimits(limit, limit, limit).WithQueueing(2, 4).BuildPrioritized(p).(*priorityLimiter[any])
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		return p, newLimiter(1), newLimiter(1), func(l *priorityLimiter[any], queued int) {
			for range l.Limit() {
				shouldAcquireWithPriority(t, l, priority.High)
			}
			for i := range queued {
				go l.AcquirePermitWithPriority(ctx, priority.High)
				assertQueued(t, l, i+1)
			}
		}
	}
	ctx := context.Background()

	t.Run("should not reject when only another limiter is overloaded", func(t *testing.T) {
		p, a, b, fill := setup(t)
		fill(a, 3)
		p.RejectionThresh.Store(200)

		assert.False(t, a.CanAcquirePermitWithPriority(ctx, priority.Low))
		assert.True(t, a.CanAcquirePermitWithPriority(ctx, priority.High))
		assert.True(t, b.CanAcquirePermitWithPriority(ctx, priority.Low))
	})

	t.Run("should use same threshold when both limiters are full", func(t *testing.T) {
		p, a, b, fill := setup(t)
		fill(a, 3)
		fill(b, 0)
		p.RejectionThresh.Store(200)

		for _, l := range []*priorityLimiter[any]{a, b} {
			assert.False(t, l.CanAcquirePermitWithPriority(ctx, priority.Low))
			assert.True(t, l.CanAcquirePermitWithPriority(ctx, priority.High))
		}
	})

	t.Run("should not queue more than each limiter's max", func(t *testing.T) {
		_, a, b, fill := setup(t)
		fill(a, 4)

		assert.False(t, a.CanAcquirePermitWithPriority(ctx, priority.High))
		assert.True(t, b.CanAcquirePermitWithPriority(ctx, priority.High))
	})

	t.Run("should base rejection rate on the most overloaded limiter", func(t *testing.T) {
		p, a, _, fill := setup(t)
		NewBuilder[any]().WithLimits(100, 100, 100).BuildPrioritized(p)
		fill(a, 3)

		p.Calibrate()
		assert.Equal(t, .5, p.RejectionRate())
	})
}

// Asserts that queued executions are admitted by priority, and in FIFO order within a priority.
func TestPriorityLimiter_QueuesByPriority(t *testing.T) {
	tests := []struct {
		name    string
		acquire func(limiter PriorityLimiter[any], level int) (Permit, error)
	}{
		{"with level", func(limiter PriorityLimiter[any], level int) (Permit, error) {
			return limiter.AcquirePermitWithLevel(context.Background(), level)
		}},
		{"with max wait", func(limiter PriorityLimiter[any], level int) (Permit, error) {
			return limiter.AcquirePermitWithMaxWait(priority.ContextWithLevel(context.Background(), level), time.Minute)
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Given a full limiter with queued executions
			limiter := NewBuilder[any]().WithLimits(1, 1, 1).WithQueueing(10, 10).BuildPrioritized(NewPrioritizer())
			permit := shouldAcquireWithPriority(t, limiter, priority.Low)
			type admission struct {
				level  int
				permit Permit
			}
			admitted := make(chan admission)
			for i, level := range []int{250, 301, 50, 350, 499, 299} {
				go func() {
					if permit, err := tc.acquire(limiter, level); err == nil {
						admitted <- admission{level, permit}
					}
				}()
				assertQueued(t, limiter, i+1)
			}

			// When / Then assert entries are admitted by priority, then FIFO
			for _, expected := range []int{499, 301, 350, 250, 299, 50} {
				permit.Drop()
				next := <-admitted
				assert.Equal(t, expected, next.level)
				permit = next.permit
			}
		})
	}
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

// Asserts that checkPermit only records rejected levels, since admitted levels are recorded when acquiring a permit.
func TestPriorityLimiter_CheckPermitRecordsRejectedLevels(t *testing.T) {
	p := NewPrioritizer().(*internal.BasePrioritizer[*queueStats])
	limiter := NewBuilder[any]().WithLimits(1, 1, 1).BuildPrioritized(p).(*priorityLimiter[any])
	shouldAcquireWithPriority(t, limiter, priority.High) // fill the limiter
	p.RejectionThresh.Store(200)

	assert.ErrorIs(t, limiter.checkPermit(priority.ContextWithLevel(context.Background(), 100)), ErrExceeded)
	assert.NoError(t, limiter.checkPermit(priority.ContextWithLevel(context.Background(), 300)))

	assert.Equal(t, 100, p.LevelTracker.GetLevel(1), "only the rejected level should be recorded")
}

func shouldAcquireWithPriority[R any](t *testing.T, limiter PriorityLimiter[R], priority priority.Priority) Permit {
	permit, err := limiter.AcquirePermitWithPriority(context.Background(), priority)
	require.NotNil(t, permit)
	require.NoError(t, err)
	return permit
}
