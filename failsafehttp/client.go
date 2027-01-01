package failsafehttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/internal/util"
	"github.com/failsafe-go/failsafe-go/policy"
	"github.com/failsafe-go/failsafe-go/priority"
)

const (
	priorityHeaderKey = "X-Failsafe-Priority"
	levelHeaderKey    = "X-Failsafe-Level"

	// maxDrainBytes is the most that discard reads from a body, similar to the approach used in net/http/client.go.
	maxDrainBytes = 4096

	// drainTimeout is the most time that a discarded body's drain may take before it's abandoned and the connection is
	// closed.
	drainTimeout = time.Second
)

// errDrainTimeout indicates an error occurred while draining a discarded response.
var errDrainTimeout = errors.New("failsafehttp: timed out while draining discarded response")

type roundTripper struct {
	next     http.RoundTripper
	executor failsafe.Executor[*http.Response]
}

// NewRoundTripper returns a new http.RoundTripper that will perform failsafe round trips via the policies and
// innerRoundTripper. If innerRoundTripper is nil, http.DefaultTransport will be used. The policies are composed around
// requests and will handle responses in reverse order.
func NewRoundTripper(innerRoundTripper http.RoundTripper, policies ...failsafe.Policy[*http.Response]) http.RoundTripper {
	return NewRoundTripperWithExecutor(innerRoundTripper, failsafe.With(policies...))
}

// NewRoundTripperWithExecutor returns a new http.RoundTripper that will perform failsafe round trips via the executor and
// innerRoundTripper. If innerRoundTripper is nil, http.DefaultTransport will be used.
func NewRoundTripperWithExecutor(innerRoundTripper http.RoundTripper, executor failsafe.Executor[*http.Response]) http.RoundTripper {
	if innerRoundTripper == nil {
		innerRoundTripper = http.DefaultTransport
	}
	return &roundTripper{
		next:     innerRoundTripper,
		executor: executor,
	}
}

type levelRoundTripper struct {
	next http.RoundTripper
}

// NewRoundTripperWithLevel propagates adaptivelimiter priority and level information from a client context to
// a server via HTTP headers. If a level is present it's propagated, else a priority is propagated if present.
func NewRoundTripperWithLevel(innerRoundTripper http.RoundTripper) http.RoundTripper {
	if innerRoundTripper == nil {
		innerRoundTripper = http.DefaultTransport
	}
	return &levelRoundTripper{next: innerRoundTripper}
}

func (p *levelRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()

	if untypedLevel := ctx.Value(priority.LevelKey); untypedLevel != nil {
		if level, ok := untypedLevel.(int); ok {
			req = req.Clone(ctx)
			req.Header.Set(levelHeaderKey, strconv.Itoa(level))
		}
	} else if untypedPriority := ctx.Value(priority.PriorityKey); untypedPriority != nil {
		if priority, ok := untypedPriority.(priority.Priority); ok {
			req = req.Clone(ctx)
			req.Header.Set(priorityHeaderKey, strconv.Itoa(int(priority)))
		}
	}

	return p.next.RoundTrip(req)
}

func (r *roundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return doRequest(request, r.executor, r.next.RoundTrip)
}

type Request struct {
	executor failsafe.Executor[*http.Response]
	request  *http.Request
	client   *http.Client
}

// NewRequest creates and returns a new Request that will perform failsafe round trips via the request, client, and
// policies. The policies are composed around requests and will handle responses in reverse order.
func NewRequest(request *http.Request, client *http.Client, policies ...failsafe.Policy[*http.Response]) *Request {
	return NewRequestWithExecutor(request, client, failsafe.With(policies...))
}

// NewRequestWithExecutor creates and returns a new Request that will perform failsafe round trips via the request,
// client, and executor.
func NewRequestWithExecutor(request *http.Request, client *http.Client, executor failsafe.Executor[*http.Response]) *Request {
	return &Request{
		executor: executor,
		request:  request,
		client:   client,
	}
}

func (r *Request) Do() (*http.Response, error) {
	return doRequest(r.request, r.executor, r.client.Do)
}

func doRequest(request *http.Request, executor failsafe.Executor[*http.Response], reqFn func(r *http.Request) (*http.Response, error)) (resp *http.Response, e error) {
	bodyFunc, err := requestBodyReader(request.Body)
	if err != nil {
		return nil, err
	}

	cancelOnNoResponse := func(r *http.Response, cancel context.CancelCauseFunc) {
		if r != nil {
			if _, ok := r.Body.(*bodyWithCancel); ok {
				return // bodyWithCancel will handle context cancellation
			}
		}
		cancel(nil)
	}

	// Merge the request context with the Executor so it's available for policies
	ctxOuter, cancelOuter := util.MergeContexts(request.Context(), executor.Context())
	defer func() {
		// Calls cancelOuter if a bodyWithCancel is not returned
		cancelOnNoResponse(resp, cancelOuter)
	}()
	if ctxOuter != executor.Context() {
		executor = executor.WithContext(ctxOuter)
	}

	return executor.GetWithExecution(func(exec failsafe.Execution[*http.Response]) (r *http.Response, e error) {
		// Merge the latest execution context into the request for each attempt. The attempt's context is always
		// cancellable, so that the drain of a discarded body can be bounded.
		ctxInner, cancelInner := util.MergeContextsCancellable(request.Context(), exec.Context())
		defer func() {
			// Calls cancelInner if a bodyWithCancel is not returned
			cancelOnNoResponse(r, cancelInner)
		}()
		req := request.WithContext(ctxInner)

		// Get new body for each attempt
		if bodyFunc != nil {
			if body, err := bodyFunc(); err != nil {
				return nil, err
			} else {
				if c, ok := body.(io.ReadCloser); ok {
					req.Body = c
				} else {
					req.Body = io.NopCloser(body)
				}
			}
		}

		r, e = reqFn(req)
		if e != nil {
			return
		}

		// Wrap the response body to cancel both contexts when the body is closed, and to release it if it's discarded
		body := &bodyWithCancel{
			ReadCloser:  r.Body,
			drainable:   isDrainable(r),
			cancelOuter: cancelOuter,
			cancelInner: cancelInner,
		}
		if execInternal, ok := exec.(policy.ExecutionInternal[*http.Response]); ok {
			body.cancelFn = execInternal.DeferCancel()
			execInternal.SetDiscardFunc(body.discard)
		}
		r.Body = body
		return
	})
}

// requestBodyReader returns a function that can repeatedly read the untypedBody of an http.Request.
func requestBodyReader(untypedBody any) (func() (io.Reader, error), error) {
	switch body := untypedBody.(type) {
	case nil:
		return nil, nil

	case *bytes.Buffer:
		return func() (io.Reader, error) {
			return bytes.NewReader(body.Bytes()), nil
		}, nil

	// Match bytes.Reader first to avoid seeking via ReadSeeker match
	case *bytes.Reader:
		buf, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		return func() (io.Reader, error) {
			return bytes.NewReader(buf), nil
		}, nil

	case io.ReadSeeker:
		// Hedges may still be reading when another attempt starts. Give each
		// attempt its own cursor without buffering large uploads.
		if r, ok := body.(io.ReaderAt); ok {
			return func() (io.Reader, error) {
				return io.NewSectionReader(r, 0, math.MaxInt64), nil
			}, nil
		}
		var mu sync.Mutex
		return func() (io.Reader, error) {
			return &attemptReader{body: body, mu: &mu}, nil
		}, nil

	case io.Reader:
		if closer, ok := body.(io.Closer); ok {
			defer closer.Close()
		}
		buf, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		return func() (io.Reader, error) {
			if len(buf) == 0 {
				return http.NoBody, nil
			}
			return bytes.NewReader(buf), nil
		}, nil

	default:
		return nil, fmt.Errorf("unsupported body type %T", untypedBody)
	}
}

// attemptReader is used for seekable bodies without ReadAt. Positioning
// and reading must be atomic with respect to every other attempt.
type attemptReader struct {
	body   io.ReadSeeker
	mu     *sync.Mutex
	offset int64
}

func (r *attemptReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.body.Seek(r.offset, io.SeekStart); err != nil {
		return 0, err
	}
	n, err := r.body.Read(p)
	r.offset += int64(n)
	return n, err
}

// bodyWithCancel wraps a response body and calls the cancel functions when the body is closed.
type bodyWithCancel struct {
	io.ReadCloser
	drainable   bool
	cancelOuter func(error)
	cancelInner func(error)
	cancelFn    func()
	discarded   bool
}

// Close closes the body and cancels its contexts.
func (b *bodyWithCancel) Close() error {
	if b.discarded {
		return nil
	}
	defer func() {
		b.cancelOuter(nil)
		b.cancelInner(nil)
		if b.cancelFn != nil {
			b.cancelFn()
		}
	}()
	return b.ReadCloser.Close()
}

// discard releases a response that a policy won't return, without blocking. The body reads as closed right away, and is
// drained and closed in the background, for up to drainTimeout. Unlike Close, it leaves the outer context and cancelFn
// alone, since the execution is still in progress.
func (b *bodyWithCancel) discard() {
	if b.discarded {
		return
	}
	b.discarded = true
	body := b.ReadCloser
	b.ReadCloser = discardedBody{}

	go func() {
		if b.drainable {
			timer := time.AfterFunc(drainTimeout, func() {
				b.cancelInner(errDrainTimeout)
			})
			_, _ = io.Copy(io.Discard, io.LimitReader(body, maxDrainBytes))
			timer.Stop()
		}
		_ = body.Close()
		b.cancelInner(nil)
	}()
}

// isDrainable returns whether draining a discarded response's body could allow its connection to be reused. HTTP/2
// connections survive a body being closed early, and bodies longer than maxDrainBytes can't be drained to EOF.
func isDrainable(r *http.Response) bool {
	return r.ProtoMajor < 2 && r.ContentLength <= maxDrainBytes
}

// discardedBody is the body of a discarded response, which reads as closed.
type discardedBody struct{}

func (discardedBody) Read([]byte) (int, error) { return 0, http.ErrBodyReadAfterClose }
func (discardedBody) Close() error             { return nil }
