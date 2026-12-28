package failsafegrpc

import (
	"context"
	"strconv"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/tap"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/internal/util"
	"github.com/failsafe-go/failsafe-go/policy"
	"github.com/failsafe-go/failsafe-go/priority"
)

// NewServerInHandle returns a tap.ServerInHandle that wraps the handler with the policies. This can be used to reject
// requests early, before resources are spent on them. Since a tap.ServerInHandle returns before a request is handled, it
// can't see a request's result or hold a permit while the request is handled. This affects which policies can be used here,
// rather than in a server's NewUnaryServerInterceptor:
//
//   - AdaptiveLimiter and Bulkhead can be used here to reject requests early, but the server also needs an interceptor with
//     the same policy to acquire permits, else requests will not be limited.
//   - RateLimiter can be used here or in an interceptor, but not both, else each request will use two permits.
//   - CircuitBreaker, AdaptiveThrottler, and CachePolicy should be used in an interceptor instead, since they depend on the
//     result of a request.
//
// Since a tap.ServerInHandle is meant to be non-blocking, be sure that a Bulkhead or RateLimiter does not have a wait time
// configured. An AdaptiveLimiter can, since it's only checked here and never waits.
func NewServerInHandle[R any](policies ...failsafe.Policy[R]) tap.ServerInHandle {
	return NewServerInHandleWithExecutor(failsafe.With(policies...))
}

// NewServerInHandleWithExecutor returns a tap.ServerInHandle that wraps the handler with a failsafe.Executor. This can be
// used to reject requests early, before resources are spent on them. See NewServerInHandle for which policies can be used.
func NewServerInHandleWithExecutor[R any](executor failsafe.Executor[R]) tap.ServerInHandle {
	return func(ctx context.Context, info *tap.Info) (context.Context, error) {
		// Merge the request context with the Executor so it's available for policies
		mergedCtx, cancel := util.MergeContexts(ctx, executor.Context())
		defer cancel(nil)

		// Pass a hint to executors that they should perform a check-only execution
		execCtx := context.WithValue(mergedCtx, policy.CheckOnlyKey, true)
		return ctx, executor.WithContext(execCtx).Run(func() error {
			// The execution is a noop since it's meant to be used with load limiting policies
			return nil
		})
	}
}

// NewServerInHandleWithLevel extracts adaptivelimiter priority and level information from an incoming request and adds a
// level to the context that is passed to the innerHandle, and to any interceptors and handlers that follow. If a level is
// present in the incoming request metadata, it's added to the context. If a level is not present but a priority is, and
// ensureLevel is true, then the priority will be converted to a level, else if a priority is present it will be passed
// through the context. If the context already has a level, it's not changed.
//
// This can be used with a prioritized AdaptiveLimiter to reject requests early. Since a tap.ServerInHandle only checks if
// an AdaptiveLimiter has capacity, an interceptor is also needed to acquire permits:
//
//	grpc.NewServer(
//		grpc.InTapHandle(failsafegrpc.NewServerInHandleWithLevel(failsafegrpc.NewServerInHandle(limiter), true)),
//		grpc.UnaryInterceptor(failsafegrpc.NewUnaryServerInterceptor(limiter)),
//	)
func NewServerInHandleWithLevel(innerHandle tap.ServerInHandle, ensureLevel bool) tap.ServerInHandle {
	return func(ctx context.Context, info *tap.Info) (context.Context, error) {
		return innerHandle(contextWithLevel(ctx, ensureLevel), info)
	}
}

// NewUnaryServerInterceptor returns a grpc.UnaryServerInterceptor that wraps the handler with the policies. This can be
// used to limit server side load with any policy. To also reject requests before resources are spent on them, see
// NewServerInHandle.
// R is the response type.
func NewUnaryServerInterceptor[R any](policies ...failsafe.Policy[R]) grpc.UnaryServerInterceptor {
	return NewUnaryServerInterceptorWithExecutor(failsafe.With(policies...))
}

// NewUnaryServerInterceptorWithExecutor returns a grpc.UnaryServerInterceptor that wraps the handler with a
// failsafe.Executor. This can be used to limit server side load with any policy. To also reject requests before resources
// are spent on them, see NewServerInHandleWithExecutor.
// R is the response type.
func NewUnaryServerInterceptorWithExecutor[R any](executor failsafe.Executor[R]) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		// Merge the request context with the Executor so it's available for policies
		mergedCtx, cancel := util.MergeContexts(ctx, executor.Context())
		defer cancel(nil)

		return executor.WithContext(mergedCtx).GetWithExecution(func(exec failsafe.Execution[R]) (R, error) {
			resp, err := handler(exec.Context(), req)
			var response R
			response, _ = resp.(R)
			return response, err
		})
	}
}

// NewUnaryServerInterceptorWithLevel extracts adaptivelimiter priority and level information from an incoming request
// and adds a level to the handling context. If a level is present in the incoming request metadata, it's added to the
// context. If a level is not present but a priority is, and ensureLevel is true, then the priority will be converted
// to a level, else if a priority is present it will be passed through the context. If the context already has a level,
// such as from NewServerInHandleWithLevel, it's not changed.
func NewUnaryServerInterceptorWithLevel(ensureLevel bool) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return handler(contextWithLevel(ctx, ensureLevel), req)
	}
}

// contextWithLevel returns a context with the level or priority from the ctx's incoming metadata, if any. If the ctx
// already has a level, it's returned as is, so that a priority is only converted to a level once per request.
func contextWithLevel(ctx context.Context, ensureLevel bool) context.Context {
	if ctx.Value(priority.LevelKey) != nil {
		return ctx
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if levels := md.Get(levelMetadataKey); len(levels) > 0 {
			if level, err := strconv.Atoi(levels[0]); err == nil {
				return priority.ContextWithLevel(ctx, level)
			}
		}
		if priorities := md.Get(priorityMetadataKey); len(priorities) > 0 {
			if priorityInt, err := strconv.Atoi(priorities[0]); err == nil {
				p := priority.Priority(priorityInt)
				if ensureLevel {
					return priority.ContextWithLevel(ctx, p.RandomLevel())
				} else {
					return p.AddTo(ctx)
				}
			}
		}
	}
	return ctx
}
