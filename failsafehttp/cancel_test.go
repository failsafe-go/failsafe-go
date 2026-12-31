package failsafehttp

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/failsafe-go/failsafe-go/internal/testutil"
	"github.com/failsafe-go/failsafe-go/retrypolicy"
	"github.com/failsafe-go/failsafe-go/timeout"
)

// childCountingContext is a context that is never done and counts the child contexts that are attached to it and not
// yet released. The context package attaches a cancellable child to a parent of an unknown type through its AfterFunc
// method, and calls the returned stop func when the child is canceled.
type childCountingContext struct {
	context.Context
	done     chan struct{}
	mu       sync.Mutex
	attached int
}

func newChildCountingContext() *childCountingContext {
	return &childCountingContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *childCountingContext) Done() <-chan struct{} { return c.done }

func (c *childCountingContext) AfterFunc(f func()) func() bool {
	c.mu.Lock()
	c.attached++
	c.mu.Unlock()
	var once sync.Once
	return func() bool {
		once.Do(func() {
			c.mu.Lock()
			c.attached--
			c.mu.Unlock()
		})
		return true
	}
}

func (c *childCountingContext) children() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attached
}

// Asserts that a request that fails after its last response was discarded leaves no context attached to the request's
// context.
func TestClientRetryPolicyExceededReleasesTimeoutContext(t *testing.T) {
	server := testutil.MockResponse(500, "")
	defer server.Close()
	ctx := newChildCountingContext()
	rp := NewRetryPolicyBuilder().WithMaxRetries(1).WithDelay(0).Build()
	client := http.Client{Transport: NewRoundTripper(nil, timeout.New[*http.Response](10*time.Second), rp)}

	for range 10 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		assert.NoError(t, err)
		resp, err := client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		assert.ErrorIs(t, err, retrypolicy.ErrExceeded)
	}

	assert.Eventually(t, func() bool { return ctx.children() == 0 }, time.Second, 10*time.Millisecond,
		"contexts still attached to the request context")
}
