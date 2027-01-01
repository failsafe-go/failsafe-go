package util

import (
	"math"
	"time"
)

// MaxWindow maintains the maximum value over a sliding time window using a monotonic deque.
// This provides O(1) amortized insertion and O(1) max retrieval.
//
// This type is not concurrency safe.
type MaxWindow struct {
	window time.Duration
	deque  []maxWindowEntry
}

type maxWindowEntry struct {
	value     int
	timestamp time.Time
}

func NewMaxWindow(window time.Duration) MaxWindow {
	return MaxWindow{window: window}
}

// Configured returns true if the MaxWindow has a non-zero window duration.
func (w *MaxWindow) Configured() bool {
	return w.window > 0
}

// Add adds a value to the window and returns the current maximum.
func (w *MaxWindow) Add(value int, now time.Time) int {
	// Remove expired entries from front
	cutoff := now.Add(-w.window)
	start := 0
	for start < len(w.deque) && !w.deque[start].timestamp.After(cutoff) {
		start++
	}
	w.deque = w.deque[start:]

	// Remove entries from back that are <= the new value
	for len(w.deque) > 0 && w.deque[len(w.deque)-1].value <= value {
		w.deque = w.deque[:len(w.deque)-1]
	}

	// Add new entry
	w.deque = append(w.deque, maxWindowEntry{value: value, timestamp: now})
	return w.Value()
}

// Value gets the current value of the moving average.
func (w *MaxWindow) Value() int {
	if !w.Configured() {
		return 0
	}
	return w.deque[0].value
}

// Reset resets the window to its initial state.
func (w *MaxWindow) Reset() {
	if w.Configured() {
		w.deque = w.deque[:0]
	}
}

// BucketedWindow is a time based bucketed sliding window.
// T is the bucket type.
//
// This type is not concurrency safe.
type BucketedWindow[T any] struct {
	Clock
	BucketCount int64
	BucketNanos int64

	// Use function references instead of having T constrained by an interface.
	// This allows users to provide T as a value type rather than pointer, which saves on allocations.
	AddFn    func(summary *T, bucket *T)
	RemoveFn func(summary *T, bucket *T)
	ResetFn  func(bucket *T)

	// Mutable state
	Buckets  []T
	Summary  T
	HeadTime int64
}

// ExpireBuckets resets any old buckets and returns the current bucket, sliding the window as needed.
func (w *BucketedWindow[T]) ExpireBuckets() *T {
	newHead := w.Clock.Now().UnixNano() / w.BucketNanos

	if newHead > w.HeadTime {
		bucketsToMove := min(w.BucketCount, newHead-w.HeadTime)
		for i := range bucketsToMove {
			bucket := &w.Buckets[(w.HeadTime+i+1)%w.BucketCount]
			w.RemoveFn(&w.Summary, bucket)
			w.ResetFn(bucket)
		}
		w.HeadTime = newHead
	}

	return &w.Buckets[w.HeadTime%w.BucketCount]
}

func (w *BucketedWindow[T]) Reset() {
	for i := range w.Buckets {
		w.ResetFn(&w.Buckets[i])
	}
	w.ResetFn(&w.Summary)
	w.HeadTime = 0
}

// SlopeWindow maintains the relative slope between two rolling windows, which is the percentage that y changes by when x
// changes by 1%.
//
// This type is not concurrency safe.
type SlopeWindow struct {
	xLogs, yLogs []float64
	index        int
	size         int
}

// NewSlopeWindow creates a SlopeWindow for up to capacity values.
func NewSlopeWindow(capacity uint) SlopeWindow {
	return SlopeWindow{xLogs: make([]float64, capacity), yLogs: make([]float64, capacity)}
}

// Add adds the values, which must be positive, and returns the current slope and its standard error. Returns NaNs if there
// are < 5 values or if x varies by less than ~1%, since the slope is unknown.
func (w *SlopeWindow) Add(x, y float64) (slope, stdErr float64) {
	w.xLogs[w.index], w.yLogs[w.index] = math.Log(x), math.Log(y)
	w.index = (w.index + 1) % len(w.xLogs)
	w.size = min(w.size+1, len(w.xLogs))
	if w.size < 5 {
		return math.NaN(), math.NaN()
	}

	n := float64(w.size)
	var meanX, meanY, covariance, variance float64
	for i := range w.size {
		meanX += w.xLogs[i] / n
		meanY += w.yLogs[i] / n
	}
	for i := range w.size {
		dx := w.xLogs[i] - meanX
		covariance += dx * (w.yLogs[i] - meanY) / n
		variance += dx * dx / n
	}
	if math.Sqrt(variance) < .01 {
		return math.NaN(), math.NaN()
	}
	slope = covariance / variance

	var residuals float64
	for i := range w.size {
		residual := w.yLogs[i] - meanY - slope*(w.xLogs[i]-meanX)
		residuals += residual * residual
	}
	return slope, math.Sqrt(residuals / (n - 2) / (n * variance))
}

// Reset resets the window to its initial state.
func (w *SlopeWindow) Reset() {
	w.index, w.size = 0, 0
}
