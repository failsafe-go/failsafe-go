package circuitbreaker

import (
	"github.com/failsafe-go/failsafe-go/common"
	"github.com/failsafe-go/failsafe-go/internal"
	"github.com/failsafe-go/failsafe-go/policy"
)

// executor is a policy.Executor that handles failures according to a CircuitBreaker.
type executor[R any] struct {
	policy.BaseExecutor[R]
	*circuitBreaker[R]

	// The generation in which the permit for this execution was acquired.
	generation uint64
}

var _ policy.Executor[any] = &executor[any]{}

func (e *executor[R]) PreExecute(_ policy.ExecutionInternal[R]) *common.PolicyResult[R] {
	e.mu.Lock()
	generation, acquired := e.acquirePermit()
	e.mu.Unlock()
	if !acquired {
		return internal.FailureResult[R](ErrOpen)
	}
	e.generation = generation
	return nil
}

func (e *executor[R]) OnSuccess(exec policy.ExecutionInternal[R], result *common.PolicyResult[R]) {
	e.BaseExecutor.OnSuccess(exec, result)
	e.recordSuccessIn(e.generation)
}

func (e *executor[R]) OnFailure(exec policy.ExecutionInternal[R], result *common.PolicyResult[R]) *common.PolicyResult[R] {
	e.BaseExecutor.OnFailure(exec, result)

	// Wrap the result in the execution, so it's available when computing a delay
	e.recordFailureIn(e.generation, exec.CopyWithResult(result))
	return result
}
