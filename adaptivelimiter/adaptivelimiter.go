package adaptivelimiter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/influxdata/tdigest"

	"github.com/failsafe-go/failsafe-go/internal"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/internal/util"
	"github.com/failsafe-go/failsafe-go/policy"
	"github.com/failsafe-go/failsafe-go/priority"
)

var (
	// ErrExceeded is returned when an execution exceeds the current limit.
	ErrExceeded = errors.New("limit exceeded")

	// Limit thresholding and adjustment functions
	alphaFunc    = util.Log10Func(3)
	betaFunc     = util.Log10Func(6)
	increaseFunc = util.Log10Func(1)
	decreaseFunc = util.Log10Func(1)
)

const (
	warmupSamples   = 10
	smoothedSamples = 5

	// Settings for detecting whether executions are queueing, based on how much RTT changes with inflight executions. Per
	// Little's law, a slope of 0 means throughput increases along with inflight executions, 1 means throughput is flat, and
	// > 1 means throughput is decreasing.
	queueingWindowSize = 15 // Enough updates to measure a slope, but few enough to soon forget RTTs from before an overload
	queueingSlope      = .5 // Executions are queueing above this, and there's capacity for more below it

	// Smoothing factors for increasing the min RTT towards the mean RTT, when the limiter is full but there's capacity for
	// more executions, and when the limiter isn't full, so we're less sure
	minRTTIncreaseFactor = .2
	minRTTDriftFactor    = .002

	// How much of the excess to decrease the limit by, where the excess is the queue size above beta, or the limit above the
	// max limit factor's headroom. Higher values can decrease the limit below capacity, since RTT takes a while to reflect a
	// lower limit, and can reject executions when traffic returns after a dip.
	excessDecreaseFactor = .1

	// How much of the limit to increase by when the limiter is full but there's capacity for more executions
	hasCapacityIncreaseFactor = .1
)

// AdaptiveLimiter is an adaptive concurrency limiter that adjusts its limit up or down based on whether executions appear
// to be queueing:
//
//   - Spot a queue: Recent execution times are compared to a baseline, which is a weighted moving average of past execution
//     times. When recent times are much higher than the baseline, executions are likely queueing.
//   - Confirm it: A large queue is acted on right away. Otherwise, when the limiter is full, execution times that clearly rise
//     and fall along with inflight executions mean that executions are queueing, even if the baseline has increased and hides
//     it. If they clearly don't, there's capacity for more, and the limit increases faster.
//   - Adjust in proportion: The further the limit is above what it should be, the faster it decreases.
//
// Any executions in excess of the limit will be rejected with ErrExceeded.
//
// By default, during overload, an AdaptiveLimiter will converge on a concurrency limit that represents the capacity of
// the machine it's running on, and avoids having executions queue. Since enforcing a limit without allowing for
// queueing is too strict in some cases and may cause unexpected rejections, optional queueing of executions when the
// limiter is full can be enabled via WithQueueing.
//
// Prioritized rejections can be enabled via BuildPrioritized, which accepts a Prioritizer that regularly determines a
// rejection threshold based on recent queueing in the most overloaded limiter.
//
// R is the execution result type. This type is concurrency safe.
type AdaptiveLimiter[R any] interface {
	failsafe.ResultAgnosticPolicy[R]
	Metrics

	// AcquirePermit attempts to acquire a permit to perform an execution via the limiter, waiting until one is available or
	// the execution is canceled. Returns [context.Canceled] if the ctx is canceled. Callers must call Record or Drop to
	// release a successfully acquired permit back to the limiter. ctx may be nil.
	AcquirePermit(context.Context) (Permit, error)

	// AcquirePermitWithMaxWait attempts to acquire a permit to perform an execution via the limiter, waiting until one is
	// available, the execution is canceled, or the maxWaitTime is exceeded.
	AcquirePermitWithMaxWait(ctx context.Context, maxWaitTime time.Duration) (Permit, error)

	// TryAcquirePermit attempts to acquire a permit to perform an execution via the limiter, returning whether the Permit
	// was acquired or not. This method will never block, and only considers whether the limiter is full - it does not allow
	// queueing. Callers must call Record or Drop to release a successfully acquired permit back to the limiter.
	TryAcquirePermit() (Permit, bool)

	// CanAcquirePermit returns whether it's currently possible to acquire a permit.
	CanAcquirePermit() bool

	// Reset resets the limiter to its initial limit.
	Reset()
}

// Metrics provides info about the adaptive limiter.
//
// R is the execution result type. This type is concurrency safe.
type Metrics interface {
	// Limit returns the concurrent execution limit, as calculated by the adaptive limiter.
	Limit() int

	// Inflight returns the current number of inflight executions. The limit is adjusted using the max inflight requests for
	// a sampling period, which may be higher than the amount at a given point in time.
	Inflight() int

	// MaxInflight returns the max number of inflight executions during the most recent sampling period. This is used to
	// adjust the limit at the end of the sampling period, and should reflect how the current limit was set.
	MaxInflight() int

	// Queued returns the current number of queued executions when the limiter is full.
	Queued() int
}

// Permit is a permit to perform an execution that must be completed by calling Record or Drop.
type Permit interface {
	// Record records an execution completion and releases a permit back to the limiter. The execution duration will be used
	// to influence the limiter.
	Record()

	// Drop releases an execution permit back to the limiter without recording a completion. This should be used when an
	// execution completes prematurely, such as via a timeout, and we don't want the execution duration to influence the
	// limiter.
	Drop()
}

/*
Builder defines base behavior for building AdaptiveLimiter instances.

This type is not concurrency safe.
*/
type Builder[R any] interface {
	// WithLimits configures min, max, and initial concurrency limits.
	//
	// The default values are 1, 1000, and 200. The limiter can't detect memory use, so consider setting a maxLimit based on how
	// many executions can fit in memory. A higher initialLimit avoids rejecting executions before the limiter has learned what
	// the server can handle, and when execution times vary, since slower executions need a higher limit.
	// Panics if minLimit is not <= maxLimit or initialLimit is not between minLimit and maxLimit.
	WithLimits(minLimit uint, maxLimit uint, initialLimit uint) Builder[R]

	// WithMaxLimitFactor configures a maxLimitFactor which caps the limit as some multiple of the current inflight
	// executions. When the limiter is healthy, the limit will increase up to this multiple of the current inflight
	// executions. This is intended to provide headroom for bursts of executions that may happen during normal operation,
	// avoiding unnecessary rejections before the limiter has time to adjust. For example, with a maxLimitFactor of 5.0 and
	// no decay:
	//  - 1 inflight causes a max limit of 5
	//  - 10 inflight causes a max limit of 50
	//  - 100 inflight causes a max limit of 500
	//
	// The default value is 5, which is reduced at higher inflight executions by the max limit factor decay.
	// Panics if maxLimitFactor < 1.
	WithMaxLimitFactor(maxLimitFactor float64) Builder[R]

	// WithMaxLimitFactorDecay allows different effective maxLimitFactor values based on the current inflight requests. The
	// maxLimitFactor is reduced by the decay for each 10x increase in inflight executions. This provides headroom for bursts
	// when inflight executions are low, without allowing too many executions when they're high. For example, with
	// maxLimitFactor=5 and decay=1.0:
	//  - 1 inflight causes a 5x factor (max limit of 5)
	//  - 10 inflight causes a 4x factor (max limit of 40)
	//  - 100 inflight causes a 3x factor (max limit of 300)
	//  - 1000 inflight causes a 2x factor (max limit of 2000)
	//
	// Higher maxLimitFactorDecay values make the limit scale more conservatively at higher loads.
	// When a decay is configured, the effective max limit factor will never drop below the minLimitFactor. A decay of 0
	// disables decay, so the max limit factor scales linearly.
	//
	// The default values are 1 and 1.5.
	// Panics if maxLimitFactorDecay < 0 or minLimitFactor < 1.
	WithMaxLimitFactorDecay(maxLimitFactorDecay, minLimitFactor float64) Builder[R]

	// WithMaxLimitFunc allows a max limit to be specified given the current inflight executions. When configured, a
	// maxLimitFunc replaces any configured max limit factor and decay.
	WithMaxLimitFunc(maxLimitFunc func(inflight int) float64) Builder[R]

	// WithMaxLimitStabilizationWindow configures a stabilization window that remembers the peak inflight executions
	// over the given duration. This prevents temporary dips in inflight from pulling down the max limit calculation.
	//
	// Without a stabilization window, oscillating inflight patterns can cause the limit to get stuck near the peak
	// inflight value, unable to grow to the configured maxLimitFactor headroom above it.
	//
	// This is an advanced setting that most limiters should not need to change.
	//
	// Disabled by default.
	// Panics if window is negative.
	WithMaxLimitStabilizationWindow(window time.Duration) Builder[R]

	// WithRecentWindow configures how recent execution times are collected and summarized. These help the limiter determine
	// when execution times are trending up or down, relative to the baseline, which helps detect overload. The minDuration
	// and maxDuration define the time bounds for sample collection, while minSamples ensures enough data is collected
	// before adjusting the limit.
	//
	// This is an advanced setting that most limiters should not need to change.
	//
	// The default values are 1s, 30s, and 20.
	// Panics if minDuration is not <= maxDuration.
	WithRecentWindow(minDuration time.Duration, maxDuration time.Duration, minSamples uint) Builder[R]

	// WithRecentQuantile configures the recentQuantile of recent execution times to compare against the baseline when
	// adjusting the concurrency limit.
	//
	// This is an advanced setting that most limiters should not need to change.
	//
	// The default value is 0.5, which uses p50 samples. Higher quantiles can react faster to overload that only affects some
	// executions, but may be misled when some executions are naturally slower than others.
	// Panics if recentQuantile is not > 0 and < 1.
	WithRecentQuantile(quantile float64) Builder[R]

	// WithBaselineWindow configures how the baseline execution times are maintained and updated. The baseline represents
	// the long-term average execution times that recent execution times are compared against to detect overload. When the
	// recent window is filled an aggregated recent sample is added to the baseline window. The baselineAge controls how
	// many samples the baseline window remembers - smaller values make the baseline adapt faster to recent changes, while
	// larger values keep it more stable by retaining influence from older measurements.
	//
	// This is an advanced setting that most limiters should not need to change.
	//
	// The default value is 10.
	WithBaselineWindow(baselineAge uint) Builder[R]

	// WithQueueing enables additional queueing of executions when the limiter is full. Queueing allows short execution
	// spikes to be absorbed without strictly rejecting executions.
	//
	// When queueing is enabled and the limiter is full, executions are queued up to the current limit times the
	// initialRejectionFactor, after which they will gradually start to be rejected up to the limit times the
	// maxRejectionFactor. This allows rejection to gradually adjust based on how many executions are queued, relative to the
	// limit. Queueing allows short execution spikes to be absorbed without strictly rejecting executions.
	//
	// WithQueueing is disabled by default, which means no executions will queue when the limiter is full.
	// Panics if initialRejectionFactor or maxRejectionFactor are < 1 or if initialRejectionFactor is not <= maxRejectionFactor.
	WithQueueing(initialRejectionFactor, maxRejectionFactor float64) Builder[R]

	// WithMaxWaitTime configures the maxWaitTime to wait for a permit to be available, when the limiter is full.
	WithMaxWaitTime(maxWaitTime time.Duration) Builder[R]

	// OnLimitExceeded registers the listener to be called when the limit is exceeded.
	OnLimitExceeded(listener func(event failsafe.ExecutionEvent[R])) Builder[R]

	// OnLimitChanged configures a listener to be called with the limit changes.
	OnLimitChanged(listener func(event LimitChangedEvent)) Builder[R]

	// WithLogger configures a logger which provides debug logging of limit adjustments.
	WithLogger(logger *slog.Logger) Builder[R]

	// Build returns a new AdaptiveLimiter using the builder's configuration.
	Build() AdaptiveLimiter[R]

	// BuildPrioritized returns a new PrioritizedLimiter using the builder's configuration. This enables queueing and
	// prioritized rejections of executions when the limiter is full, where executions block while waiting for a permit.
	// Enabling this allows short execution spikes to be absorbed without strictly rejecting executions when the limiter is
	// full. Rejections are performed using the Prioritizer, which sets a rejection threshold based on the limit and queue
	// of the most overloaded limiter being used by the Prioritizer. The threshold is only used by limiters that are
	// full. The amount of queueing can be configured via WithQueueing, and defaults to an initialRejectionFactor of
	// 2 times the current limit and a maxRejectionFactor of 3 times the current limit.
	//
	// The Prioritizer can and should be shared across all limiter instances that need to coordinate prioritization.
	// Prioritized rejection is disabled by default, which means no executions will block when the limiter is full.
	//
	// Queued executions with a higher priority are always admitted before those with a lower priority, so low priority
	// executions may wait for as long as the limiter is overloaded. To bound how long they wait, use WithMaxWaitTime or a
	// Context with a timeout.
	BuildPrioritized(prioritizer priority.Prioritizer) PriorityLimiter[R]
}

// LimitChangedEvent indicates an AdaptiveLimiter's limit has changed.
type LimitChangedEvent struct {
	OldLimit uint
	NewLimit uint
}

type config[R any] struct {
	maxWaitTime time.Duration
	logger      *slog.Logger

	// Limit config
	minLimit, maxLimit          float64
	initialLimit                uint
	maxLimitFunc                func(inflight int) float64
	maxLimitFactor              float64
	maxLimitFactorDecay         float64
	minLimitFactor              float64
	maxLimitStabilizationWindow time.Duration

	// Windowing config
	recentWindowMinDuration time.Duration
	recentWindowMaxDuration time.Duration
	recentWindowMinSamples  uint
	recentQuantile          float64
	baselineWindowAge       uint

	// Rejection config
	initialRejectionFactor float64
	maxRejectionFactor     float64

	// Listeners
	onLimitExceeded func(failsafe.ExecutionEvent[R])
	onLimitChanged  func(LimitChangedEvent)
}

var _ Builder[any] = &config[any]{}

// NewWithDefaults creates an AdaptiveLimiter with min, max, and initial limits of 1, 1000, and 200 respectively, and a maxLimitFactor of 5 with a decay of 1.
// The recent window's min and max durations are 1 and 30 seconds respectively, and the min samples is 20.
// The baseline window age is 10.
// To configure additional options on an AdaptiveLimiter, use NewBuilder() instead.
func NewWithDefaults[R any]() AdaptiveLimiter[R] {
	return NewBuilder[R]().Build()
}

// NewBuilder creates a Builder for execution result type R.
// The min, max, and initial limits default to 1, 1000, and 200 respectively, and the maxLimitFactor to 5 with a decay of 1.
// The recent window's min and max durations default to 1 and 30 seconds respectively, and the min samples to 20.
// The baseline window age defaults to 10.
func NewBuilder[R any]() Builder[R] {
	return &config[R]{
		minLimit:            1,
		maxLimit:            1000,
		initialLimit:        200,
		maxLimitFactor:      5.0,
		maxLimitFactorDecay: 1.0,
		minLimitFactor:      1.5,

		recentWindowMinDuration: time.Second,
		recentWindowMaxDuration: 30 * time.Second,
		recentWindowMinSamples:  20,
		recentQuantile:          0.5,
		baselineWindowAge:       10,
	}
}

func (c *config[R]) WithLimits(minLimit uint, maxLimit uint, initialLimit uint) Builder[R] {
	util.Assert(minLimit <= maxLimit, "minLimit must be <= maxLimit")
	util.Assert(minLimit <= initialLimit && initialLimit <= maxLimit, "initialLimit must be between minLimit and maxLimit")
	c.minLimit = float64(max(1, minLimit))
	c.maxLimit = float64(maxLimit)
	c.initialLimit = initialLimit
	return c
}

func (c *config[R]) WithMaxLimitFactor(maxLimitFactor float64) Builder[R] {
	util.Assert(maxLimitFactor >= 1, "maxLimitFactor must be >= 1")
	c.maxLimitFactor = maxLimitFactor
	return c
}

func (c *config[R]) WithMaxLimitFactorDecay(maxLimitFactorDecay, minLimitFactor float64) Builder[R] {
	util.Assert(maxLimitFactorDecay >= 0, "maxLimitFactorDecay must be >= 0")
	util.Assert(minLimitFactor >= 1, "minLimitFactor must be >= 1")
	c.maxLimitFactorDecay = maxLimitFactorDecay
	c.minLimitFactor = minLimitFactor
	return c
}

func (c *config[R]) WithMaxLimitFunc(maxLimitFunc func(inflight int) float64) Builder[R] {
	c.maxLimitFunc = maxLimitFunc
	return c
}

func (c *config[R]) WithMaxLimitStabilizationWindow(window time.Duration) Builder[R] {
	util.Assert(window >= 0, "maxLimitStabilizationWindow must be >= 0")
	c.maxLimitStabilizationWindow = window
	return c
}

func (c *config[R]) WithRecentWindow(minDuration time.Duration, maxDuration time.Duration, minSamples uint) Builder[R] {
	util.Assert(minDuration <= maxDuration, "minDuration must be <= maxDuration")
	c.recentWindowMinDuration = minDuration
	c.recentWindowMaxDuration = maxDuration
	c.recentWindowMinSamples = minSamples
	return c
}

func (c *config[R]) WithRecentQuantile(quantile float64) Builder[R] {
	util.Assert(quantile > 0 && quantile < 1, "recentQuantile must be between 0 and 1 exclusive")
	c.recentQuantile = quantile
	return c
}

func (c *config[R]) WithBaselineWindow(baselineAge uint) Builder[R] {
	c.baselineWindowAge = baselineAge
	return c
}

func (c *config[R]) WithQueueing(initialRejectionFactor, maxRejectionFactor float64) Builder[R] {
	util.Assert(initialRejectionFactor >= 1, "initialRejectionFactor must be >= 1")
	util.Assert(maxRejectionFactor >= 1, "maxRejectionFactor must be >= 1")
	util.Assert(initialRejectionFactor <= maxRejectionFactor, "initialRejectionFactor must be <= maxRejectionFactor")
	c.initialRejectionFactor = initialRejectionFactor
	c.maxRejectionFactor = maxRejectionFactor
	return c
}

func (c *config[R]) WithMaxWaitTime(maxWaitTime time.Duration) Builder[R] {
	c.maxWaitTime = maxWaitTime
	return c
}

func (c *config[R]) WithLogger(logger *slog.Logger) Builder[R] {
	c.logger = logger
	return c
}

func (c *config[R]) OnLimitExceeded(listener func(event failsafe.ExecutionEvent[R])) Builder[R] {
	c.onLimitExceeded = listener
	return c
}

func (c *config[R]) OnLimitChanged(listener func(event LimitChangedEvent)) Builder[R] {
	c.onLimitChanged = listener
	return c
}

func (c *config[R]) Build() AdaptiveLimiter[R] {
	limiter := c.build(1)
	if c.initialRejectionFactor != 0 && c.maxRejectionFactor != 0 {
		return &queueingLimiter[R]{adaptiveLimiter: limiter}
	}
	return limiter
}

// build builds an adaptiveLimiter whose waiters can have some number of priorities.
func (c *config[R]) build(priorities int) *adaptiveLimiter[R] {
	limiter := &adaptiveLimiter[R]{
		config:            *c,
		semaphore:         util.NewDynamicSemaphore(int(c.initialLimit), priorities),
		limit:             float64(c.initialLimit),
		recentRTT:         tdigestSample{TDigest: tdigest.NewWithCompression(100)},
		medianFilter:      util.NewMovingMedian(smoothedSamples),
		smoothedRecentRTT: util.NewMovingAverage(smoothedSamples, warmupSamples),
		baselineRTT:       util.NewMovingAverage(c.baselineWindowAge, warmupSamples),
		nextUpdateTime:    time.Now(),
		rttSlope:          util.NewSlopeWindow(queueingWindowSize),
	}
	if c.maxLimitStabilizationWindow != 0 {
		limiter.maxInflightWindow = util.NewMaxWindow(c.maxLimitStabilizationWindow)
	}
	if c.initialRejectionFactor != 0 && c.maxRejectionFactor != 0 && c.maxWaitTime == 0 {
		limiter.config.maxWaitTime = -1 // Wait indefinitely for queued executions
	}
	return limiter
}

func (c *config[R]) BuildPrioritized(p priority.Prioritizer) PriorityLimiter[R] {
	if c.initialRejectionFactor == 0 && c.maxRejectionFactor == 0 {
		c.initialRejectionFactor = 2
		c.maxRejectionFactor = 3
	}
	limiter := &priorityLimiter[R]{
		queueingLimiter: &queueingLimiter[R]{adaptiveLimiter: c.build(int(priority.VeryHigh) + 1)},
		prioritizer:     p.(*internal.BasePrioritizer[*queueStats]),
	}
	limiter.prioritizer.Register(limiter.getQueueStats)
	return limiter
}

type limitChange int

const (
	increase limitChange = iota
	decrease
	hold
)

type tdigestSample struct {
	MinRTT      time.Duration
	TotalRTT    time.Duration
	MaxInflight int
	Size        uint
	*tdigest.TDigest
}

func (td *tdigestSample) Add(rtt time.Duration, inflight int) {
	if td.Size == 0 {
		td.MinRTT = rtt
		td.MaxInflight = inflight
	} else {
		td.MinRTT = min(td.MinRTT, rtt)
		td.MaxInflight = max(td.MaxInflight, inflight)
	}
	td.TotalRTT += rtt
	td.Size++
	td.TDigest.Add(float64(rtt), 1)
}

func (td *tdigestSample) Mean() float64 {
	return float64(td.TotalRTT) / float64(td.Size)
}

func (td *tdigestSample) Reset() {
	td.TDigest.Reset()
	td.MinRTT = 0
	td.TotalRTT = 0
	td.MaxInflight = 0
	td.Size = 0
}

type adaptiveLimiter[R any] struct {
	config[R]

	// Mutable state
	semaphore *util.DynamicSemaphore
	mu        sync.RWMutex

	// Guarded by mu
	limit             float64           // The current concurrency limit
	maxInflightWindow util.MaxWindow    // Tracks the max inflight over a stabilization window
	recentRTT         tdigestSample     // Recent execution times
	lastMaxInflight   int               // The max inflight requests for the last sampling period
	medianFilter      util.MovingMedian // Filters out sampling periods with unusual recent execution times
	smoothedRecentRTT util.MovingAverage
	baselineRTT       util.MovingAverage // Tracks baseline execution time
	nextUpdateTime    time.Time          // Tracks when the limit can next be updated
	minRTT            float64            // The lowest recent mean execution time, which increases gradually when not queueing
	rttSlope          util.SlopeWindow   // Tracks how much mean execution times change with concurrency
}

func (*adaptiveLimiter[R]) ResultAgnostic() {}

func (l *adaptiveLimiter[R]) AcquirePermit(ctx context.Context) (Permit, error) {
	return l.acquirePermitWithPriority(ctx, 0)
}

// acquirePermitWithPriority acquires a permit, where higher priorities are unblocked first if the limiter is full.
func (l *adaptiveLimiter[R]) acquirePermitWithPriority(ctx context.Context, priority priority.Priority) (Permit, error) {
	if err := l.semaphore.AcquireWithPriority(ctx, int(priority)); err != nil {
		return nil, err
	}
	return l.newPermit(), nil
}

func (l *adaptiveLimiter[R]) AcquirePermitWithMaxWait(ctx context.Context, maxWaitTime time.Duration) (Permit, error) {
	return l.acquirePermitWithPriorityAndMaxWait(ctx, 0, maxWaitTime)
}

// acquirePermitWithPriorityAndMaxWait acquires a permit, where higher priorities are unblocked first if the limiter is
// full.
func (l *adaptiveLimiter[R]) acquirePermitWithPriorityAndMaxWait(ctx context.Context, priority priority.Priority, maxWaitTime time.Duration) (Permit, error) {
	if err := l.semaphore.AcquireWithPriorityAndMaxWait(ctx, int(priority), maxWaitTime); err != nil {
		if errors.Is(err, util.ErrWaitExceeded) {
			err = ErrExceeded
		}
		return nil, err
	}
	return l.newPermit(), nil
}

func (l *adaptiveLimiter[R]) TryAcquirePermit() (Permit, bool) {
	if !l.semaphore.TryAcquire() {
		return nil, false
	}
	return l.newPermit(), true
}

func (l *adaptiveLimiter[R]) newPermit() Permit {
	return &recordingPermit[R]{
		clock:           util.WallClock,
		limiter:         l,
		startTime:       time.Now(),
		currentInflight: l.semaphore.Used(),
	}
}

func (l *adaptiveLimiter[R]) CanAcquirePermit() bool {
	return !l.semaphore.IsFull()
}

func (l *adaptiveLimiter[R]) Limit() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return int(l.limit)
}

func (l *adaptiveLimiter[R]) Inflight() int {
	return l.semaphore.Used()
}

func (l *adaptiveLimiter[R]) MaxInflight() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.lastMaxInflight
}

func (l *adaptiveLimiter[R]) Queued() int {
	return l.semaphore.Waiters()
}

func (l *adaptiveLimiter[R]) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.semaphore.SetSize(int(l.config.initialLimit))
	l.limit = float64(l.config.initialLimit)
	l.maxInflightWindow.Reset()
	l.recentRTT.Reset()
	l.medianFilter.Reset()
	l.smoothedRecentRTT.Reset()
	l.baselineRTT.Reset()
	l.nextUpdateTime = time.Now()
	l.minRTT = 0
	l.rttSlope.Reset()
}

// Records the duration of a completed execution, updating the concurrency limit if the recentRTT window is full.
func (l *adaptiveLimiter[R]) record(now time.Time, rtt time.Duration, inflight int, dropped bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !dropped {
		l.recentRTT.Add(rtt, inflight)
	}

	if now.After(l.nextUpdateTime) && l.recentRTT.Size >= l.recentWindowMinSamples {
		quantile := l.recentRTT.Quantile(l.recentQuantile)
		filteredRTT := l.medianFilter.Add(quantile)
		smoothedRTT := l.smoothedRecentRTT.Add(filteredRTT)
		meanRTT := l.recentRTT.Mean()
		l.lastMaxInflight = l.recentRTT.MaxInflight
		l.updateLimit(smoothedRTT, meanRTT, l.recentRTT.MaxInflight, now)
		minRTT := l.recentRTT.MinRTT
		l.recentRTT.Reset()
		minWindowTime := max(minRTT*2, l.recentWindowMinDuration)
		l.nextUpdateTime = now.Add(min(minWindowTime, l.recentWindowMaxDuration))
	}

	l.semaphore.Release()
}

// updateLimit updates the concurrency limit. The core idea is to use the baseline to spot a queue, use the slope to confirm
// it, and change the limit in proportion to how far off it is. A large queue relative to the baseline is acted on right
// away, without waiting for the slope. The signals are:
//
//   - Baseline queue size: Estimates how many executions are queued, based on how much higher recentRTT is than the
//     baselineRTT. This is the primary signal, and detects sudden overloads. On its own, it misses gradual or long
//     overloads, where the baseline increases along with recentRTT, which hides the queue and allows the limit to run away.
//   - RTT slope: Measures how much mean RTT changes along with inflight executions, which doesn't depend on the baseline. When
//     the limiter is full, a steep slope means executions are queueing, and a flat slope means they're not, so any increase
//     in RTT is from the work itself having changed, such as larger requests or a slower dependency. We don't act on a
//     slope that isn't clear, such as when RTTs vary a lot.
//   - Min RTT queue size: Estimates how many executions are queued relative to the lowest mean RTT that we remember, which
//     tells us how far to decrease the limit, and when to stop. Unlike in TCP Vegas, this doesn't detect queueing, since the
//     lowest RTT may just be from unusually fast executions. It's only used once the slope shows that they're queueing.
//
// Separately, the limit is kept within some multiple of inflight executions, which limits how far it needs to decrease when
// an overload starts.
//
// The recentRTT is a quantile, p50 by default, while the slope and min RTT use the mean, since they have different needs:
//
//   - The baseline queue size treats any increase in RTT as queueing, so it should ignore a few slow executions, which may
//     just be naturally slower. A low quantile does this, but can't detect overload that affects a minority of executions,
//     such as when only some of them need a dependency that's out of connections.
//   - The slope only treats an increase in RTT as queueing if inflight executions increase with it, so it can safely include
//     slow executions, and detects when they pile up. Little's law also relates inflight executions and throughput to the
//     mean RTT, not to a quantile, which is what allows the slope to tell us how throughput is changing.
//
// The meanRTT is for the current sampling period, since smoothing would delay changes in RTT relative to the inflight
// executions that caused them, while the recentRTT is smoothed.
func (l *adaptiveLimiter[R]) updateLimit(recentRTT, meanRTT float64, inflight int, now time.Time) {
	// Check if the limiter was full at any point in the sampling period, and if so, whether executions are queueing. When
	// the limiter isn't full, the limit isn't what's controlling inflight executions, so there's no need to decrease it
	// based on the slope.
	overloaded := inflight >= int(l.limit)
	rttSlope, slopeErr := l.rttSlope.Add(float64(inflight), meanRTT) // NaN if unknown

	// Check if executions are clearly queueing, or if the server clearly has capacity for more, which means the limit is too
	// low, and that any increase in RTT is from the work itself. These aren't opposites, since both are false when the limiter
	// isn't full or the slope isn't clear, given its error. RTTs that vary a lot, such as from a mix of very different
	// executions, can make the slope look steep or flat by chance. A negative slope doesn't mean there's capacity, since it
	// can occur after losing capacity, such as from CPU throttling, when RTT increases while the limit decreases.
	queueing := overloaded && rttSlope-slopeErr > queueingSlope
	hasCapacity := overloaded && math.Abs(rttSlope)+slopeErr < queueingSlope

	// Update the baseline RTT, unless the limiter is full and there may not be capacity, which would cause the baseline and
	// limit to drift upward during an overload. This includes when the slope is unknown, since high limits may change too
	// little, relative to their size, to measure a slope.
	baselineRTT := l.baselineRTT.Value()
	if !overloaded || hasCapacity || baselineRTT == 0 {
		baselineRTT = l.baselineRTT.Add(recentRTT)
	}

	// Update the min RTT. This increases gradually, rather than being reset, so that we don't suddenly forget what RTT is like
	// without a queue, which we may be about to need. It's left unchanged when the limiter is full and there may not be capacity,
	// so that we don't learn the RTT of a queue.
	switch {
	case l.minRTT == 0 || meanRTT < l.minRTT:
		l.minRTT = meanRTT
	case hasCapacity:
		// The higher RTT isn't from a queue, so learn it quickly, else we'd keep decreasing the limit, which wouldn't help
		l.minRTT = util.Smooth(l.minRTT, meanRTT, minRTTIncreaseFactor)
	case !overloaded:
		// We can't rule out a queue, such as from a gradual overload, so only increase enough to eventually forget an old min
		// RTT, such as from lighter work overnight
		l.minRTT = util.Smooth(l.minRTT, meanRTT, minRTTDriftFactor)
	}

	// Calculate the queue size, which is the primary signal that we threshold off of to detect overload
	queueSize := l.computeQueueSize(baselineRTT, recentRTT)

	alpha := alphaFunc(int(l.limit)) // alpha is the queueSize threshold below which we increase
	beta := betaFunc(int(l.limit))   // beta is the queueSize threshold above which we decrease
	minRTTQueueSize := l.computeQueueSize(l.minRTT, meanRTT)
	change, reason := computeChange(queueSize, minRTTQueueSize, alpha, beta, queueing)

	oldLimit := l.limit
	newLimit := oldLimit
	switch change {
	case decrease:
		// Decrease in proportion to the queue, so that a limit that's far above capacity comes down quickly, then slows down
		// as it gets closer to capacity, to avoid decreasing too far. Only do this when the limiter is full, since otherwise
		// the limit isn't what's controlling inflight executions, and a higher RTT may just be from slower work, which needs
		// more inflight executions, not fewer.
		excessQueue := 0
		if overloaded {
			excessQueue = queueSize - beta
			if queueing {
				// The baseline can increase before the slope shows that executions are queueing, which makes the queue look small,
				// so use the min RTT's queue size if it's larger, since it still reflects RTT from before the overload.
				excessQueue = max(excessQueue, minRTTQueueSize-beta)
			}
		}
		newLimit = decreaseLimit(oldLimit, float64(excessQueue))
	case increase:
		newLimit = oldLimit + float64(increaseFunc(int(oldLimit)))
		if hasCapacity {
			// A flat slope while the limiter is full means the limit is too low, and is rejecting executions that there's capacity
			// for, so increase faster. This allows the same settings to work for servers with very different concurrency.
			newLimit = max(newLimit, oldLimit*(1+hasCapacityIncreaseFactor))
		}
	}

	// Get the max inflight over the stabilization window
	maxInflight := inflight
	if l.maxInflightWindow.Configured() {
		maxInflight = l.maxInflightWindow.Add(inflight, now)
	}

	maxLimit := l.computeMaxLimit(maxInflight)
	if newLimit > maxLimit {
		reason = "maxHeadroom"
		if oldLimit > maxLimit {
			// Decrease in proportion to the unused headroom, so that a high initial limit, or one from before inflight executions
			// dropped, comes down before an overload can fill it. This is gradual, since a brief dip in inflight executions doesn't
			// mean the headroom isn't needed. Overload may have already decreased the limit further.
			newLimit = min(newLimit, decreaseLimit(oldLimit, oldLimit-maxLimit))
		} else {
			newLimit = maxLimit
		}
	}

	// Clamp the limit based on absolute min and max
	if newLimit > l.maxLimit {
		newLimit = l.maxLimit
		reason = "max"
	} else if newLimit < l.minLimit {
		newLimit = l.minLimit
		reason = "min"
	}

	l.logLimit(reason, oldLimit, newLimit, maxLimit, queueSize, inflight, recentRTT, baselineRTT, meanRTT, l.minRTT, rttSlope, queueing, hasCapacity)

	if uint(oldLimit) != uint(newLimit) && l.onLimitChanged != nil {
		l.mu.Unlock()
		l.onLimitChanged(LimitChangedEvent{
			OldLimit: uint(oldLimit),
			NewLimit: uint(newLimit),
		})
		l.mu.Lock()
	}

	l.semaphore.SetSize(int(newLimit))
	l.limit = newLimit
}

// computeQueueSize estimates how many executions are queued, based on how much higher the recentRTT is than some other RTT.
func (l *adaptiveLimiter[R]) computeQueueSize(rtt, recentRTT float64) int {
	return int(math.Ceil(l.limit * (1 - rtt/recentRTT)))
}

// decreaseLimit returns the limit decreased in proportion to the excess, which is either queued executions or unused
// headroom, by at least the decreaseFunc.
func decreaseLimit(limit, excess float64) float64 {
	return limit - max(float64(decreaseFunc(int(limit))), excessDecreaseFactor*excess)
}

func computeChange(queueSize, minRTTQueueSize, alpha, beta int, queueing bool) (change limitChange, reason string) {
	if queueSize > beta {
		// This condition handles sudden or severe overload, where recent RTT significantly exceeds the baseline. It doesn't wait
		// for the slope, which takes longer to detect queueing.
		return decrease, "queue"
	} else if queueing && minRTTQueueSize >= alpha {
		// This condition handles gradual or long overload, where the baseline has increased along with recent RTT, so queueSize
		// looks small and the limit would otherwise run away. It also handles overload that only affects some executions, which
		// recent RTT may not reflect. It stops when mean RTT is near its recent minimum, since there's no longer a queue, else
		// the limit could decrease below capacity.
		return decrease, "rttSlope"
	} else if queueSize < alpha {
		// If our queue size is sufficiently small, increase until we detect overload
		return increase, "queue"
	} else {
		// If queueSize is between alpha and beta, leave the limit unchanged
		return hold, "queue"
	}
}

func (l *adaptiveLimiter[R]) logLimit(reason string, oldLimit, limit, maxLimit float64, queueSize, inflight int, recentRTT, baselineRTT, meanRTT, minRTT, rttSlope float64, queueing, hasCapacity bool) {
	if l.logger != nil && l.logger.Enabled(nil, slog.LevelDebug) {
		direction := "hold"
		if limit > oldLimit {
			direction = "increase"
		} else if limit < oldLimit {
			direction = "decrease"
		}
		l.logger.Debug("limit update",
			"direction", direction,
			"reason", reason,
			"inflight", inflight,
			"limit", fmt.Sprintf("%.2f", limit),
			"maxLimit", fmt.Sprintf("%.2f", maxLimit),
			"queueSize", fmt.Sprintf("%d", queueSize),
			"recentRTT", time.Duration(recentRTT).Round(time.Microsecond),
			"baselineRTT", time.Duration(baselineRTT).Round(time.Microsecond),
			"meanRTT", time.Duration(meanRTT).Round(time.Microsecond),
			"minRTT", time.Duration(minRTT).Round(time.Microsecond),
			"rttSlope", fmt.Sprintf("%.2f", rttSlope),
			"queueing", queueing,
			"hasCapacity", hasCapacity)
	}
}

// computeMaxLimit computes the max limit using a provided function, else based on max limit factor, with optional
// logarithmic decay. This leaves enough headroom above the current inflight executions to absorb short load spikes, without
// allowing so many executions that an overload could exhaust memory before the limit can decrease.
func (l *adaptiveLimiter[R]) computeMaxLimit(inflight int) float64 {
	if l.maxLimitFunc != nil {
		return l.maxLimitFunc(inflight)
	}

	effectiveFactor := l.maxLimitFactor
	if l.maxLimitFactorDecay > 0 && inflight > 0 {
		// Apply logarithmic decay, where the factor decreases by the decay amount for each order of magnitude increase in inflights
		effectiveFactor = l.maxLimitFactor - (l.maxLimitFactorDecay * math.Log10(float64(inflight)))
		effectiveFactor = max(effectiveFactor, l.minLimitFactor)
	}
	return float64(inflight) * effectiveFactor
}

func (l *adaptiveLimiter[R]) ToExecutor(_ R) any {
	e := &executor[R]{
		BaseExecutor:    policy.BaseExecutor[R]{},
		blockingLimiter: l,
	}
	e.Executor = e
	return e
}

func (l *adaptiveLimiter[R]) checkPermit(_ context.Context) error {
	if !l.CanAcquirePermit() {
		return ErrExceeded
	}
	return nil
}

func (l *adaptiveLimiter[R]) configRef() *config[R] {
	return &l.config
}

var _ PriorityPermit = &recordingPermit[any]{}

type recordingPermit[R any] struct {
	clock           util.Clock
	limiter         *adaptiveLimiter[R]
	startTime       time.Time
	currentInflight int
	userID          string
	usageTracker    priority.UsageTracker
}

func (p *recordingPermit[R]) Record() {
	if p.userID != "" && p.usageTracker != nil {
		p.RecordUsage(p.userID, -1)
		return
	}

	now := p.clock.Now()
	p.limiter.record(now, now.Sub(p.startTime), p.currentInflight, false)
}

func (p *recordingPermit[R]) RecordUsage(userID string, usage int64) {
	now := p.clock.Now()
	duration := now.Sub(p.startTime)

	if userID != "" && p.usageTracker != nil {
		if usage == -1 {
			usage = duration.Nanoseconds()
		}
		p.usageTracker.RecordUsage(userID, usage)
	}

	p.limiter.record(now, duration, p.currentInflight, false)
}

func (p *recordingPermit[R]) Drop() {
	now := p.clock.Now()
	p.limiter.record(now, now.Sub(p.startTime), p.currentInflight, true)
}
