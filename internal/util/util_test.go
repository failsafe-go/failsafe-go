package util

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	. "github.com/failsafe-go/failsafe-go/internal/testutil"
)

func TestErrorAs(t *testing.T) {
	var timeoutType interface{ Timeout() bool }
	_, pathErr := os.Open("foobar")
	_, netError := net.DialTimeout("tcp", "foobar.com:888", time.Nanosecond)

	testCases := []struct {
		name     string
		err      error
		target   any
		expected bool
	}{{
		"should not match nil error",
		nil,
		os.PathError{},
		false,
	}, {
		"should match error to struct of same type",
		pathErr,
		os.PathError{},
		true,
	}, {
		"should match error to pointer of same type",
		pathErr,
		&os.PathError{},
		true,
	}, {
		"should match error to net.Error",
		netError,
		new(net.Error),
		true,
	}, {
		"should match error to net.OpError",
		netError,
		net.OpError{},
		true,
	}, {
		"should match interface of some type",
		pathErr,
		&timeoutType,
		true,
	}, {
		"should not match composite error with different type",
		CompositeError{},
		os.PathError{},
		false,
	}, {
		"should not match composite errors with different type",
		CompositeError{nil},
		CustomError{},
		false,
	}, {
		"should match composite errors with same type",
		CompositeError{CustomError{"test"}},
		CustomError{},
		true,
	}, {
		"should match composite types with some interface",
		CompositeError{pathErr},
		&timeoutType,
		true,
	}, {
		"should not match error to different interface",
		errors.New("test"),
		&timeoutType,
		false,
	}, {
		"should not match multi error to different type",
		MultiError{},
		CustomError{},
		false,
	}, {
		"should not match multi errors to different type",
		MultiError{nil},
		CustomError{},
		false,
	}, {
		"should match multi error with some interface",
		MultiError{CompositeError{pathErr}},
		&timeoutType,
		true,
	}, {
		"should match multi error with matching type",
		MultiError{errors.New("a"), CustomError{"b"}},
		CustomError{},
		true,
	}, {
		"should match nested multi error with matching type",
		MultiError{MultiError{errors.New("a"), CustomError{"a"}}},
		CustomError{},
		true,
	}}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := ErrorTypesMatch(tc.err, tc.target)
			require.Equal(t, tc.expected, result, "ErrorTypesMatch: got %v, want %v", result, tc.expected)
		})
	}
}

func TestMergeContexts(t *testing.T) {
	t.Run("cancels when ctx1 cancels first", func(t *testing.T) {
		ctx1 := ContextWithCancel(50 * time.Millisecond)()
		ctx2 := ContextWithCancel(time.Second)()

		mergedCtx, _ := MergeContexts(ctx1, ctx2)

		select {
		case <-mergedCtx.Done():
			assert.ErrorIs(t, ctx1.Err(), context.Canceled)
			assert.Nil(t, ctx2.Err())
		}
	})

	t.Run("cancels when ctx2 is canceled", func(t *testing.T) {
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		ctx2, cancel2 := context.WithCancel(context.Background())

		merged, _ := MergeContexts(ctx1, ctx2)
		cancel2()

		select {
		case <-merged.Done():
			assert.ErrorIs(t, merged.Err(), context.Canceled)
		case <-time.After(100 * time.Millisecond):
			t.Fatal("merged context should be canceled when ctx2 is canceled")
		}
	})

	t.Run("preserves values from both contexts", func(t *testing.T) {
		type key1 int
		type key2 int
		const k1 key1 = 1
		const k2 key2 = 2

		ctx1 := context.WithValue(context.Background(), k1, "value1")
		ctx2 := context.WithValue(context.Background(), k2, "value2")

		merged, cancel := MergeContexts(ctx1, ctx2)
		defer cancel(nil)

		assert.Equal(t, "value1", merged.Value(k1))
		assert.Equal(t, "value2", merged.Value(k2))
	})

	t.Run("ctx1 values take precedence over ctx2", func(t *testing.T) {
		type key int
		const k key = 1

		ctx1 := context.WithValue(context.Background(), k, "from-ctx1")
		ctx2 := context.WithValue(context.Background(), k, "from-ctx2")

		merged, cancel := MergeContexts(ctx1, ctx2)
		defer cancel(nil)

		assert.Equal(t, "from-ctx1", merged.Value(k))
	})

	t.Run("returns earliest deadline when both have deadlines", func(t *testing.T) {
		now := time.Now()
		earlier := now.Add(100 * time.Millisecond)
		later := now.Add(200 * time.Millisecond)

		ctx1, cancel1 := context.WithDeadline(context.Background(), later)
		defer cancel1()
		ctx2, cancel2 := context.WithDeadline(context.Background(), earlier)
		defer cancel2()

		merged, cancel := MergeContexts(ctx1, ctx2)
		defer cancel(nil)

		deadline, ok := merged.Deadline()
		assert.True(t, ok)
		assert.Equal(t, earlier, deadline)
	})

	t.Run("returns the other context with a no-op cancel when there's nothing to merge", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		for _, merge := range [][2]context.Context{{ctx, ctx}, {context.Background(), ctx}, {ctx, context.Background()}} {
			merged, mergedCancel := MergeContexts(merge[0], merge[1])
			mergedCancel(nil)
			assert.Same(t, ctx, merged)
			assert.NoError(t, merged.Err())
		}
	})

	t.Run("is canceled immediately when a context is already canceled", func(t *testing.T) {
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		ctx2, cancel2 := context.WithCancel(context.Background())
		cancel2()

		merged1, _ := MergeContexts(ctx1, ctx2)
		merged2, _ := MergeContexts(ctx2, ctx1)

		assert.ErrorIs(t, merged1.Err(), context.Canceled)
		assert.ErrorIs(t, merged2.Err(), context.Canceled)
	})

	t.Run("stops watcher goroutine when canceled", func(t *testing.T) {
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()

		before := countMergeWatchers()
		_, cancel := MergeContexts(ctx1, ctx2)
		cancel(nil)

		assert.Eventually(t, func() bool { return countMergeWatchers() <= before }, time.Second, time.Millisecond)
	})
}

// Asserts that when there's nothing to merge, a cancellable child of the other context is returned, which can be
// canceled without canceling the other context.
func TestMergeContextsCancellable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cause := errors.New("cause")

	for _, merge := range [][2]context.Context{{ctx, ctx}, {context.Background(), ctx}, {ctx, context.Background()}} {
		merged, mergedCancel := MergeContextsCancellable(merge[0], merge[1])
		assert.NotSame(t, ctx, merged)
		mergedCancel(cause)
		assert.ErrorIs(t, context.Cause(merged), cause)
		assert.NoError(t, ctx.Err())
	}
}

// countMergeWatchers returns the number of goroutines started by mergeContexts.
func countMergeWatchers() int {
	var stacks bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&stacks, 2)
	return strings.Count(stacks.String(), "util.mergeContexts.func")
}

func TestAppliesToAny(t *testing.T) {
	predicates := []func(int, string) bool{
		func(a int, b string) bool { return a == len(b) },
		func(a int, b string) bool { return a > 10 },
		func(a int, b string) bool { return b == "foo" },
	}

	testCases := []struct {
		name     string
		value1   int
		value2   string
		expected bool
	}{
		{"predicate 1 applies", 3, "baz", true},
		{"predicate 2 applies", 12, "baz", true},
		{"predicate 3 applies", 5, "foo", true},
		{"no predicates apply", 2, "bar", false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := AppliesToAny(predicates, tc.value1, tc.value2)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestIsSame(t *testing.T) {
	ptr1, ptr2 := new(int), new(int)
	slice := []int{1}

	testCases := []struct {
		name     string
		a        any
		b        any
		expected bool
	}{
		{"same pointer", ptr1, ptr1, true},
		{"different pointers", ptr1, ptr2, false},
		{"equal values", 1, 1, true},
		{"different types", 1, "1", false},
		{"incomparable values", slice, slice, false},
		{"nil values", nil, nil, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, IsSame(tc.a, tc.b))
		})
	}
}

func TestRoundDown(t *testing.T) {
	assert.Equal(t, time.Duration(0), RoundDown(time.Duration(0), time.Duration(20)))
	assert.Equal(t, time.Duration(40), RoundDown(time.Duration(40), time.Duration(20)))
	assert.Equal(t, time.Duration(40), RoundDown(time.Duration(57), time.Duration(20)))
	assert.Equal(t, 45, RoundDown(57, 15))
}

func TestRandomDelayInRange(t *testing.T) {
	assert.Equal(t, 10, RandomDelayInRange(10, 100, 0))
	assert.Equal(t, 32, RandomDelayInRange(10, 100, .25))
	assert.Equal(t, 55, RandomDelayInRange(10, 100, .5))
	assert.Equal(t, 77, RandomDelayInRange(10, 100, .75))
	assert.Equal(t, 100, RandomDelayInRange(10, 100, 1))

	assert.Equal(t, 162, RandomDelayInRange(50, 500, .25))
	assert.Equal(t, 16250, RandomDelayInRange(5000, 50000, .25))
}

func TestRandomDelayForFactor(t *testing.T) {
	assert.Equal(t, 150, RandomDelayFactor(100, .5, 0))
	assert.Equal(t, 125, RandomDelayFactor(100, .5, .25))
	assert.Equal(t, 100, RandomDelayFactor(100, .5, .5))
	assert.Equal(t, 75, RandomDelayFactor(100, .5, .75))
	assert.Equal(t, 50, RandomDelayFactor(100, .5, .9999))

	assert.Equal(t, 625, RandomDelayFactor(500, .5, .25))
	assert.Equal(t, 375, RandomDelayFactor(500, .5, .75))
	assert.Equal(t, 62500, RandomDelayFactor(50000, .5, .25))
}

func TestRandomDelayForDuration(t *testing.T) {
	assert.Equal(t, 150, RandomDelay(100, 50, 0))
	assert.Equal(t, 125, RandomDelay(100, 50, .25))
	assert.Equal(t, 100, RandomDelay(100, 50, .5))
	assert.Equal(t, 75, RandomDelay(100, 50, .75))
	assert.Equal(t, 50, RandomDelay(100, 50, 1))

	assert.Equal(t, 525, RandomDelay(500, 50, .25))
	assert.Equal(t, 52500, RandomDelay(50000, 5000, .25))
}

func TestLog10Func(t *testing.T) {
	tests := []struct {
		name     string
		factor   int
		input    int
		expected int
	}{
		{
			name:     "Small number using pre-computed value",
			factor:   1,
			input:    5,
			expected: 1,
		},
		{
			name:     "Large number using post-computed value",
			factor:   1,
			input:    1000,
			expected: 3,
		},
		{
			name:     "Using factor of 2",
			factor:   2,
			input:    100,
			expected: 4,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logFunc := Log10Func(tc.factor)
			assert.Equal(t, tc.expected, logFunc(tc.input))
		})
	}
}

func TestReleaseOnPanic(t *testing.T) {
	t.Run("should not release when fn returns", func(t *testing.T) {
		released := false
		result := ReleaseOnPanic(func() int { return 1 }, func() { released = true })
		assert.Equal(t, 1, result)
		assert.False(t, released)
	})

	t.Run("should release and keep panicking when fn panics", func(t *testing.T) {
		released := false
		assert.PanicsWithValue(t, "test", func() {
			ReleaseOnPanic(func() int { panic("test") }, func() { released = true })
		})
		assert.True(t, released)
	})
}
