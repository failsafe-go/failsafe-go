package failsafehttp

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/failsafe-go/failsafe-go/internal/testutil"
)

func TestDelayFunc(t *testing.T) {
	delayFor := func(status int, retryAfter string) time.Duration {
		resp := &http.Response{StatusCode: status, Header: http.Header{}}
		if retryAfter != "" {
			resp.Header.Set("Retry-After", retryAfter)
		}
		return DelayFunc(testutil.TestExecution[*http.Response]{TheLastResult: resp})
	}

	t.Run("seconds", func(t *testing.T) {
		assert.Equal(t, 3*time.Second, delayFor(http.StatusTooManyRequests, "3"))
	})

	t.Run("http date", func(t *testing.T) {
		date := time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat)
		delay := delayFor(http.StatusServiceUnavailable, date)
		assert.Greater(t, delay, 8*time.Second)
		assert.LessOrEqual(t, delay, 10*time.Second)
	})

	t.Run("http date in the past", func(t *testing.T) {
		date := time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)
		assert.Equal(t, time.Duration(0), delayFor(http.StatusTooManyRequests, date))
	})

	t.Run("invalid", func(t *testing.T) {
		assert.Equal(t, time.Duration(-1), delayFor(http.StatusTooManyRequests, "soon"))
	})

	t.Run("missing", func(t *testing.T) {
		assert.Equal(t, time.Duration(-1), delayFor(http.StatusTooManyRequests, ""))
	})

	t.Run("other status", func(t *testing.T) {
		assert.Equal(t, time.Duration(-1), delayFor(http.StatusInternalServerError, "3"))
	})
}
