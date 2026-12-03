package goclient

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/attestantio/go-eth2-client/api"
)

// errSingleClient wraps provided error adding more details to it, useful for single-client errors.
func errSingleClient(err error, clientAddr string, routeName string) error {
	return fmt.Errorf("single-client request %s -> %s: %w", clientAddr, routeName, err)
}

// errMultiClient wraps provided error adding more details to it, useful for multi-client errors.
func errMultiClient(err error, routeName string) error {
	return fmt.Errorf("multi-client request -> %s: %w", routeName, err)
}

// isNotFound reports whether err is a beacon-API 404: the beacon node has no such resource (a missing
// route, or no aggregate under a given root), as opposed to a transport or beacon-node failure worth
// retrying.
func isNotFound(err error) bool {
	return responseStatusCode(err) == http.StatusNotFound
}

// isMethodOrPathMissing reports whether err is a 404 or 405: the beacon node lacks the endpoint or method,
// so produce falls back from the POST to the legacy GET.
func isMethodOrPathMissing(err error) bool {
	status := responseStatusCode(err)
	return status == http.StatusNotFound || status == http.StatusMethodNotAllowed
}

// responseStatusCode returns the HTTP status of a beacon-API error response, or 0 when err carries none.
// It reads both transports this package speaks: go-eth2-client's typed *api.Error, and the
// *httpStatusError of the hand-rolled Gloas block production.
func responseStatusCode(err error) int {
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.status
	}
	return 0
}

// isAlreadyKnown reports whether err is a beacon node refusing a published object it already has. Most
// beacon nodes answer a repeat with a 2xx, and beacon-APIs has no standard code for those that don't, so
// match on the message: Lodestar's 500 "BLOCK_ERROR_ALREADY_KNOWN" (before v1.47) and
// "EXECUTION_PAYLOAD_ENVELOPE_ERROR_ALREADY_KNOWN" (before v1.46), and Lighthouse's "duplicate block" when
// --http-duplicate-block-status is not a 2xx.
func isAlreadyKnown(err error) bool {
	var apiErr *api.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	body := strings.ToLower(string(apiErr.Data))
	return strings.Contains(body, "already known") || strings.Contains(body, "already_known") ||
		strings.Contains(body, "duplicate block")
}
