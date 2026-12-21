package failsafehttp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/bulkhead"
	"github.com/failsafe-go/failsafe-go/circuitbreaker"
	"github.com/failsafe-go/failsafe-go/fallback"
	"github.com/failsafe-go/failsafe-go/hedgepolicy"
	"github.com/failsafe-go/failsafe-go/internal/policytesting"
	"github.com/failsafe-go/failsafe-go/internal/testutil"
	"github.com/failsafe-go/failsafe-go/priority"
	"github.com/failsafe-go/failsafe-go/retrypolicy"
	"github.com/failsafe-go/failsafe-go/timeout"
)

func TestClientSuccess(t *testing.T) {
	// Given
	server := testutil.MockResponse(200, "foo")
	rp := NewRetryPolicyBuilder().Build()

	// When / Then
	test(t, server).
		With(rp).
		AssertSuccess(1, 1, 200, "foo")
}

func TestClientRetryPolicyWithError(t *testing.T) {
	// Given
	server := testutil.MockResponse(200, "foo")
	server.Close()

	// When / Then
	test(t, server).
		With(NewRetryPolicyBuilder().ReturnLastFailure().Build()).
		Url("http://localhost:55555").
		AssertFailure(3, 3, syscall.ECONNREFUSED)
}

func TestClientRetryPolicyWith429(t *testing.T) {
	// Given
	server := testutil.MockResponse(429, "foo")
	rp := NewRetryPolicyBuilder().ReturnLastFailure().Build()

	// When / Then
	test(t, server).
		With(rp).
		AssertFailureResult(3, 3, 429, "foo")
}

func TestClientRetryPolicyWith429ThenSuccess(t *testing.T) {
	// Given
	server, setup := testutil.MockFlakyServer(2, 429, 0, "foo")
	rp := NewRetryPolicyBuilder().Build()

	// When / Then
	test(t, server).
		Before(setup).
		With(rp).
		AssertSuccess(3, 3, 200, "foo")
}

// Asserts that responses discarded by retries are drained and closed, so their connection is reused.
func TestClientRetryPolicyReusesConnections(t *testing.T) {
	// Given
	server, conns := testutil.MockConnCountingServer(t, 2)
	rp := NewRetryPolicyBuilder().WithDelay(0).Build()

	// When
	resp, err := NewRoundTripper(server.Client().Transport, rp).RoundTrip(testutil.GetRequest(t, server.URL))

	// Then
	testutil.AssertResponse(t, resp, err, 200, "foo")
	assert.Equal(t, int32(1), conns.Load())
}

// Asserts that the last response is drained and closed when retries are exceeded, since it's not returned.
func TestClientRetryPolicyReleasesLastResponseWhenExceeded(t *testing.T) {
	// Given
	server, conns := testutil.MockConnCountingServer(t, 4)
	rt := NewRoundTripper(server.Client().Transport, NewRetryPolicyBuilder().WithMaxRetries(1).WithDelay(0).Build())

	// When
	for range 2 {
		resp, err := rt.RoundTrip(testutil.GetRequest(t, server.URL))
		assert.Nil(t, resp)
		assert.ErrorIs(t, err, retrypolicy.ErrExceeded)
	}

	// Then
	assert.Equal(t, int32(1), conns.Load())
}

// Asserts that the last response is returned with its body intact when retries are exceeded with ReturnLastFailure.
func TestClientRetryPolicyReturnLastFailureKeepsBody(t *testing.T) {
	// Given
	server, _ := testutil.MockConnCountingServer(t, 2)
	rp := NewRetryPolicyBuilder().WithMaxRetries(1).WithDelay(0).ReturnLastFailure().Build()

	// When
	resp, err := NewRoundTripper(server.Client().Transport, rp).RoundTrip(testutil.GetRequest(t, server.URL))

	// Then
	testutil.AssertResponse(t, resp, err, 503, "foo")
}

// Asserts that hedge results which aren't returned are closed: superseded results right away, and results from canceled
// executions once they complete.
func TestClientHedgePolicyClosesLoserBodies(t *testing.T) {
	testutil.SyncTest(t, func(t *testing.T) {
		// Given
		transport := &testutil.MockTransport{Responses: []testutil.MockTransportResponse{
			{Status: 200, Delay: 200 * time.Millisecond}, // canceled when the winner returns
			{Status: 503}, // superseded
			{Status: 200, Delay: 20 * time.Millisecond}, // winner
		}}
		hp := hedgepolicy.NewBuilderWithDelay[*http.Response](10 * time.Millisecond).
			WithMaxHedges(2).
			CancelIf(testutil.HasStatus(200)).
			Build()

		// When
		resp, err := NewRoundTripper(transport, hp).RoundTrip(testutil.GetRequest(t, "http://example.com"))

		// Then
		transport.AssertClosed(t, true, true, false)
		testutil.AssertResponse(t, resp, err, 200, "2")
	})
}

// Asserts that a hedge loser's retry does not close the winner's body, since the loser's cancel result is the winner's.
func TestClientHedgePolicyWithRetryPolicyKeepsWinnerBody(t *testing.T) {
	testutil.SyncTest(t, func(t *testing.T) {
		// Given
		transport := &testutil.MockTransport{Responses: []testutil.MockTransportResponse{
			{Status: 200, Delay: 100 * time.Millisecond}, // loser
			{Status: 200}, // winner
		}}
		hp := hedgepolicy.NewBuilderWithDelay[*http.Response](10 * time.Millisecond).Build()
		rp := NewRetryPolicyBuilder().WithDelay(0).Build()

		// When
		resp, err := NewRoundTripper(transport, hp, rp).RoundTrip(testutil.GetRequest(t, "http://example.com"))

		// Then
		transport.AssertClosed(t, true, false)
		testutil.AssertResponse(t, resp, err, 200, "1")
	})
}

// Asserts that results discarded by a retry, and by a hedge inside it, are all closed.
func TestClientRetryPolicyWithHedgePolicyClosesBodies(t *testing.T) {
	testutil.SyncTest(t, func(t *testing.T) {
		// Given
		transport := &testutil.MockTransport{Responses: []testutil.MockTransportResponse{
			{Status: 503, Delay: 100 * time.Millisecond}, // hedge loser
			{Status: 503}, // hedge winner, retried
			{Status: 200}, // returned
		}}
		rp := NewRetryPolicyBuilder().WithDelay(0).Build()
		hp := hedgepolicy.NewBuilderWithDelay[*http.Response](10 * time.Millisecond).Build()

		// When
		resp, err := NewRoundTripper(transport, rp, hp).RoundTrip(testutil.GetRequest(t, "http://example.com"))

		// Then
		transport.AssertClosed(t, true, true, false)
		testutil.AssertResponse(t, resp, err, 200, "2")
	})
}

// Asserts that a response which arrives after a timeout is exceeded is closed, since it's not returned.
func TestClientTimeoutClosesLateBody(t *testing.T) {
	testutil.SyncTest(t, func(t *testing.T) {
		// Given
		transport := &testutil.MockTransport{Responses: []testutil.MockTransportResponse{
			{Status: 200, Delay: 100 * time.Millisecond},
		}}
		to := timeout.New[*http.Response](50 * time.Millisecond)

		// When
		resp, err := NewRoundTripper(transport, to).RoundTrip(testutil.GetRequest(t, "http://example.com"))

		// Then
		assert.Nil(t, resp)
		assert.ErrorIs(t, err, timeout.ErrExceeded)
		transport.AssertClosed(t, true)
	})
}

// Asserts that a response which a fallback replaces is closed, since it's not returned.
func TestClientFallbackClosesReplacedBody(t *testing.T) {
	// Given
	transport := &testutil.MockTransport{Responses: []testutil.MockTransportResponse{{Status: 503}}}
	fb := fallback.NewBuilderWithFunc(func(exec failsafe.Execution[*http.Response]) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("fallback"))}, nil
	}).HandleIf(testutil.HasStatus(503)).Build()

	// When
	resp, err := NewRoundTripper(transport, fb).RoundTrip(testutil.GetRequest(t, "http://example.com"))

	// Then
	transport.AssertClosed(t, true)
	testutil.AssertResponse(t, resp, err, 200, "fallback")
}

// Asserts that a response which a fallback returns as its own result is not closed.
func TestClientFallbackKeepsReturnedBody(t *testing.T) {
	// Given
	transport := &testutil.MockTransport{Responses: []testutil.MockTransportResponse{{Status: 503}}}
	fb := fallback.NewBuilderWithFunc(func(exec failsafe.Execution[*http.Response]) (*http.Response, error) {
		return exec.LastResult(), nil
	}).HandleIf(testutil.HasStatus(503)).Build()

	// When
	resp, err := NewRoundTripper(transport, fb).RoundTrip(testutil.GetRequest(t, "http://example.com"))

	// Then
	transport.AssertClosed(t, false)
	testutil.AssertResponse(t, resp, err, 503, "0")
}

// Asserts that a response which a fallback returns as its own result can still be discarded by an outer retry.
func TestClientRetryPolicyWithFallbackClosesBodies(t *testing.T) {
	// Given
	transport := &testutil.MockTransport{Responses: []testutil.MockTransportResponse{{Status: 503}, {Status: 200}}}
	rp := NewRetryPolicyBuilder().WithDelay(0).Build()
	fb := fallback.NewBuilderWithFunc(func(exec failsafe.Execution[*http.Response]) (*http.Response, error) {
		return exec.LastResult(), nil
	}).HandleIf(testutil.HasStatus(503)).Build()

	// When
	resp, err := NewRoundTripper(transport, rp, fb).RoundTrip(testutil.GetRequest(t, "http://example.com"))

	// Then
	transport.AssertClosed(t, true, false)
	testutil.AssertResponse(t, resp, err, 200, "1")
}

func TestClientRetryPolicyWithRedirects(t *testing.T) {
	// Given
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/", http.StatusFound)
	}))
	rp := NewRetryPolicyBuilder().Build()

	// When / Then
	// expected attempts and executions are only 1 since redirects are followed by the HTTP client
	expectedErr := &url.Error{
		Op:  "Get",
		URL: "/",
		Err: errors.New("stopped after 10 redirects"),
	}
	test(t, server).
		With(rp).
		AssertSuccessError(1, 1, expectedErr)
}

func TestClientRetryPolicyWithUnsupportedProtocolScheme(t *testing.T) {
	// Given
	server := testutil.MockResponse(200, "foo")
	rp := NewRetryPolicyBuilder().Build()

	// When / Then
	expectedErr := &url.Error{
		Op:  "Get",
		URL: "rstp://localhost",
		Err: errors.New("unsupported protocol scheme \"rstp\""),
	}
	test(t, server).
		Url("rstp://localhost").
		With(rp).
		AssertSuccessError(1, 1, expectedErr)
}

func TestClientRetryPolicyFallback(t *testing.T) {
	// Given
	server := testutil.MockResponse(429, "bad")
	rp := NewRetryPolicyBuilder().ReturnLastFailure().Build()
	fb := fallback.NewBuilderWithFunc[*http.Response](func(exec failsafe.Execution[*http.Response]) (*http.Response, error) {
		response := &http.Response{}
		response.StatusCode = 200
		response.Body = io.NopCloser(bytes.NewBufferString("fallback"))
		return response, nil
	}).HandleIf(func(response *http.Response, err error) bool {
		return (response != nil && response.StatusCode == 429) || err != nil
	}).Build()

	// When / Then
	test(t, server).
		With(fb, rp).
		AssertSuccess(3, 3, 200, "fallback")
}

func TestClientBulkhead(t *testing.T) {
	// Given
	server := testutil.MockResponse(200, "success")
	bh := bulkhead.New[*http.Response](2)
	bh.TryAcquirePermit()
	bh.TryAcquirePermit()

	// When / Then
	test(t, server).
		With(bh).
		AssertFailure(1, 0, bulkhead.ErrFull)
}

// Asserts that an open circuit breaker prevents executions from occurring, even with outer retries.
func TestClientCircuitBreaker(t *testing.T) {
	// Given
	server := testutil.MockResponse(200, "success")
	cb := circuitbreaker.NewWithDefaults[*http.Response]()
	rp := retrypolicy.NewWithDefaults[*http.Response]()
	cb.Open()

	// When / Then
	test(t, server).
		With(rp, cb).
		AssertFailure(3, 0, circuitbreaker.ErrOpen)
}

func TestClientHedgePolicy(t *testing.T) {
	// Given
	server := testutil.MockDelayedResponse(200, "foo", 100*time.Millisecond)
	stats := &policytesting.Stats{}
	hp := policytesting.WithHedgeStatsAndLogs(hedgepolicy.NewBuilderWithDelay[*http.Response](80*time.Millisecond), stats).Build()

	// When / Then
	test(t, server).
		Reset(stats).
		With(hp).
		AssertSuccess(2, -1, 200, "foo", func() {
			assert.Equal(t, 1, stats.Hedges())
		})
}

// Asserts that providing a context to either the executor or a request that is canceled results in the execution being canceled.
func TestClientCancelWithContext(t *testing.T) {
	slowCtxFn := testutil.ContextWithCancel(time.Second)
	fastCtxFn := testutil.ContextWithCancel(50 * time.Millisecond)

	tests := []struct {
		name         string
		requestCtxFn func() context.Context
		executorCtx  context.Context
	}{
		{
			"with request context",
			fastCtxFn,
			nil,
		},
		{
			"with executor context",
			nil,
			fastCtxFn(),
		},
		{
			"with canceling request context and slow executor context",
			fastCtxFn,
			slowCtxFn(),
		},
		{
			"with canceling executor context and slow request context",
			slowCtxFn,
			fastCtxFn(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Given
			server := testutil.MockDelayedResponse(200, "bad", time.Second)
			t.Cleanup(server.Close)
			rp := retrypolicy.NewBuilder[*http.Response]().AbortOnErrors(context.Canceled).Build()
			executor := failsafe.With(rp)
			if tc.executorCtx != nil {
				executor = executor.WithContext(tc.executorCtx)
			}

			// When / Then
			start := time.Now()
			test(t, server).
				WithExecutor(executor).
				RequestContext(tc.requestCtxFn).
				AssertFailure(1, 1, context.Canceled)
			assert.True(t, start.Add(time.Second).After(time.Now()), "cancellation should immediately exit execution")
		})
	}
}

// Tests that an execution is canceled when a Timeout occurs.
func TestClientCancelWithTimeout(t *testing.T) {
	// Given
	server := testutil.MockDelayedResponse(200, "bad", time.Second)
	to := timeout.New[*http.Response](100 * time.Millisecond)

	// When / Then
	start := time.Now()
	test(t, server).
		With(to).
		AssertFailure(1, 1, timeout.ErrExceeded)
	assert.True(t, start.Add(time.Second).After(time.Now()), "timeout should immediately exit execution")
}

// Tests that the cancellation of a merged context does not prevent a response body from being successfully read.
func TestContextCancellation(t *testing.T) {
	// Asserts that an outer context created by a failsafe RoundTripper is not canceled until after the body is read
	t.Run("with outer context", func(t *testing.T) {
		// Create a server that returns a large response to increase the chance of a race condition
		largeBody := strings.Repeat("x", 100000)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(largeBody))
		}))
		defer server.Close()

		timeoutPolicy := timeout.NewBuilder[*http.Response](10 * time.Minute).Build()
		executor := failsafe.With(timeoutPolicy).WithContext(context.WithValue(context.Background(), "foo", "bar"))
		rt := NewRoundTripperWithExecutor(http.DefaultTransport, executor)

		// Make the request
		reqCtx, reqCancel := context.WithCancel(context.Background())
		defer reqCancel()
		req, err := http.NewRequestWithContext(reqCtx, "GET", server.URL, nil)
		assert.NoError(t, err)

		resp, err := rt.RoundTrip(req)
		assert.NoError(t, err)
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		assert.NoError(t, err)
		assert.Equal(t, largeBody, string(body))
	})

	// Asserts that an inner context created by a failsafe RoundTripper is not canceled until after the body is read
	t.Run("with inner context", func(t *testing.T) {
		// Timeout with a very long duration, so it should never actually trigger.
		timeoutPolicy := timeout.NewBuilder[*http.Response](10 * time.Minute).
			OnTimeoutExceeded(func(e failsafe.ExecutionDoneEvent[*http.Response]) {
				t.Log("timed out by policy")
			}).
			Build()

		executor := failsafe.With(timeoutPolicy).WithContext(context.WithValue(context.Background(), "foo", "bar"))
		rt := NewRoundTripperWithExecutor(http.DefaultTransport, executor)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("test"))
		}))
		defer server.Close()

		req, err := http.NewRequestWithContext(context.Background(), "GET", server.URL, nil)
		assert.NoError(t, err)
		client := &http.Client{Transport: rt}

		resp, err := client.Do(req)
		assert.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		defer resp.Body.Close()

		b, err := io.ReadAll(resp.Body)
		assert.NoError(t, err)
		assert.Greater(t, len(b), 0)
	})
}

type trackedRequestBody struct {
	io.Reader
	closeCalls int
	closeError error
}

func (b *trackedRequestBody) Close() error {
	b.closeCalls++
	return b.closeError
}

func TestBufferedRequestBodyClosed(t *testing.T) {
	readError := errors.New("request body read failed")
	closeError := errors.New("request body close failed")
	tests := []struct {
		name       string
		body       string
		failures   int
		readError  error
		closeError error
		blocked    bool
	}{
		{name: "success", body: "request data"},
		{name: "retry", body: "request data", failures: 2},
		{name: "empty body"},
		{name: "read error", readError: readError, closeError: closeError},
		{name: "blocked circuit", body: "request data", blocked: true},
		{name: "close error", body: "request data", closeError: closeError},
	}

	for _, api := range []string{"request", "round tripper"} {
		t.Run(api, func(t *testing.T) {
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					requestBodies := make(chan string, 3)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, err := io.ReadAll(r.Body)
						assert.NoError(t, err)
						requestBodies <- string(body)
						if len(requestBodies) <= tc.failures {
							w.WriteHeader(http.StatusServiceUnavailable)
						} else {
							w.WriteHeader(http.StatusOK)
						}
						w.Write([]byte("response data"))
					}))
					defer server.Close()

					body := &trackedRequestBody{
						Reader:     strings.NewReader(tc.body),
						closeError: tc.closeError,
					}
					if tc.readError != nil {
						body.Reader = iotest.ErrReader(tc.readError)
					}
					request, err := http.NewRequest(http.MethodPost, server.URL, body)
					if !assert.NoError(t, err) {
						return
					}
					executor := failsafe.With(NewRetryPolicyBuilder().ReturnLastFailure().Build())
					if tc.blocked {
						breaker := circuitbreaker.NewWithDefaults[*http.Response]()
						breaker.Open()
						executor = failsafe.With[*http.Response](breaker)
					}
					client := server.Client()
					defer client.CloseIdleConnections()

					var response *http.Response
					if api == "request" {
						response, err = NewRequestWithExecutor(request, client, executor).Do()
					} else {
						client.Transport = NewRoundTripperWithExecutor(client.Transport, executor)
						response, err = client.Do(request)
					}
					assert.Equal(t, 1, body.closeCalls)
					switch {
					case tc.readError != nil:
						assert.ErrorIs(t, err, tc.readError)
						assert.Nil(t, response)
						assert.Empty(t, requestBodies)
					case tc.blocked:
						assert.ErrorIs(t, err, circuitbreaker.ErrOpen)
						assert.Nil(t, response)
						assert.Empty(t, requestBodies)
					default:
						if !assert.NoError(t, err) || !assert.NotNil(t, response) {
							return
						}
						responseBody, err := io.ReadAll(response.Body)
						assert.NoError(t, err)
						assert.NoError(t, response.Body.Close())
						assert.Equal(t, http.StatusOK, response.StatusCode)
						assert.Equal(t, "response data", string(responseBody))
						assert.Len(t, requestBodies, tc.failures+1)
						for len(requestBodies) > 0 {
							assert.Equal(t, tc.body, <-requestBodies)
						}
					}
					assert.Equal(t, 1, body.closeCalls)
				})
			}
		})
	}
}

func TestBodyReader(t *testing.T) {
	tests := []struct {
		name         string
		input        any
		expectedBody string
		shouldError  bool
	}{
		{"with nil body", nil, "", false},
		{"with *bytes.Buffer body", bytes.NewBufferString("buffer data"), "buffer data", false},
		{"with *bytes.Reader body", bytes.NewReader([]byte("reader data")), "reader data", false},
		{"with io.ReadSeeker body", strings.NewReader("readseeker data"), "readseeker data", false},
		{"with io.Reader body", strings.NewReader("reader only data"), "reader only data", false},
		{"with unsupported body type", 123, "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bodyFunc, err := bodyReader(tc.input)
			if tc.shouldError {
				assert.Error(t, err)
				return
			}
			if bodyFunc == nil {
				assert.Nil(t, tc.input)
				return
			}

			// Assert that the body can be read multiple times
			for range 2 {
				body, err := bodyFunc()
				assert.NoError(t, err)
				bodyData, err := io.ReadAll(body)
				assert.NoError(t, err)
				assert.Equal(t, tc.expectedBody, string(bodyData))
			}
		})
	}
}

func TestNewRoundTripperWithLevel(t *testing.T) {
	runTest := func(ctx context.Context) http.Header {
		var recordedHeaders http.Header

		// Mock server that records headers
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recordedHeaders = r.Header.Clone()
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		client := &http.Client{
			Transport: NewRoundTripperWithLevel(nil),
		}
		req, _ := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
		client.Do(req)

		return recordedHeaders
	}

	t.Run("should add level to headers", func(t *testing.T) {
		ctx := priority.ContextWithLevel(context.Background(), 250)
		headers := runTest(ctx)
		assert.Equal(t, "250", headers.Get(levelHeaderKey))
	})

	t.Run("should add priority to headers", func(t *testing.T) {
		ctx := priority.High.AddTo(context.Background())
		headers := runTest(ctx)
		assert.Equal(t, "3", headers.Get(priorityHeaderKey))
	})

	t.Run("should not modify headers when no level or priority is present", func(t *testing.T) {
		headers := runTest(context.Background())
		assert.Empty(t, headers.Get(levelHeaderKey))
		assert.Empty(t, headers.Get(priorityHeaderKey))
	})
}
