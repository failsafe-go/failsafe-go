package adaptivelimiter

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/failsafe-go/failsafe-go/internal"
	"github.com/failsafe-go/failsafe-go/priority"
)

// Tests that a rejection rate is computed as expected based on queue sizes.
func TestPrioritizer_Calibrate(t *testing.T) {
	p := NewPrioritizer()
	limiter := NewBuilder[any]().
		WithLimits(1, 10, 1).
		WithRecentWindow(time.Second, time.Second, 10).
		WithQueueing(2, 4).
		BuildPrioritized(p).(*priorityLimiter[any])

	acquire := func() {
		go limiter.AcquirePermitWithPriority(context.Background(), priority.Low)
	}

	permit, err := limiter.AcquirePermitWithPriority(context.Background(), priority.Low)
	assert.NoError(t, err)
	acquire()
	assertQueued(t, limiter, 1)
	acquire()
	assertQueued(t, limiter, 2)
	acquire()
	assertQueued(t, limiter, 3)
	acquire()
	assertQueued(t, limiter, 4)
	permit.Record()

	p.Calibrate()
	assert.Equal(t, .5, p.RejectionRate())
	assert.True(t, p.RejectionThreshold() > 0 && p.RejectionThreshold() < 200, "low priority execution should be rejected")
}

// Tests that the rejection rate is smoothed when a queue alternates between full and empty.
func TestPrioritizer_CalibrateSmoothsRejectionRate(t *testing.T) {
	stats := &queueStats{rejectionThreshold: 20, maxQueue: 30}
	p := NewPrioritizer().(*internal.BasePrioritizer[*queueStats])
	p.Register(func() *queueStats { return stats })
	calibrate := func(queued int) float64 {
		stats.queued = queued
		p.Calibrate()
		return p.RejectionRate()
	}

	for range 20 {
		calibrate(30)
		calibrate(0)
	}
	assert.InDelta(t, .6, calibrate(30), .01)
	assert.InDelta(t, .4, calibrate(0), .01)

	// The rate should return to 0 when the queue stays empty
	for range 20 {
		calibrate(0)
	}
	assert.Equal(t, 0.0, p.RejectionRate())
}

func TestPrioritizer_WithLogger(t *testing.T) {
	// Given
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))
	p := NewPrioritizerBuilder().WithLogger(logger).Build()
	NewBuilder[any]().BuildPrioritized(p) // Register limiter with prioritizer

	// When
	p.Calibrate()

	// Then
	assert.Contains(t, buf.String(), "prioritizer calibration")
}

func TestPrioritizer_ScheduleCalibrations(t *testing.T) {
	// Given
	p := NewPrioritizer()
	limiter := NewBuilder[any]().
		WithLimits(1, 1, 1).
		WithQueueing(1, 2).
		BuildPrioritized(p)
	shouldAcquireWithPriority(t, limiter, priority.Low)    // fill the limiter
	go shouldAcquireWithPriority(t, limiter, priority.Low) // fill the queue
	go shouldAcquireWithPriority(t, limiter, priority.Low) // fill the queue
	assertQueued(t, limiter, 2)

	// When
	cancel := p.ScheduleCalibrations(context.Background(), 10*time.Millisecond)
	defer cancel()
	// Wait for calibration
	time.Sleep(50 * time.Millisecond)

	// Then
	assert.Greater(t, p.RejectionRate(), 0.0)
	assert.GreaterOrEqual(t, p.RejectionThreshold(), 100)
	assert.LessOrEqual(t, p.RejectionThreshold(), 199)
}

func TestPrioritizer_CalibrateWithoutLimiters(t *testing.T) {
	p := NewPrioritizer()
	p.Calibrate()

	assert.Equal(t, 0.0, p.RejectionRate())
	assert.Equal(t, 0, p.RejectionThreshold())
}

// Tests that the most overloaded limiter's stats are used, regardless of the spare capacity in other limiters.
func TestMostOverloaded(t *testing.T) {
	statsFn := func(stats *queueStats) func() *queueStats {
		return func() *queueStats { return stats }
	}
	idle := &queueStats{limit: 100, queued: 0, rejectionThreshold: 200, maxQueue: 300}
	slightlyOverloaded := &queueStats{limit: 20, queued: 45, rejectionThreshold: 40, maxQueue: 60}
	overloaded := &queueStats{limit: 5, queued: 14, rejectionThreshold: 10, maxQueue: 15}

	result := mostOverloaded([]func() *queueStats{statsFn(idle), statsFn(overloaded), statsFn(slightlyOverloaded)})
	assert.Equal(t, overloaded, result)
	assert.Equal(t, .8, result.ComputeRejectionRate())

	assert.Equal(t, 0.0, mostOverloaded([]func() *queueStats{statsFn(idle)}).ComputeRejectionRate())
}
