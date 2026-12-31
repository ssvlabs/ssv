package goclient

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/attestantio/go-eth2-client/api"
	"github.com/stretchr/testify/require"
)

// responseStatusCode reads go-eth2-client's status through wrapping, and is 0 for an error without one;
// isNotFound follows it.
func TestResponseStatusCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, 0},
		{"no status", errors.New("connection refused"), 0},
		{"go-eth2-client error", &api.Error{StatusCode: http.StatusServiceUnavailable}, http.StatusServiceUnavailable},
		{"wrapped go-eth2-client error", fmt.Errorf("produce: %w", &api.Error{StatusCode: http.StatusNotFound}), http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, responseStatusCode(tt.err))
			require.Equal(t, tt.want == http.StatusNotFound, isNotFound(tt.err))
		})
	}
}

func TestIsAlreadyKnown(t *testing.T) {
	rejection := func(status int, body string) error {
		// As go-eth2-client's publish calls return it.
		return errors.Join(errors.New("failed to submit proposal"), &api.Error{StatusCode: status, Data: []byte(body)})
	}

	require.False(t, isAlreadyKnown(nil))
	require.False(t, isAlreadyKnown(errors.New("some other error")))
	require.False(t, isAlreadyKnown(rejection(http.StatusBadRequest, "invalid block")))
	// Lighthouse's equivocation rejection: a conflicting block, not a repeat, so it must stay an error.
	require.False(t, isAlreadyKnown(rejection(http.StatusBadRequest, `{"code":400,"message":"BAD_REQUEST: proposal for this slot and proposer has already been seen","stacktraces":[]}`)))
	require.True(t, isAlreadyKnown(rejection(http.StatusInternalServerError, `{"message":"BLOCK_ERROR_ALREADY_KNOWN"}`)))
	require.True(t, isAlreadyKnown(rejection(http.StatusInternalServerError, `{"message":"EXECUTION_PAYLOAD_ENVELOPE_ERROR_ALREADY_KNOWN"}`)))
	require.True(t, isAlreadyKnown(rejection(http.StatusBadRequest, "block already known")))
	// Teku's answer to a repeated envelope.
	require.True(t, isAlreadyKnown(rejection(http.StatusBadRequest, `{"code":400,"message":"Failed broadcast validation: Already received execution payload envelope with block root 0x01 from builder with index 18446744073709551615"}`)))
	// Lighthouse with --http-duplicate-block-status set to a non-2xx.
	require.True(t, isAlreadyKnown(rejection(http.StatusConflict, `{"code":409,"message":"duplicate block","stacktraces":[]}`)))
}
