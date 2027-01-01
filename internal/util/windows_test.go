package util

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestMaxWindow(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("should slide", func(t *testing.T) {
		w := NewMaxWindow(5 * time.Minute)

		assert.Equal(t, 1030, w.Add(1030, now))
		assert.Equal(t, 1030, w.Add(691, now.Add(30*time.Second)))
		assert.Equal(t, 1030, w.Add(849, now.Add(60*time.Second)))
		assert.Equal(t, 1030, w.Add(836, now.Add(90*time.Second)))
		assert.Equal(t, 1030, w.Add(1028, now.Add(120*time.Second)))
		assert.Equal(t, 1030, w.Add(700, now.Add(150*time.Second)))

		assert.Equal(t, 1028, w.Add(650, now.Add(5*time.Minute+1*time.Second))) // Peak from t=0 expires at t=5m
		assert.Equal(t, 700, w.Add(400, now.Add(7*time.Minute+1*time.Second)))  // Peak from t=2m expires at t=7m
		assert.Equal(t, 400, w.Add(300, now.Add(10*time.Minute+1*time.Second))) // Peak from t=5m expires at t=10m
		assert.Equal(t, 300, w.Add(100, now.Add(12*time.Minute+1*time.Second))) // Peak from t=7m expires at t=12m
	})

	t.Run("should slide and reset", func(t *testing.T) {
		w := NewMaxWindow(5 * time.Minute)

		assert.Equal(t, 700, w.Add(700, now))
		assert.Equal(t, 1000, w.Add(1000, now.Add(1*time.Minute))) // Higher value becomes new max
		assert.Equal(t, 1000, w.Add(600, now.Add(2*time.Minute)))  // Lower value doesn't change max
		assert.Equal(t, 1000, w.Add(500, now.Add(3*time.Minute)))  // Much lower value still doesn't change max
		assert.Equal(t, 800, w.Add(800, now.Add(7*time.Minute)))   // After peak expires, next highest becomes max
		w.Reset()
		assert.Equal(t, 42, w.Add(42, now.Add(10*time.Minute)))
	})

	t.Run("should expire all entries after long delay", func(t *testing.T) {
		w := NewMaxWindow(1 * time.Minute)
		w.Add(1000, now)

		assert.Equal(t, 50, w.Add(50, now.Add(10*time.Minute)))
	})
}

func TestSlopeWindow(t *testing.T) {
	slope := func(yAt func(x float64) float64, xs ...float64) float64 {
		w := NewSlopeWindow(5)
		var result float64
		for _, x := range xs {
			result, _ = w.Add(x, yAt(x))
		}
		return result
	}
	proportional := func(x float64) float64 { return 3 * x }
	constant := func(float64) float64 { return 7 }
	assert.InDelta(t, 1, slope(proportional, 10, 12, 14, 16, 18, 20), .0001)
	assert.InDelta(t, 0, slope(constant, 10, 12, 14, 16, 18, 20), .0001)
	assert.InDelta(t, -1, slope(func(x float64) float64 { return 1 / x }, 10, 12, 14, 16, 18), .0001)
	assert.True(t, math.IsNaN(slope(proportional, 10, 12, 14, 16)), "too few values")
	assert.True(t, math.IsNaN(slope(proportional, 100, 101, 100, 101, 100)), "too little variation")

	// The standard error should increase with noise
	stdErr := func(noise float64) (result float64) {
		w := NewSlopeWindow(5)
		for i, x := range []float64{10, 12, 14, 16, 18} {
			_, result = w.Add(x, x*(1+noise*float64(i%2)))
		}
		return result
	}
	assert.InDelta(t, 0, stdErr(0), .0001)
	assert.Greater(t, stdErr(.1), .05)
	assert.Greater(t, stdErr(.5), stdErr(.1))
}
