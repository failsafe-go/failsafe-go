package testutil

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func MockResponse(statusCode int, body string) *httptest.Server {
	return httptest.NewServer(MockHandler(statusCode, body))
}

func MockHandler(statusCode int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, request *http.Request) {
		w.WriteHeader(statusCode)
		fmt.Fprintf(w, body)
	}
}

func MockFlakyServer(failTimes int, responseCode int, retryAfterDelay time.Duration, finalResponse string) (server *httptest.Server, resetFailures func()) {
	failures := atomic.Int32{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if failures.Add(1) <= int32(failTimes) {
				if retryAfterDelay > 0 {
					w.Header().Add("Retry-After", strconv.Itoa(int(retryAfterDelay.Seconds())))
				}
				fmt.Println("Replying with", responseCode)
				w.WriteHeader(responseCode)
			} else {
				fmt.Fprintf(w, finalResponse)
			}
		})), func() {
			failures.Swap(0)
		}
}

func MockDelayedResponse(statusCode int, body string, delay time.Duration) *httptest.Server {
	return httptest.NewServer(MockDelayedHandler(statusCode, body, delay))
}

func MockDelayedHandler(statusCode int, body string, delay time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, request *http.Request) {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
			w.WriteHeader(statusCode)
			fmt.Fprintf(w, body)
		case <-request.Context().Done():
			timer.Stop()
		}
	}
}

func MockDelayedResponseWithEarlyFlush(statusCode int, body string, delay time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.WriteHeader(statusCode)
		w.(http.Flusher).Flush() // Ensure data and error is sent to the client
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
			fmt.Fprintf(w, body)
		case <-request.Context().Done():
			timer.Stop()
		}
	}))
}

// MockConnCountingServer returns a server that responds with a 503 to the first failures requests, then a 200, each
// with a "foo" body, along with a count of the connections it accepted.
func MockConnCountingServer(t *testing.T, failures int32) (*httptest.Server, *atomic.Int32) {
	var requests, conns atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= failures {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_, _ = w.Write([]byte("foo"))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	return server, &conns
}

// MockTransportResponse is a response returned by a MockTransport, after the delay.
type MockTransportResponse struct {
	Status int
	Delay  time.Duration
}

// MockTransport returns the Responses in order, with a body containing the response's index, and records whether each
// body was closed.
type MockTransport struct {
	Responses []MockTransportResponse
	mu        sync.Mutex
	bodies    []*CloseTracker
}

func (m *MockTransport) RoundTrip(*http.Request) (*http.Response, error) {
	m.mu.Lock()
	idx := len(m.bodies)
	body := &CloseTracker{Reader: strings.NewReader(strconv.Itoa(idx))}
	m.bodies = append(m.bodies, body)
	m.mu.Unlock()
	time.Sleep(m.Responses[idx].Delay)
	return &http.Response{StatusCode: m.Responses[idx].Status, Body: body}, nil
}

// AssertClosed waits for each response body to be closed or not, as expected.
func (m *MockTransport) AssertClosed(t *testing.T, expected ...bool) {
	assert.Eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.bodies) != len(expected) {
			return false
		}
		for i, body := range m.bodies {
			if body.Closed() != expected[i] {
				return false
			}
		}
		return true
	}, time.Second, 10*time.Millisecond)
}

// CloseTracker is a body that counts how many times it was closed, and optionally returns an error when closed.
type CloseTracker struct {
	io.Reader
	CloseError error
	closeCalls atomic.Int32
}

func (c *CloseTracker) Close() error {
	c.closeCalls.Add(1)
	return c.CloseError
}

func (c *CloseTracker) CloseCalls() int {
	return int(c.closeCalls.Load())
}

func (c *CloseTracker) Closed() bool {
	return c.CloseCalls() > 0
}

// HasStatus returns a predicate that matches responses with the status code.
func HasStatus(status int) func(*http.Response, error) bool {
	return func(r *http.Response, _ error) bool {
		return r != nil && r.StatusCode == status
	}
}

// GetRequest returns a GET request for the url.
func GetRequest(t *testing.T, url string) *http.Request {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	assert.NoError(t, err)
	return req
}

// AssertResponse asserts that a response was returned with the expected status and body, then closes it.
func AssertResponse(t *testing.T, resp *http.Response, err error, expectedStatus int, expectedBody string) {
	assert.NoError(t, err)
	if !assert.NotNil(t, resp) {
		return
	}
	defer resp.Body.Close()
	assert.Equal(t, expectedStatus, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, expectedBody, string(body))
}
