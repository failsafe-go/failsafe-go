package util

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestDynamicSemaphore_Acquire(t *testing.T) {
	t.Parallel()

	t.Run("should release permits to waiters", func(t *testing.T) {
		// Given
		s := NewDynamicSemaphore(1, 5)
		assert.NoError(t, s.Acquire(context.Background()))
		assert.Equal(t, 1, s.Used())

		// When
		go s.Acquire(context.Background())

		// Then
		waitForWaiters(t, s, 1)
		s.Release()
		assert.Equal(t, 1, s.Used())
		assert.Equal(t, 0, s.Waiters())
	})

	t.Run("should unblock waiters when context completed", func(t *testing.T) {
		// Given
		s := NewDynamicSemaphore(1, 5)
		assert.NoError(t, s.Acquire(context.Background()))
		ctx, cancel := context.WithCancel(context.Background())

		// When / Then
		cancel()
		assert.ErrorIs(t, s.Acquire(ctx), context.Canceled)
		assert.Equal(t, 1, s.Used())
		assert.Equal(t, 0, s.Waiters())
	})
}

func TestDynamicSemaphore_AcquireWithPriority(t *testing.T) {
	t.Parallel()

	// Fills a semaphore and adds waiters with the priorities, returning a channel that receives the index of each waiter as
	// it's unblocked.
	setup := func(t *testing.T, priorities ...int) (*DynamicSemaphore, chan int) {
		s := NewDynamicSemaphore(1, 5)
		assert.NoError(t, s.Acquire(context.Background()))
		unblocked := make(chan int, len(priorities))
		for i, priority := range priorities {
			go func() {
				if s.AcquireWithPriority(context.Background(), priority) == nil {
					unblocked <- i
				}
			}()
			waitForWaiters(t, s, i+1)
		}
		return s, unblocked
	}

	t.Run("should unblock by priority then FIFO", func(t *testing.T) {
		s, unblocked := setup(t, 1, 3, 0, 3, 4, 1)
		for i, expected := range []int{4, 1, 3, 0, 5, 2} {
			s.Release()
			assert.Equal(t, expected, <-unblocked)
			assert.Equal(t, 5-i, s.Waiters())
			assert.Equal(t, 1, s.Used())
		}
	})

	t.Run("should unblock by priority when size is increased", func(t *testing.T) {
		s, unblocked := setup(t, 0, 2, 1)
		s.SetSize(3)
		assert.ElementsMatch(t, []int{1, 2}, []int{<-unblocked, <-unblocked})
		assert.Equal(t, 1, s.Waiters())
	})

	t.Run("should skip waiters that are done", func(t *testing.T) {
		s, unblocked := setup(t, 1)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error)
		go func() {
			done <- s.AcquireWithPriority(ctx, 4)
		}()
		waitForWaiters(t, s, 2)
		assert.ErrorIs(t, s.AcquireWithPriorityAndMaxWait(context.Background(), 4, time.Millisecond), ErrWaitExceeded)
		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
		assert.Equal(t, 1, s.Waiters())

		s.Release()
		assert.Equal(t, 0, <-unblocked)
		assert.Equal(t, 0, s.Waiters())
	})
}

func TestDynamicSemaphore_AcquireWithMaxWait(t *testing.T) {
	t.Parallel()

	t.Run("should release permits to waiters", func(t *testing.T) {
		// Given
		s := NewDynamicSemaphore(1, 5)
		assert.NoError(t, s.Acquire(context.Background()))
		assert.Equal(t, 1, s.Used())

		// When
		go s.AcquireWithMaxWait(context.Background(), time.Second)

		// Then
		waitForWaiters(t, s, 1)
		s.Release()
		assert.Equal(t, 1, s.Used())
		assert.Equal(t, 0, s.Waiters())
	})

	t.Run("should unblock waiters when context completed", func(t *testing.T) {
		// Given
		s := NewDynamicSemaphore(1, 5)
		assert.NoError(t, s.Acquire(context.Background()))
		ctx, cancel := context.WithCancel(context.Background())

		// When / Then
		cancel()
		assert.ErrorIs(t, s.AcquireWithMaxWait(ctx, time.Second), context.Canceled)
		assert.Equal(t, 1, s.Used())
		assert.Equal(t, 0, s.Waiters())
	})

	t.Run("should unblock waiters when max wait time exceeded", func(t *testing.T) {
		// Given
		s := NewDynamicSemaphore(1, 5)
		assert.NoError(t, s.Acquire(context.Background()))

		// When / Then
		assert.ErrorIs(t, s.AcquireWithMaxWait(context.Background(), time.Millisecond), ErrWaitExceeded)
		assert.Equal(t, 1, s.Used())
		assert.Equal(t, 0, s.Waiters())
	})
}

func TestDynamicSemaphore_TryAcquire(t *testing.T) {
	tests := []struct {
		name     string
		size     int
		acquires int
		expected bool
	}{
		{
			name:     "when empty",
			size:     2,
			acquires: 0,
			expected: true,
		},
		{
			name:     "when partially filled",
			size:     2,
			acquires: 1,
			expected: true,
		},
		{
			name:     "when full",
			size:     2,
			acquires: 2,
			expected: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := NewDynamicSemaphore(tc.size, 5)
			for i := 0; i < tc.acquires; i++ {
				s.TryAcquire()
			}
			assert.Equal(t, tc.expected, s.TryAcquire())
		})
	}
}

func TestDynamicSemaphore_SetSize(t *testing.T) {
	t.Parallel()

	t.Run("should wake waiter when setting larger size", func(t *testing.T) {
		s := NewDynamicSemaphore(1, 5)
		assert.NoError(t, s.Acquire(context.Background()))

		go s.Acquire(context.Background())
		go s.Acquire(context.Background())

		waitForWaiters(t, s, 2)

		// Increase size which should release waiters
		s.SetSize(3)
		assert.Equal(t, 0, s.Waiters())
	})

	t.Run("should block acquires when setting smaller size", func(t *testing.T) {
		s := NewDynamicSemaphore(3, 5)
		for range 3 {
			assert.NoError(t, s.Acquire(context.Background()))
		}

		s.SetSize(1)
		for range 3 {
			s.Release()
		}

		assert.NoError(t, s.Acquire(context.Background()))

		// Should timeout while acquiring permit
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		assert.Error(t, s.Acquire(ctx))
		assert.Equal(t, 1, s.Used())
		assert.Equal(t, 0, s.Waiters())
	})
}

func TestDynamicSemaphore_IsFull(t *testing.T) {
	tests := []struct {
		name     string
		size     int
		acquires int
		expected bool
	}{
		{
			name:     "when empty",
			size:     2,
			acquires: 0,
			expected: false,
		},
		{
			name:     "when partially filled",
			size:     2,
			acquires: 1,
			expected: false,
		},
		{
			name:     "when full",
			size:     2,
			acquires: 2,
			expected: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := NewDynamicSemaphore(tc.size, 5)
			for i := 0; i < tc.acquires; i++ {
				s.TryAcquire()
			}
			assert.Equal(t, tc.expected, s.IsFull())
		})
	}
}

func TestDynamicSemaphore_Waiters(t *testing.T) {
	s := NewDynamicSemaphore(1, 5)
	assert.NoError(t, s.Acquire(context.Background()))

	wg := sync.WaitGroup{}
	wg.Add(2)
	go func() {
		_ = s.Acquire(context.Background())
		wg.Done()
	}()
	go func() {
		_ = s.Acquire(context.Background())
		wg.Done()
	}()

	waitForWaiters(t, s, 2)
	s.Release()
	assert.Equal(t, 1, s.Waiters())
	s.Release()
	assert.Equal(t, 0, s.Waiters())
	wg.Wait()
}

func waitForWaiters(t *testing.T, s *DynamicSemaphore, expectedWaiters int) {
	assert.Eventually(t, func() bool {
		return s.Waiters() == expectedWaiters
	}, 100*time.Millisecond, 10*time.Millisecond)
}
