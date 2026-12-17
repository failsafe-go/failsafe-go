package bulkhead

import (
	"errors"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/common"
	"github.com/failsafe-go/failsafe-go/internal"
	"github.com/failsafe-go/failsafe-go/policy"
)

// executor is a policy.Executor that handles failures according to a Bulkhead.
type executor[R any] struct {
	policy.BaseExecutor[R]
	*bulkhead[R]
}

var _ policy.Executor[any] = &executor[any]{}

func (e *executor[R]) PreExecute(exec policy.ExecutionInternal[R]) *common.PolicyResult[R] {
	if err := e.AcquirePermitWithMaxWait(exec.Context(), e.maxWaitTime); err != nil {
		// Check for cancellation while waiting for a permit
		if canceled, cancelResult := exec.IsCanceledWithResult(); canceled {
			return cancelResult
		}
		if e.onFull != nil && errors.Is(err, ErrFull) {
			e.onFull(failsafe.ExecutionEvent[R]{
				ExecutionAttempt: exec,
			})
		}
		return internal.FailureResult[R](err)
	}
	if e.onAcquired != nil {
		e.onAcquired(failsafe.ExecutionEvent[R]{ExecutionAttempt: exec})
	}
	return nil
}

func (e *executor[R]) Apply(innerFn func(failsafe.Execution[R]) *common.PolicyResult[R]) func(failsafe.Execution[R]) *common.PolicyResult[R] {
	return e.BaseExecutor.Apply(func(exec failsafe.Execution[R]) *common.PolicyResult[R] {
		// Release the permit if innerFn panics, since PostExecute will not be called
		returned := false
		defer func() {
			if !returned {
				e.bulkhead.ReleasePermit()
			}
		}()
		result := innerFn(exec)
		returned = true
		return result
	})
}

func (e *executor[R]) PostExecute(exec policy.ExecutionInternal[R], result *common.PolicyResult[R]) *common.PolicyResult[R] {
	if e.onReleased != nil {
		e.onReleased(failsafe.ExecutionEvent[R]{ExecutionAttempt: exec})
	}
	e.bulkhead.ReleasePermit()
	return result
}
