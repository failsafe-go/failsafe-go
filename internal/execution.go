package internal

import (
	"github.com/failsafe-go/failsafe-go/common"
)

// Discard releases any resources held by a result that won't be returned, such as an HTTP response body.
func Discard[R any](result *common.PolicyResult[R]) {
	if result != nil && result.DiscardFunc != nil {
		result.DiscardFunc()
	}
}

func FailureResult[R any](err error) *common.PolicyResult[R] {
	return &common.PolicyResult[R]{
		Error: err,
		Done:  true,
	}
}
