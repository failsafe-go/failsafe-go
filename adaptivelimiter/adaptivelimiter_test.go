package adaptivelimiter

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/failsafe-go/failsafe-go/internal/testutil"
	"github.com/failsafe-go/failsafe-go/internal/util"
	"github.com/failsafe-go/failsafe-go/priority"
)

func TestAdaptiveLimiter_Defaults(t *testing.T) {
	t.Run("should initialize limit", func(t *testing.T) {
		limiter := NewBuilder[any]().Build()
		assert.Equal(t, 200, limiter.Limit())
	})

	t.Run("should initialize specific limit", func(t *testing.T) {
		limiter := NewBuilder[any]().WithLimits(1, 10, 5).Build()
		assert.Equal(t, 5, limiter.Limit())
	})

	t.Run("should initialize empty", func(t *testing.T) {
		limiter := NewBuilder[any]().Build().(*adaptiveLimiter[any])
		assert.Equal(t, 0.0, limiter.recentRTT.Count())
		assert.Equal(t, 0.0, limiter.baselineRTT.Value())
		assert.Equal(t, 0, limiter.Inflight())
		assert.Equal(t, 0, limiter.MaxInflight())
		assert.Equal(t, 0, limiter.Queued())
	})
}

func TestAdaptiveLimiter_AcquirePermitAndRecord(t *testing.T) {
	limiter := NewBuilder[any]().WithLimits(1, 20, 1).Build()

	permit, err := limiter.AcquirePermit(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, 1, limiter.Inflight())
	permit.Record()
	assert.Equal(t, 0, limiter.Inflight())
}

func TestAdaptiveLimiter_AcquirePermitWithMaxWaitAndRecord(t *testing.T) {
	limiter := NewBuilder[any]().WithLimits(1, 20, 1).Build()

	permit, err := limiter.AcquirePermitWithMaxWait(context.Background(), 0)
	assert.NoError(t, err)
	assert.Equal(t, 1, limiter.Inflight())
	permit.Record()
	assert.Equal(t, 0, limiter.Inflight())
}

func TestAdaptiveLimiter_TryAcquirePermitAndRecord(t *testing.T) {
	limiter := NewBuilder[any]().WithLimits(1, 20, 1).Build()

	permit, ok := limiter.TryAcquirePermit()
	assert.True(t, ok)
	assert.Equal(t, 1, limiter.Inflight())
	_, ok = limiter.TryAcquirePermit()
	assert.False(t, ok)
	permit.Record()
	assert.Equal(t, 0, limiter.Inflight())
}

func TestAdaptiveLimiter_CanAcquirePermit(t *testing.T) {
	limiter := NewBuilder[any]().WithLimits(1, 20, 1).Build()

	assert.True(t, limiter.CanAcquirePermit())
	permit, err := limiter.AcquirePermit(context.Background())
	assert.NoError(t, err)
	assert.False(t, limiter.CanAcquirePermit())
	permit.Record()
	assert.True(t, limiter.CanAcquirePermit())
}

// Asserts that queued executions are counted.
func TestAdaptiveLimiter_Queued(t *testing.T) {
	limiter := NewBuilder[any]().WithLimits(1, 20, 1).Build()
	permit, err := limiter.AcquirePermit(context.Background())
	assert.NoError(t, err)

	acquireAsync(limiter)
	assertQueued(t, limiter, 1)
	permit.Record()
	assert.Equal(t, 0, limiter.Queued())
}

func TestAdaptiveLimiter_record(t *testing.T) {
	createLimiter := func() (*adaptiveLimiter[any], time.Time) {
		limiter := NewBuilder[any]().WithLimits(1, 1000, 20).Build().(*adaptiveLimiter[any])
		now := time.UnixMilli(0)
		limiter.nextUpdateTime = now
		limiter.WithRecentWindow(time.Second, time.Second, 1)
		for range warmupSamples {
			limiter.baselineRTT.Add(float64(time.Second))
		}
		return limiter, now
	}

	recordFn := func(limiter *adaptiveLimiter[any], startTime time.Time, rtt time.Duration, inflight int) time.Time {
		// Simulate recording a sample after 2 seconds
		now := startTime.Add(2 * time.Second)
		assert.NoError(t, limiter.semaphore.Acquire(context.Background()))
		limiter.record(now, rtt, inflight, false)
		return now
	}

	t.Run("should smooth and filter RTTs", func(t *testing.T) {
		limiter, now := createLimiter()

		now = recordFn(limiter, now, 100*time.Millisecond, 10)
		now = recordFn(limiter, now, 300*time.Millisecond, 10)
		now = recordFn(limiter, now, 200*time.Millisecond, 10)
		now = recordFn(limiter, now, 200*time.Millisecond, 10)
		now = recordFn(limiter, now, 250*time.Millisecond, 10)

		assert.Equal(t, float64(200*time.Millisecond), limiter.medianFilter.Median())
		assert.Equal(t, float64(200*time.Millisecond), limiter.smoothedRecentRTT.Value())
	})

	t.Run("should increase limit", func(t *testing.T) {
		limiter, now := createLimiter()

		now = recordFn(limiter, now, time.Second, 10) // queue size 0
		assert.Equal(t, 21, limiter.Limit())

		now = recordFn(limiter, now, 500*time.Millisecond, 10) // queue size -6
		assert.Equal(t, 22, limiter.Limit())
	})

	t.Run("should not decrease limit when slow executions become more common", func(t *testing.T) {
		limiter := NewBuilder[any]().WithLimits(1, 1000, 20).Build().(*adaptiveLimiter[any])
		now := time.Now()
		recordWindows := func(windows, slow int) {
			for range windows {
				now = now.Add(2 * time.Second)
				for i := range 50 {
					rtt := 10 * time.Millisecond
					if i < slow {
						rtt = 50 * time.Millisecond
					}
					assert.NoError(t, limiter.semaphore.Acquire(context.Background()))
					limiter.record(now, rtt, 20, false)
				}
			}
		}
		recordWindows(20, 2)
		limit := limiter.Limit()
		recordWindows(20, 10)
		assert.GreaterOrEqual(t, limiter.Limit(), limit)
	})

	t.Run("should decrease limit when some executions are overloaded", func(t *testing.T) {
		limiter := NewBuilder[any]().WithLimits(1, 1000, 20).Build().(*adaptiveLimiter[any])
		now := time.Now()
		for range 200 {
			now = now.Add(2 * time.Second)
			inflight := limiter.Limit() // Always full
			for i := range 50 {
				rtt := 10 * time.Millisecond
				if i < 10 {
					rtt = 100 * time.Millisecond * time.Duration(max(40, inflight)) / 40 // Out of connections at 40 inflight
				}
				assert.NoError(t, limiter.semaphore.Acquire(context.Background()))
				limiter.record(now, rtt, inflight, false)
			}
		}
		assert.InDelta(t, 40, limiter.Limit(), 20)
	})

	t.Run("should decrease limit", func(t *testing.T) {
		limiter, now := createLimiter()

		now = recordFn(limiter, now, 2*time.Second, 10) // queue size 10
		assert.Equal(t, 19, limiter.Limit())

		now = recordFn(limiter, now, 2*time.Second, 10) // queue size 9
		assert.Equal(t, 18, limiter.Limit())
	})

	t.Run("should hold limit", func(t *testing.T) {
		limiter, now := createLimiter()

		now = recordFn(limiter, now, 1300*time.Millisecond, 10) // queue size 5
		assert.Equal(t, 20, limiter.Limit())

		now = recordFn(limiter, now, 1300*time.Millisecond, 10) // queue size 5
		assert.Equal(t, 20, limiter.Limit())
	})
}

func TestAdaptiveLimiter_MaxLimitStabilizationWindow(t *testing.T) {
	createStabilizedLimiter := func(window time.Duration) (*adaptiveLimiter[any], time.Time) {
		limiter := NewBuilder[any]().
			WithLimits(1, 1000, 20).
			WithMaxLimitFactor(1.5).
			WithMaxLimitStabilizationWindow(window).
			Build().(*adaptiveLimiter[any])
		now := time.UnixMilli(0)
		limiter.nextUpdateTime = now
		limiter.WithRecentWindow(time.Second, time.Second, 1)
		for range warmupSamples {
			limiter.baselineRTT.Add(float64(time.Second))
		}
		return limiter, now
	}

	recordFn := func(limiter *adaptiveLimiter[any], startTime time.Time, rtt time.Duration, inflight int) time.Time {
		now := startTime.Add(2 * time.Second)
		assert.NoError(t, limiter.semaphore.Acquire(context.Background()))
		limiter.record(now, rtt, inflight, false)
		return now
	}

	t.Run("should prevent max limit decrease on inflight dip", func(t *testing.T) {
		limiter, now := createStabilizedLimiter(5 * time.Minute)

		now = recordFn(limiter, now, time.Second, 20)
		assert.Equal(t, 21, limiter.Limit())
		assert.Equal(t, 20, limiter.maxInflightWindow.Value())

		// Record a lower value
		now = recordFn(limiter, now, time.Second, 5)
		assert.Equal(t, 22, limiter.Limit()) // Limit increases
		assert.Equal(t, 20, limiter.maxInflightWindow.Value())
	})

	t.Run("should decrease on inflight dip without stabilization", func(t *testing.T) {
		limiter, now := createStabilizedLimiter(0) // No stabilization

		now = recordFn(limiter, now, time.Second, 20)
		assert.Equal(t, 21, limiter.Limit())
		assert.Equal(t, 0, limiter.maxInflightWindow.Value())

		// Record a lower value
		now = recordFn(limiter, now, time.Second, 5)
		assert.Equal(t, 19, limiter.Limit()) // Limit decreases
	})

	t.Run("should decrease after stabilization window expires", func(t *testing.T) {
		limiter, now := createStabilizedLimiter(10 * time.Second)

		now = recordFn(limiter, now, time.Second, 20)
		assert.Equal(t, 21, limiter.Limit())
		assert.Equal(t, 20, limiter.maxInflightWindow.Value())

		now = now.Add(10 * time.Second)
		now = recordFn(limiter, now, time.Second, 5)
		assert.Equal(t, 19, limiter.Limit()) // Limit decreases
		assert.Equal(t, 5, limiter.maxInflightWindow.Value())
	})
}

func TestAdaptiveLimiter_BuilderValidation(t *testing.T) {
	t.Run("should panic on invalid WithRecentWindow", func(t *testing.T) {
		assert.Panicsf(t, func() {
			NewBuilder[any]().WithRecentWindow(time.Minute, time.Second, 1)
		}, "expected panic with invalid recent window")
	})

	t.Run("should panic on invalid WithRecentQuantile", func(t *testing.T) {
		assert.Panicsf(t, func() {
			NewBuilder[any]().WithRecentQuantile(-1)
		}, "expected panic with invalid sample recentQuantile")
	})

	t.Run("should panic on invalid WithLimits", func(t *testing.T) {
		tests := []struct {
			name    string
			min     uint
			max     uint
			initial uint
		}{
			{"min greater than max", 2, 2, 1},
			{"initial less than min", 1, 2, 0},
			{"initial greater than max", 1, 2, 3},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Panicsf(t, func() {
					NewBuilder[any]().WithLimits(tt.min, tt.max, tt.initial)
				}, "expected panic with invalid limits")
			})
		}
	})

	t.Run("should panic on invalid WithMaxLimitFactor", func(t *testing.T) {
		assert.Panicsf(t, func() {
			NewBuilder[any]().WithMaxLimitFactor(.5)
		}, "expected panic with invalid max limit factor")
	})

	t.Run("should panic on negative WithMaxLimitStabilizationWindow", func(t *testing.T) {
		assert.Panicsf(t, func() {
			NewBuilder[any]().WithMaxLimitStabilizationWindow(-time.Second)
		}, "expected panic with negative stabilization window")
	})

	t.Run("should panic on invalid WithQueueing", func(t *testing.T) {
		tests := []struct {
			name    string
			initial float64
			max     float64
		}{
			{"initial < 1", .5, 2},
			{"max < 1", 2, .5},
			{"initial greater than max", 2, 1},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Panicsf(t, func() {
					NewBuilder[any]().WithQueueing(tt.initial, tt.max)
				}, "expected panic with invalid limits")
			})
		}
	})
}

func TestAdaptiveLimiter_WithLogger(t *testing.T) {
	// Given
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))
	limiter := NewBuilder[any]().
		WithLimits(1, 100, 5).
		WithRecentWindow(time.Millisecond, time.Second, 1).
		WithLogger(logger).
		Build().(*adaptiveLimiter[any])

	// When
	permit, err := limiter.AcquirePermit(context.Background())
	assert.NoError(t, err)
	permit.Record()

	// Then
	assert.Contains(t, buf.String(), "limit update")
}

func TestAdaptiveLimiter_logLimit(t *testing.T) {
	lastLog := func(rtt func(inflight float64) float64) string {
		var buf bytes.Buffer
		limiter := NewBuilder[any]().
			WithLimits(1, 1000, 20).
			WithLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))).
			Build().(*adaptiveLimiter[any])
		for _, inflight := range []int{100, 110, 120, 130, 140} {
			buf.Reset()
			meanRTT := rtt(float64(inflight))
			limiter.updateLimit(meanRTT, meanRTT, inflight, time.Now())
		}
		return buf.String()
	}

	assert.Contains(t, lastLog(func(inflight float64) float64 { return 1e6 * inflight }), "queueing=true hasCapacity=false")
	assert.Contains(t, lastLog(func(float64) float64 { return 50e6 }), "queueing=false hasCapacity=true")
	assert.Contains(t, lastLog(func(inflight float64) float64 { return 1e10 / inflight }), "queueing=false hasCapacity=false")
}

func TestAdaptiveLimiter_Reset(t *testing.T) {
	// Given
	limiter := NewBuilder[any]().WithLimits(5, 100, 10).Build().(*adaptiveLimiter[any])
	limiter.limit = 50
	limiter.recentRTT.Add(time.Millisecond*100, 5)
	limiter.baselineRTT.Add(50.0)
	limiter.smoothedRecentRTT.Add(75.0)
	limiter.medianFilter.Add(80.0)
	limiter.minRTT = 50.0
	for i := range 10 {
		limiter.rttSlope.Add(float64(i+1), float64(i+1))
	}

	// When
	limiter.Reset()

	// Then
	assert.Equal(t, 10, limiter.Limit())
	assert.Equal(t, uint(0), limiter.recentRTT.Size)
	assert.Equal(t, 0.0, limiter.recentRTT.Count())
	assert.Equal(t, 0.0, limiter.baselineRTT.Value())
	assert.Equal(t, 0.0, limiter.smoothedRecentRTT.Value())
	assert.Equal(t, 0.0, limiter.medianFilter.Median())
	assert.Equal(t, 0.0, limiter.minRTT)
	slope, _ := limiter.rttSlope.Add(1.0, 1.0)
	assert.True(t, math.IsNaN(slope))
}

func TestRecordingPermit_Record(t *testing.T) {
	limiter := NewBuilder[any]().Build().(*adaptiveLimiter[any])

	t.Run("should release semaphore and record time", func(t *testing.T) {
		clock := testutil.NewTestClock(500)
		tracker := &mockUsageTracker{}
		permit := createPermit(limiter, "user1", clock, tracker)
		assert.Equal(t, 1, limiter.Inflight())

		clock.SetTime(800)
		permit.Record()
		assert.Equal(t, 0, limiter.Inflight())
		assert.Equal(t, "user1", tracker.userID)
		assert.Equal(t, 300*time.Millisecond, time.Duration(tracker.usage))
	})
}

func TestAdaptiveLimiter_computeMaxLimit(t *testing.T) {
	t.Run("with func", func(t *testing.T) {
		limiter := NewBuilder[any]().
			WithMaxLimitFunc(func(inflight int) float64 {
				return float64(inflight) * 3.0
			}).
			Build().(*adaptiveLimiter[any])

		assert.Equal(t, float64(300), limiter.computeMaxLimit(100)) // 100 * 3 = 300
		assert.Equal(t, float64(600), limiter.computeMaxLimit(200)) // 200 * 3 = 600
	})

	t.Run("with defaults", func(t *testing.T) {
		limiter := NewWithDefaults[any]().(*adaptiveLimiter[any])

		assert.Equal(t, float64(5), limiter.computeMaxLimit(1))         // 1 * 5x = 5
		assert.Equal(t, float64(300), limiter.computeMaxLimit(100))     // 100 * 3x = 300
		assert.Equal(t, float64(15000), limiter.computeMaxLimit(10000)) // 10000 * 1.5x (floor) = 15000
	})

	t.Run("with linear scaling", func(t *testing.T) {
		limiter := NewBuilder[any]().
			WithMaxLimitFactor(5.0).
			WithMaxLimitFactorDecay(0.0, 1.2).
			Build().(*adaptiveLimiter[any])

		assert.Equal(t, float64(500), limiter.computeMaxLimit(100))  // 100 * 5 = 500
		assert.Equal(t, float64(1000), limiter.computeMaxLimit(200)) // 200 * 5 = 1000
	})

	t.Run("with logarithmic scaling", func(t *testing.T) {
		limiter := NewBuilder[any]().
			WithMaxLimitFactor(5.0).
			WithMaxLimitFactorDecay(1.0, 1.2).
			Build().(*adaptiveLimiter[any])

		assert.Equal(t, float64(40), limiter.computeMaxLimit(10))        // 10 * 4x = 40
		assert.Equal(t, float64(300), limiter.computeMaxLimit(100))      // 100 * 3x = 300
		assert.InDelta(t, float64(540), limiter.computeMaxLimit(200), 1) // 200 * 2.7x ≈ 540
		assert.Equal(t, float64(2000), limiter.computeMaxLimit(1000))    // 1000 * 2x = 2000
	})

	t.Run("should enforce minLimitFactor", func(t *testing.T) {
		limiter := NewBuilder[any]().
			WithMaxLimitFactor(5.0).
			WithMaxLimitFactorDecay(2.0, 1.2).
			Build().(*adaptiveLimiter[any])

		assert.Equal(t, float64(12000), limiter.computeMaxLimit(10000)) // 10000 * 1.2 (floor) = 12000
	})
}

type mockUsageTracker struct {
	userID string
	usage  int64
}

func (m *mockUsageTracker) RecordUsage(userID string, usage int64) {
	m.userID = userID
	m.usage = usage
}

func (m *mockUsageTracker) GetUsage(_ string) (int64, bool) {
	return 0, false
}

func (m *mockUsageTracker) GetLevel(_ string, _ priority.Priority) int {
	return 0
}

func (m *mockUsageTracker) Calibrate() {
}

func acquireAsync(limiter AdaptiveLimiter[any]) {
	go limiter.AcquirePermit(context.Background())
}

func assertQueued(t *testing.T, metrics Metrics, queued int) {
	assert.Eventually(t, func() bool {
		return metrics.Queued() == queued
	}, 300*time.Millisecond, 10*time.Millisecond)
}

func createPermit(limiter *adaptiveLimiter[any], userID string, clock util.Clock, tracker priority.UsageTracker) *recordingPermit[any] {
	limiter.semaphore.Acquire(context.Background())
	return &recordingPermit[any]{
		clock:           clock,
		limiter:         limiter,
		startTime:       clock.Now(),
		currentInflight: 1,
		userID:          userID,
		usageTracker:    tracker,
	}
}

func TestComputeChange(t *testing.T) {
	const alpha, beta = 3, 6
	tests := []struct {
		name            string
		queueSize       int
		minRTTQueueSize int
		queueing        bool
		expected        limitChange
	}{
		{"should increase when there is no queue", 0, 0, false, increase},
		{"should hold when queue is between alpha and beta", 4, 4, false, hold},
		{"should decrease when queue exceeds beta", 7, 7, false, decrease},
		{"should decrease when queueing even if baseline has drifted up", 0, 10, true, decrease},
		{"should stop decreasing when RTT is near its minimum", 0, 2, true, increase},
		{"should ignore minimum RTT when not queueing", 0, 10, false, increase},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			change, _ := computeChange(tc.queueSize, tc.minRTTQueueSize, alpha, beta, tc.queueing)
			assert.Equal(t, tc.expected, change)
		})
	}
}

// Simulates a server where RTT increases with inflight executions beyond its capacity.
func TestAdaptiveLimiter_updateLimit(t *testing.T) {
	update := func(limiter *adaptiveLimiter[any], updates int, rttAt func(inflight int) float64) {
		for range updates {
			inflight := int(limiter.limit) // Always full
			rtt := rttAt(inflight)
			filtered := limiter.smoothedRecentRTT.Add(limiter.medianFilter.Add(rtt))
			limiter.updateLimit(filtered, rtt, inflight, time.Now())
		}
	}
	newLimiter := func() *adaptiveLimiter[any] {
		return NewBuilder[any]().WithLimits(1, 200, 20).Build().(*adaptiveLimiter[any])
	}

	t.Run("should converge near capacity during a long overload", func(t *testing.T) {
		for _, capacity := range []int{12, 48, 200, 1000} {
			limiter := NewBuilder[any]().WithLimits(1, 100000, 20).Build().(*adaptiveLimiter[any])
			update(limiter, 5000, func(inflight int) float64 { return 50e6 * max(1, float64(inflight)/float64(capacity)) })
			assert.InDelta(t, capacity, limiter.Limit(), float64(capacity)/2+5)
		}
	})

	t.Run("should quickly decrease a limit that is far above capacity", func(t *testing.T) {
		limiter := NewBuilder[any]().WithLimits(1, 2000, 1000).Build().(*adaptiveLimiter[any])
		for range 20 {
			limiter.updateLimit(50e6, 50e6, 300, time.Now()) // Not full
		}
		for range 60 {
			update(limiter, 1, func(inflight int) float64 { return 50e6 * max(1, float64(inflight)/100) })
			assert.GreaterOrEqual(t, limiter.Limit(), 75)
		}
		assert.LessOrEqual(t, limiter.Limit(), 150)
	})

	t.Run("should quickly decrease unused headroom", func(t *testing.T) {
		limiter := NewBuilder[any]().WithLimits(1, 1000, 500).Build().(*adaptiveLimiter[any])
		for range 20 {
			limiter.updateLimit(50e6, 50e6, 50, time.Now()) // Max limit of 165
		}
		assert.Less(t, limiter.Limit(), 220)
		assert.Greater(t, limiter.Limit(), 165)
	})

	t.Run("should not decrease slower for overload when above the max limit", func(t *testing.T) {
		limiter := NewBuilder[any]().WithLimits(1, 1000, 500).
			WithMaxLimitFunc(func(int) float64 { return 450 }).
			Build().(*adaptiveLimiter[any])
		for range 20 {
			limiter.baselineRTT.Add(50e6)
		}
		limiter.updateLimit(500e6, 500e6, 500, time.Now())
		assert.Less(t, limiter.Limit(), 475)
	})

	t.Run("should only quickly decrease for a queue when full", func(t *testing.T) {
		limitAfter := func(inflight int) int {
			limiter := NewBuilder[any]().WithLimits(1, 1000, 200).Build().(*adaptiveLimiter[any])
			for range 20 {
				limiter.baselineRTT.Add(50e6)
			}
			limiter.updateLimit(500e6, 500e6, inflight, time.Now())
			return limiter.Limit()
		}
		assert.Less(t, limitAfter(200), 190)
		assert.Equal(t, 198, limitAfter(100))
	})

	t.Run("should quickly increase from a low limit when not queueing", func(t *testing.T) {
		limiter := NewBuilder[any]().WithLimits(1, 1000, 20).Build().(*adaptiveLimiter[any])
		update(limiter, 40, func(int) float64 { return 50e6 })
		assert.Greater(t, limiter.Limit(), 300)
	})

	t.Run("should stay near capacity after executions become slower during an overload", func(t *testing.T) {
		limiter := newLimiter()
		update(limiter, 20, func(int) float64 { return 50e6 })
		slower := func(inflight int) float64 { return 100e6 * max(1, float64(inflight)/12) }
		update(limiter, 50, slower) // Learn the new RTT
		for range 200 {
			update(limiter, 1, slower)
			assert.GreaterOrEqual(t, limiter.Limit(), 8)
			assert.LessOrEqual(t, limiter.Limit(), 30)
		}
	})

	t.Run("should quickly decrease after the baseline increases during an overload", func(t *testing.T) {
		limiter := NewBuilder[any]().WithLimits(1, 2000, 400).Build().(*adaptiveLimiter[any])
		limiter.baselineRTT.Add(100e6) // Increased from 50ms
		limiter.minRTT = 50e6
		update(limiter, 40, func(inflight int) float64 { return 50e6 * max(1, float64(inflight)/160) })
		assert.InDelta(t, 160, limiter.Limit(), 40)
	})

	t.Run("should decrease after losing capacity during an overload", func(t *testing.T) {
		serverWith := func(capacity float64) func(int) float64 {
			return func(inflight int) float64 { return 50e6 * max(1, float64(inflight)/capacity) }
		}
		for i := range 20 { // Lose capacity at different points, since the limit oscillates
			limiter := newLimiter()
			update(limiter, 100+i, serverWith(48))
			update(limiter, 100, serverWith(24))
			assert.InDelta(t, 24, limiter.Limit(), 12)
		}
	})

	t.Run("should not decrease below capacity when RTTs vary a lot", func(t *testing.T) {
		limiter := NewBuilder[any]().WithLimits(1, 200, 100).Build().(*adaptiveLimiter[any])
		rnd := rand.New(rand.NewSource(1))
		for range 500 {
			meanRTT := 50e6 * math.Exp(rnd.NormFloat64()) // Not related to inflight
			limiter.updateLimit(1e6, meanRTT, int(limiter.limit), time.Now())
			assert.Greater(t, limiter.Limit(), 30)
		}
	})

	t.Run("should not learn RTTs when full and the slope is unclear", func(t *testing.T) {
		limiter := newLimiter()
		limiter.baselineRTT.Add(50e6)
		limiter.minRTT = 50e6
		limiter.updateLimit(60e6, 60e6, 20, time.Now())
		assert.Equal(t, 50e6, limiter.baselineRTT.Value())
		assert.Equal(t, 50e6, limiter.minRTT)
	})

	t.Run("should adjust baseline when RTT increases without queueing", func(t *testing.T) {
		limiter := newLimiter()
		update(limiter, 20, func(int) float64 { return 50e6 })
		update(limiter, 100, func(int) float64 { return 200e6 })
		assert.InDelta(t, 200e6, limiter.baselineRTT.Value(), 1e6)
		assert.Greater(t, limiter.Limit(), 40)
	})

	t.Run("should gradually increase min RTT when not queueing", func(t *testing.T) {
		limiter := newLimiter()
		update(limiter, 20, func(int) float64 { return 50e6 })
		limiter.rttSlope.Reset()
		for _, inflight := range []int{100, 90, 80, 70, 60} {
			limiter.rttSlope.Add(float64(inflight), 200e6)
		}
		limiter.limit = 50
		limiter.updateLimit(200e6, 200e6, 50, time.Now()) // Full with a flat slope
		assert.InDelta(t, 80e6, limiter.minRTT, 1)
	})

	t.Run("should slowly forget an old min RTT when not full", func(t *testing.T) {
		limiter := newLimiter()
		limiter.minRTT = 50e6
		for range 60 {
			limiter.updateLimit(100e6, 100e6, 5, time.Now())
		}
		assert.InDelta(t, 55e6, limiter.minRTT, 2e6)
		for range 1500 {
			limiter.updateLimit(100e6, 100e6, 5, time.Now())
		}
		assert.Greater(t, limiter.minRTT, 95e6)
	})

	t.Run("should not increase min RTT when queueing", func(t *testing.T) {
		limiter := newLimiter()
		update(limiter, 100, func(inflight int) float64 { return 50e6 * max(1, float64(inflight)/12) })
		before := limiter.minRTT
		limiter.rttSlope.Reset()
		for inflight := 40; inflight > 30; inflight-- {
			limiter.rttSlope.Add(float64(inflight), float64(inflight)*5e6)
		}
		limiter.limit = 30
		limiter.updateLimit(150e6, 150e6, 30, time.Now())
		assert.Equal(t, before, limiter.minRTT)
	})
}
