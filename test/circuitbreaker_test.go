package test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/circuitbreaker"
	"github.com/failsafe-go/failsafe-go/internal/policytesting"
	"github.com/failsafe-go/failsafe-go/internal/testutil"
	"github.com/failsafe-go/failsafe-go/retrypolicy"
)

func TestCircuitBreaker(t *testing.T) {
	t.Run("should reject initial execution when circuit open", func(t *testing.T) {
		// Given
		cb := circuitbreaker.NewWithDefaults[any]()
		cb.Open()

		// When / Then
		testutil.Test[any](t).
			With(cb).
			Run(testutil.RunFn(testutil.ErrInvalidArgument)).
			AssertFailure(1, 0, circuitbreaker.ErrOpen, func() {
				assert.True(t, cb.IsOpen())
			})
	})

	// Should return ErrOpen when max half-open executions are occurring.
	t.Run("should reject excessive attempts when breaker half-open", func(t *testing.T) {
		// Given
		cb := circuitbreaker.NewBuilder[any]().WithSuccessThreshold(3).Build()
		cb.HalfOpen()
		waiter := testutil.NewWaiter()

		for range 3 {
			go func() {
				failsafe.With(cb).Run(func() error {
					waiter.Resume()
					time.Sleep(1 * time.Minute)
					return nil
				})
			}()
		}

		// Assert that the breaker does not allow any more executions at the moment
		waiter.AwaitWithTimeout(3, 10*time.Second)
		for range 5 {
			assert.ErrorIs(t, circuitbreaker.ErrOpen, failsafe.With(cb).Run(testutil.NoopFn))
		}
	})

	// Tests the handling of a circuit breaker with no failure conditions.
	t.Run("without conditions", func(t *testing.T) {
		// Given
		cb1 := circuitbreaker.NewBuilder[any]().WithDelay(0).Build()

		//	When / Then
		testutil.Test[any](t).
			With(cb1).
			Run(testutil.RunFn(testutil.ErrInvalidArgument)).
			AssertFailure(1, 1, testutil.ErrInvalidArgument, func() {
				assert.True(t, cb1.IsOpen())
			})

		// Given
		cb2 := circuitbreaker.NewBuilder[bool]().WithDelay(0).Build()
		var counter int
		retryPolicy := retrypolicy.NewWithDefaults[bool]()
		before := func() {
			counter = 0
		}

		// When / Then
		testutil.Test[bool](t).
			With(retryPolicy).
			Before(before).
			Get(func(execution failsafe.Execution[bool]) (bool, error) {
				counter++
				if counter < 3 {
					return false, testutil.ErrInvalidArgument
				}
				return true, nil
			}).
			AssertSuccess(3, 3, true, func() {
				assert.True(t, cb2.IsClosed())
			})
	})

	t.Run("should return ErrOpen after failures exceeded", func(t *testing.T) {
		// Given
		cb := circuitbreaker.NewBuilder[bool]().
			WithFailureThreshold(2).
			HandleResult(false).
			WithDelay(10 * time.Second).
			Build()

		// When
		failsafe.With(cb).Get(testutil.GetFalseFn)
		failsafe.With(cb).Get(testutil.GetFalseFn)

		// Then
		testutil.Test[bool](t).
			With(cb).
			Get(testutil.GetFn(true, nil)).
			AssertFailure(1, 0, circuitbreaker.ErrOpen, func() {
				assert.True(t, cb.IsOpen())
			})
	})

	// Tests a scenario where CircuitBreaker rejects some retried executions, which prevents the user's Supplier from being called.
	t.Run("with rejected retries", func(t *testing.T) {
		// Given
		rpStats := &policytesting.Stats{}
		rp := policytesting.WithRetryStats(retrypolicy.NewBuilder[any]().WithMaxAttempts(7), rpStats).Build()
		cb := circuitbreaker.NewBuilder[any]().WithFailureThreshold(3).Build()
		before := func() {
			rpStats.Reset()
			policytesting.Reset(cb)
		}

		// When / Then
		testutil.Test[any](t).
			With(rp, cb).
			Before(before).
			Run(testutil.RunFn(testutil.ErrInvalidArgument)).
			AssertFailure(7, 3, circuitbreaker.ErrOpen, func() {
				assert.Equal(t, 7, rpStats.Executions())
				assert.Equal(t, 6, rpStats.Retries())
				assert.Equal(t, uint(3), cb.Metrics().Executions())
				assert.Equal(t, uint(3), cb.Metrics().Failures())
			})
	})

	// Tests circuit breaker time based failure thresholding state transitions.
	testutil.SyncRun(t, "should support time based failure threshold", func(t *testing.T) {
		// Given
		cb := circuitbreaker.NewBuilder[bool]().
			WithFailureThresholdPeriod(2, 200*time.Millisecond).
			WithDelay(0).
			HandleResult(false).
			Build()
		executor := failsafe.With(cb)

		// When / Then
		executor.Get(testutil.GetFalseFn)
		executor.Get(testutil.GetTrueFn)
		// Force results to roll off
		time.Sleep(210 * time.Millisecond)
		executor.Get(testutil.GetFalseFn)
		executor.Get(testutil.GetTrueFn)
		// Force result to another bucket
		time.Sleep(50 * time.Millisecond)
		assert.True(t, cb.IsClosed())
		executor.Get(testutil.GetFalseFn)
		assert.True(t, cb.IsOpen())
		executor.Get(testutil.GetFalseFn)
		assert.True(t, cb.IsHalfOpen())
		// Half-open -> Open
		executor.Get(testutil.GetFalseFn)
		assert.True(t, cb.IsOpen())
		executor.Get(testutil.GetFalseFn)
		assert.True(t, cb.IsHalfOpen())
		// Half-open -> Closed
		executor.Get(testutil.GetTrueFn)
		assert.True(t, cb.IsClosed())
	})

	// Tests circuit breaker time based failure rate thresholding state transitions.
	testutil.SyncRun(t, "should support time based failure rate thresholding", func(t *testing.T) {
		// Given
		cb := circuitbreaker.NewBuilder[bool]().
			WithFailureRateThreshold(.5, 3, 200*time.Millisecond).
			WithDelay(0).
			HandleResult(false).
			Build()
		executor := failsafe.With(cb)

		// When / Then
		executor.Get(testutil.GetFalseFn)
		executor.Get(testutil.GetTrueFn)
		// Force results to roll off
		time.Sleep(210 * time.Millisecond)
		executor.Get(testutil.GetFalseFn)
		executor.Get(testutil.GetTrueFn)
		// Force result to another bucket
		time.Sleep(50 * time.Millisecond)
		executor.Get(testutil.GetTrueFn)
		assert.True(t, cb.IsClosed())
		executor.Get(testutil.GetFalseFn)
		assert.True(t, cb.IsOpen())
		executor.Get(testutil.GetFalseFn)
		assert.True(t, cb.IsHalfOpen())
		executor.Get(testutil.GetFalseFn)
		// Half-open -> Open
		executor.Get(testutil.GetFalseFn)
		assert.True(t, cb.IsOpen())
		executor.Get(testutil.GetFalseFn)
		assert.True(t, cb.IsHalfOpen())
		executor.Get(testutil.GetTrueFn)
		// Half-open -> close
		executor.Get(testutil.GetTrueFn)
		assert.True(t, cb.IsClosed())
	})

	t.Run("support call OnOpen listener", func(t *testing.T) {
		t.Run("without context", func(t *testing.T) {
			// Given
			var called bool
			cb := circuitbreaker.NewBuilder[bool]().
				WithFailureThresholdRatio(1, 2).
				OnOpen(func(e circuitbreaker.StateChangedEvent) {
					called = true
					assert.Equal(t, uint(1), e.Metrics().Failures())
					assert.Equal(t, uint(1), e.Metrics().Successes())
					assert.Equal(t, context.Background(), e.Context())
				}).
				Build()

			// When / Then
			cb.RecordSuccess()
			cb.RecordFailure()
			assert.True(t, called)
		})

		t.Run("with context", func(t *testing.T) {
			// Given
			var called bool
			ctx, _ := context.WithCancel(context.Background())
			cb := circuitbreaker.NewBuilder[any]().
				WithFailureThreshold(1).
				OnOpen(func(e circuitbreaker.StateChangedEvent) {
					called = true
					assert.Equal(t, ctx, e.Context())
				}).
				Build()

			// When / Then
			_, _ = failsafe.With(cb).
				WithContext(ctx).
				GetWithExecution(testutil.GetFn[any](nil, testutil.ErrInvalidArgument))
			assert.True(t, called)
		})
	})

	t.Run("should call OnClose listener", func(t *testing.T) {
		// Given
		var called bool
		cb := circuitbreaker.NewBuilder[bool]().
			WithSuccessThresholdRatio(3, 5).
			OnClose(func(e circuitbreaker.StateChangedEvent) {
				called = true
				assert.Equal(t, uint(2), e.Metrics().Failures())
				assert.Equal(t, uint(3), e.Metrics().Successes())
			}).
			Build()

		// When
		cb.HalfOpen()

		cb.RecordFailure()
		cb.RecordFailure()
		cb.RecordSuccess()
		cb.RecordSuccess()
		cb.RecordSuccess()

		// Then
		assert.True(t, called)
	})
}

func BenchmarkTimedCircuitBreakerConstruction(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = circuitbreaker.NewBuilder[any]().
			WithDelay(time.Minute).
			WithFailureThresholdPeriod(10, time.Minute).
			Build()
	}
}

// Should not release a half-open permit for an execution that was admitted in an earlier state.
// A permit acquired in an earlier breaker state must not free a permit of the
// current one.
func TestCircuitBreakerShouldNotReleaseHalfOpenPermitForEarlierState(t *testing.T) {
	newBreaker := func() circuitbreaker.CircuitBreaker[any] {
		return circuitbreaker.NewBuilder[any]().
			WithFailureThreshold(1).
			WithSuccessThreshold(2).
			WithDelay(50 * time.Millisecond).
			Build()
	}

	// openBreaker fails one execution and waits out the delay, leaving the
	// breaker ready to hand out its half-open permits.
	openBreaker := func(cb circuitbreaker.CircuitBreaker[any]) {
		assert.ErrorIs(t, failsafe.With[any](cb).Run(func() error { return testutil.ErrInvalidArgument }), testutil.ErrInvalidArgument)
		time.Sleep(60 * time.Millisecond)
	}

	// startTrial runs one execution in its own goroutine, and returns a channel
	// closed once it started and one closed once it finished.
	startTrial := func(cb circuitbreaker.CircuitBreaker[any], release chan struct{}, err error) (started, done chan struct{}) {
		started = make(chan struct{})
		done = make(chan struct{})
		go func() {
			defer close(done)
			failsafe.With[any](cb).Run(func() error {
				close(started)
				<-release
				return err
			})
		}()
		return started, done
	}

	// holdBothPermits starts two trials that take both half-open permits and
	// keeps them in flight until the returned function is called.
	holdBothPermits := func(cb circuitbreaker.CircuitBreaker[any]) (release func()) {
		releaseTrials := make(chan struct{})
		running := make(chan struct{}, 2)
		done := make(chan struct{})
		go func() {
			defer close(done)
			var wg sync.WaitGroup
			for range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					failsafe.With[any](cb).Run(func() error {
						running <- struct{}{}
						<-releaseTrials
						return nil
					})
				}()
			}
			wg.Wait()
		}()
		<-running
		<-running
		assert.True(t, cb.IsHalfOpen())
		return func() {
			close(releaseTrials)
			<-done
		}
	}

	t.Run("should not release a half-open permit for an execution admitted while closed", func(t *testing.T) {
		// Given
		cb := newBreaker()
		releaseEarlier := make(chan struct{})
		earlierStarted, earlierDone := startTrial(cb, releaseEarlier, nil)
		<-earlierStarted
		openBreaker(cb)
		release := holdBothPermits(cb)

		// When the execution admitted while closed succeeds
		close(releaseEarlier)
		<-earlierDone

		// Then it must not free a half-open permit
		assert.ErrorIs(t, failsafe.With[any](cb).Run(func() error { return nil }), circuitbreaker.ErrOpen)
		assert.True(t, cb.IsHalfOpen())

		release()
	})

	t.Run("should not release a half-open permit for a trial of an earlier half-open period", func(t *testing.T) {
		// Given
		cb := newBreaker()
		openBreaker(cb)

		// The first half-open period: one trial fails and re-opens the breaker, the other is left running
		failingRelease := make(chan struct{})
		earlierRelease := make(chan struct{})
		failingStarted, failingDone := startTrial(cb, failingRelease, testutil.ErrInvalidArgument)
		earlierStarted, _ := startTrial(cb, earlierRelease, nil)
		<-failingStarted
		<-earlierStarted
		close(failingRelease)
		<-failingDone
		assert.True(t, cb.IsOpen())
		time.Sleep(60 * time.Millisecond)

		// The second half-open period takes both permits
		release := holdBothPermits(cb)

		// When the trial of the first half-open period succeeds
		close(earlierRelease)
		time.Sleep(20 * time.Millisecond)

		// Then it must not free a permit of the second half-open period
		assert.ErrorIs(t, failsafe.With[any](cb).Run(func() error { return nil }), circuitbreaker.ErrOpen)

		release()
	})
}
