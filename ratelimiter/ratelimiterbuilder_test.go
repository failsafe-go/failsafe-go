package ratelimiter

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

var _ Builder[any] = &config[any]{}

// Asserts that the smooth rate limiter factory methods are equal.
func TestShouldBuildEqualSmoothLimiters(t *testing.T) {
	interval1 := NewSmoothBuilder[any](10, time.Second).(*config[any]).interval
	interval2 := NewSmoothBuilderWithMaxRate[any](100 * time.Millisecond).(*config[any]).interval

	assert.Equal(t, interval1, interval2)
}

func TestBuilderRejectsInvalidConfig(t *testing.T) {
	assert.PanicsWithValue(t, "maxExecutions must be > 0", func() {
		NewSmoothBuilder[any](0, time.Second)
	})
	assert.PanicsWithValue(t, "period must be > 0", func() {
		NewSmoothBuilder[any](10, 0)
	})
	assert.PanicsWithValue(t, "maxRate must be > 0", func() {
		NewSmoothBuilderWithMaxRate[any](0)
	})
	assert.PanicsWithValue(t, "maxExecutions must be > 0", func() {
		NewBurstyBuilder[any](0, time.Second)
	})
	assert.PanicsWithValue(t, "period must be > 0", func() {
		NewBurstyBuilder[any](10, 0)
	})
}
