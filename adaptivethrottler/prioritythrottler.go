package adaptivethrottler

import (
	"context"
	"math/rand/v2"
	"sync/atomic"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/internal"
	"github.com/failsafe-go/failsafe-go/policy"
	"github.com/failsafe-go/failsafe-go/priority"
)

// PriorityThrottler is an adaptive throttler that throttles load probabalistically based on recent failures. When
// throttling is needed, it uses a Prioritizer to determine which priority levels should be rejected, allowing
// higher-priority executions to proceed while shedding lower-priority load. Throttlers that share a Prioritizer each
// reject executions based on their own failure rate.
//
// R is the execution result type. This type is concurrency safe.
type PriorityThrottler[R any] interface {
	failsafe.Policy[R]
	Metrics

	// AcquirePermit attempts to acquire a permit for an execution at the priority or level contained in the context,
	// returning ErrExceeded if one could not be acquired. A priority can be stored in the context using the PriorityKey, or
	// a level can be stored in the context using the LevelKey, else priority.VeryLow is used. The priority or level must be
	// greater than the current rejection threshold for admission. Levels must be between 0 and 499.
	//
	// Example usage:
	//   ctx := priority.ContextWithPriority(context.Background(), priority.High)
	//   permit, err := throttler.AcquirePermit(ctx)
	AcquirePermit(ctx context.Context) error

	// AcquirePermitWithPriority attempts to acquire a permit for an execution at the given priority, returning ErrExceeded
	// if one could not be acquired. The priority must be greater than the current rejection threshold for
	// admission.
	AcquirePermitWithPriority(priority priority.Priority) error

	// AcquirePermitWithLevel attempts to acquire a permit for an execution at the given level, returning ErrExceeded if one
	// could not be acquired. The level must be greater than the current rejection threshold for admission.
	AcquirePermitWithLevel(level int) error

	// TryAcquirePermit attempts to acquire a permit for an execution at the priority or level contained in the context,
	// returning whether one could be acquired. A priority can be stored in the context using the PriorityKey, or a level can
	// be stored in the context using the LevelKey, else priority.VeryLow is used. The priority or level must be greater than
	// the current rejection threshold for admission. Levels must be between 0 and 499.
	//
	// Example usage:
	//   ctx := priority.ContextWithPriority(context.Background(), priority.High)
	//   permit, err := throttler.AcquirePermit(ctx)
	TryAcquirePermit(ctx context.Context) bool

	// TryAcquirePermitWithPriority attempts to acquire a permit for an execution at the given priority, returning whether
	// one could be acquired. The priority must be greater than the current rejection threshold for admission.
	TryAcquirePermitWithPriority(priority priority.Priority) bool

	// TryAcquirePermitWithLevel attempts to acquire a permit for an execution at the given level, returning whether one
	// could be acquired. The level must be greater than the current rejection threshold for admission.
	TryAcquirePermitWithLevel(level int) bool

	// RecordResult records an execution result as a success or failure based on the failure handling configuration.
	RecordResult(result R)

	// RecordError records an error as a success or failure based on the failure handling configuration.
	RecordError(err error)

	// RecordSuccess records an execution success.
	RecordSuccess()

	// RecordFailure records an execution failure.
	RecordFailure()
}

type priorityThrottler[R any] struct {
	*adaptiveThrottler[R]
	prioritizer *internal.BasePrioritizer[*throttlerStats]

	// Mutable state
	RejectionThresh atomic.Int32
}

func (*priorityThrottler[R]) ResultAgnostic() {}

func (t *priorityThrottler[R]) AcquirePermit(ctx context.Context) error {
	return t.AcquirePermitWithLevel(t.prioritizer.LevelFromContext(ctx))
}

func (t *priorityThrottler[R]) AcquirePermitWithPriority(priority priority.Priority) error {
	return t.AcquirePermitWithLevel(priority.RandomLevel())
}

func (t *priorityThrottler[R]) AcquirePermitWithLevel(level int) error {
	// Record the level whether or not we admit it, so the tracker reflects the mix of traffic being
	// offered rather than only what survived. A survivor's view leans high, dragging the threshold up
	// with it, which sheds more than the rejection rate asks and persists after the backend recovers.
	t.prioritizer.LevelTracker.RecordLevel(level)

	// Admit levels that meet the throttler's rejection threshold
	if level >= int(t.RejectionThresh.Load()) {
		return nil
	}

	// Maintain min flow to prevent starvation
	if rand.Float64() < 1.0-t.maxRejectionRate {
		return nil
	}

	t.RecordFailure()
	return ErrExceeded
}

func (t *priorityThrottler[R]) TryAcquirePermit(ctx context.Context) bool {
	return t.AcquirePermit(ctx) == nil
}

func (t *priorityThrottler[R]) TryAcquirePermitWithPriority(priority priority.Priority) bool {
	return t.AcquirePermitWithPriority(priority) == nil
}

func (t *priorityThrottler[R]) TryAcquirePermitWithLevel(level int) bool {
	return t.AcquirePermitWithLevel(level) == nil
}

func (t *priorityThrottler[R]) ToExecutor(_ R) any {
	pte := &priorityExecutor[R]{
		BaseExecutor: policy.BaseExecutor[R]{
			BaseFailurePolicy: t.BaseFailurePolicy,
		},
		priorityThrottler: t,
	}
	pte.Executor = pte
	return pte
}

// Implements Stats for throttler statistics.
type throttlerStats struct {
	rejectionRate float64
}

func (s *throttlerStats) ComputeRejectionRate() float64 {
	return s.rejectionRate
}

func (s *throttlerStats) DebugLogArgs() []any {
	return nil
}

func (t *priorityThrottler[R]) getThrottlerStats() *throttlerStats {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.Expire()
	return &throttlerStats{rejectionRate: t.computeRejectionRate()}
}

// calibrate sets the throttler's rejection rate and threshold based on its own recent executions, so that failures for
// other throttlers that share the prioritizer do not cause this throttler to reject executions.
func (t *priorityThrottler[R]) calibrate() {
	t.mu.Lock()
	t.rejectionRate = t.computeRejectionRate()
	rejectionRate := t.rejectionRate
	t.mu.Unlock()

	t.RejectionThresh.Store(int32(t.prioritizer.ThresholdForRate(rejectionRate)))
}
