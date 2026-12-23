package testutil

import (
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
		io.WriteString(w, body)
	}
}

// FlakyServer responds to its first failTimes requests with a failure status, then with 200, each with the same body.
// It also counts the connections it accepts.
type FlakyServer struct {
	*httptest.Server
	Conns    atomic.Int32
	Requests atomic.Int32
}

// NewFlakyServer returns a started FlakyServer that is closed when the test completes.
func NewFlakyServer(t *testing.T, failTimes int, failStatus int, retryAfterDelay time.Duration, body string) *FlakyServer {
	s := &FlakyServer{}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Requests.Add(1) <= int32(failTimes) {
			if retryAfterDelay > 0 {
				w.Header().Add("Retry-After", strconv.Itoa(int(retryAfterDelay.Seconds())))
			}
			w.WriteHeader(failStatus)
		}
		_, _ = io.WriteString(w, body)
	}))
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			s.Conns.Add(1)
		}
	}
	s.Start()
	t.Cleanup(s.Close)
	return s
}

// Reset makes the server fail its next failTimes requests again.
func (s *FlakyServer) Reset() {
	s.Requests.Store(0)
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
			io.WriteString(w, body)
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
			io.WriteString(w, body)
		case <-request.Context().Done():
			timer.Stop()
		}
	}))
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

// CloseSignalingTransport wraps a transport and sends on Closed each time a response body is closed. Since net/http
// returns a connection to its pool before a body read sees EOF, receiving from Closed after a body is drained and closed
// means its connection is available for reuse.
type CloseSignalingTransport struct {
	next   http.RoundTripper
	Closed chan struct{}
}

// NewCloseSignalingTransport returns a CloseSignalingTransport that wraps next. Closed is buffered, so that closing a
// body doesn't block when nothing is receiving.
func NewCloseSignalingTransport(next http.RoundTripper) *CloseSignalingTransport {
	return &CloseSignalingTransport{next: next, Closed: make(chan struct{}, 16)}
}

func (t *CloseSignalingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if resp != nil {
		resp.Body = &closeSignalingBody{ReadCloser: resp.Body, closed: t.Closed}
	}
	return resp, err
}

type closeSignalingBody struct {
	io.ReadCloser
	closed chan<- struct{}
}

func (b *closeSignalingBody) Close() error {
	err := b.ReadCloser.Close()
	b.closed <- struct{}{}
	return err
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
