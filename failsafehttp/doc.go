// Package failsafehttp provides functions and middleware that can be used to integrate Failsafe-go with HTTP.
//
// # Response bodies
//
// When a policy discards a response instead of returning it, failsafehttp reads up to 4KB of its body, so the
// connection can be reused, and closes it. A HedgePolicy discards the responses of hedges that don't win, a Fallback
// discards a response that it replaces, and a Timeout discards a response that arrives after it's exceeded. A
// RetryPolicy discards a response when scheduling a retry, and when retries are exceeded:
//
//   - Fallback funcs, OnRetryScheduled listeners, and OnRetriesExceeded listeners may read the response body, but should
//     not close it.
//   - A RetryPolicy discards responses asynchronously, so that draining a body cannot block the next attempt. OnRetry
//     listeners and a retrypolicy.ExceededError's LastResult therefore receive a response whose body is being closed
//     and must not be read. Use ReturnLastFailure to receive the last response with its body intact, which the caller
//     must then close.
package failsafehttp
