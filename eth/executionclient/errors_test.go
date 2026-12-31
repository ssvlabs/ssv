package executionclient

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// stubRPCError implements rpc.Error so the JSON-RPC error-code predicates can be exercised without
// a live server.
type stubRPCError struct {
	code int
	msg  string
}

func (e stubRPCError) Error() string  { return e.msg }
func (e stubRPCError) ErrorCode() int { return e.code }

func TestIsRPCMethodUnavailableError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"method not found -32601", stubRPCError{code: errCodeMethodNotFound, msg: "not found"}, true},
		{"method not supported -32004", stubRPCError{code: errCodeMethodNotSupported, msg: "not supported"}, true},
		{"limit exceeded -32005", stubRPCError{code: -32005, msg: "limit"}, false},
		{"plain error", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isRPCMethodUnavailableError(tc.err))
		})
	}
}
