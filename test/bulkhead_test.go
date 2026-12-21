package test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/bulkhead"
	"github.com/failsafe-go/failsafe-go/internal/policytesting"
	"github.com/failsafe-go/failsafe-go/internal/testutil"
)

func TestBulkHead(t *testing.T) {
	testutil.SyncRun(t, "should AcquirePermit after wait", func(t *testing.T) {
		// Given
		bh := bulkhead.NewBuilder[string](2).WithMaxWaitTime(time.Second).Build()
		before := func() {
			assert.True(t, bh.TryAcquirePermit())
			assert.True(t, bh.TryAcquirePermit()) // bulkhead should be full
			go func() {
				time.Sleep(200 * time.Millisecond)
				bh.ReleasePermit()
				bh.ReleasePermit() // bulkhead should be empty
			}()
		}

		// When / Then
		testutil.Test[string](t).
			With(bh).
			Before(before).
			Get(testutil.GetFn("test", nil)).
			AssertSuccess(1, 1, "test")
	})

	t.Run("when not full", func(t *testing.T) {
		// Given
		stats := &policytesting.Stats{}
		bh := policytesting.WithBulkheadStatsAndLogs(bulkhead.NewBuilder[any](2), stats, true).Build()

		// When / Then
		testutil.Test[any](t).
			With(bh).
			Reset(stats).
			Get(testutil.GetFn[any]("test", nil)).
			AssertSuccess(1, 1, "test")
	})

	t.Run("when full", func(t *testing.T) {
		// Given
		stats := &policytesting.Stats{}
		bh := policytesting.WithBulkheadStatsAndLogs(bulkhead.NewBuilder[any](2), stats, true).Build()
		assert.True(t, bh.TryAcquirePermit())
		assert.True(t, bh.TryAcquirePermit()) // bulkhead should be full

		// When / Then
		testutil.Test[any](t).
			With(bh).
			Reset(stats).
			Run(testutil.RunFn(nil)).
			AssertFailure(1, 0, bulkhead.ErrFull, func() {
				assert.Equal(t, 1, stats.Fulls())
			})
	})

	// Asserts that OnAcquired and OnReleased are called around an execution while the permit is held.
	t.Run("with permit listeners", func(t *testing.T) {
		// Given
		var events []string
		bh := bulkhead.NewBuilder[any](1).
			OnAcquired(func(e failsafe.ExecutionEvent[any]) {
				events = append(events, "acquired")
			}).
			OnReleased(func(e failsafe.ExecutionEvent[any]) {
				events = append(events, "released")
			}).
			Build()

		// When / Then
		testutil.Test[any](t).
			With(bh).
			Before(func() {
				events = nil
			}).
			Run(func(execution failsafe.Execution[any]) error {
				assert.False(t, bh.TryAcquirePermit()) // permit should be held
				events = append(events, "execution")
				return testutil.ErrInvalidState
			}).
			AssertSuccessError(1, 1, testutil.ErrInvalidState, func() {
				assert.Equal(t, []string{"acquired", "execution", "released"}, events)
				assert.True(t, bh.TryAcquirePermit()) // permit should be released
				bh.ReleasePermit()
			})
	})

	// Asserts that an exceeded maxWaitTime causes ErrFull.
	testutil.SyncRun(t, "with maxWaitTime exceeded", func(t *testing.T) {
		// Given
		bh := bulkhead.NewBuilder[any](2).WithMaxWaitTime(20 * time.Millisecond).Build()
		bh.TryAcquirePermit()
		bh.TryAcquirePermit() // bulkhead should be full

		// When / Then
		testutil.Test[any](t).
			With(bh).
			Run(testutil.RunFn(nil)).
			AssertFailure(1, 0, bulkhead.ErrFull)
	})

	// Asserts that a short maxWaitTime still allows a permit to be claimed.
	t.Run("with short maxWaitTime", func(t *testing.T) {
		// Given
		bh := bulkhead.NewBuilder[any](1).WithMaxWaitTime(1 * time.Nanosecond).Build()

		// When / Then
		testutil.Test[any](t).
			With(bh).
			Run(testutil.RunFn(nil)).
			AssertSuccess(1, 1, nil)
	})
}

func BenchmarkBulkheadConstruction(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = bulkhead.New[any](10)
	}
}

func BenchmarkBulkheadExecution(b *testing.B) {
	bh := bulkhead.New[any](10)
	for i := 0; i < b.N; i++ {
		_ = failsafe.With(bh).Run(func() error {
			return nil
		})
	}
}

// Asserts that an execution that panics releases its permit, and that the panic still reaches the caller.
func TestBulkheadShouldReleasePermitOnPanic(t *testing.T) {
	bh := bulkhead.New[any](1)
	executor := failsafe.With[any](bh)

	assert.PanicsWithValue(t, "test", func() {
		_ = executor.Run(func() error { panic("test") })
	})

	// The only permit is available again, and is released once per execution
	assert.NoError(t, executor.Run(func() error { return nil }))
	assert.True(t, bh.TryAcquirePermit())
	assert.False(t, bh.TryAcquirePermit())
}
