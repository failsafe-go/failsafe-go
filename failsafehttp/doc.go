// Package failsafehttp provides functions and middleware that can be used to integrate Failsafe-go with HTTP.
//
// # Response bodies
//
// When a policy discards a response instead of returning it, failsafehttp closes its body, so it can no longer be read.
// So that the connection can be reused, up to 4KB of the body is drained in the background, for up to 1 second, without
// blocking the policy.
//
// A HedgePolicy discards the responses of hedges that don't win, a Fallback discards a response that it replaces, and a
// Timeout discards a response that arrives after it's exceeded. A RetryPolicy discards a response before any retry
// delay, and when retries are exceeded:
//
//   - Fallback funcs, OnRetryScheduled listeners, and OnRetriesExceeded listeners may read the response body, but should
//     not close it.
//   - OnRetry listeners receive a response whose body has already been closed.
//   - A retrypolicy.ExceededError's LastResult has a closed body. Use ReturnLastFailure to receive the last response
//     with its body intact, which the caller must then close.
package failsafehttp
