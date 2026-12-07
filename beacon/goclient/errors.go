package goclient

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/attestantio/go-eth2-client/api"
)

// errSingleClient adds the client's address and the route to a single-client error, without the request URL a
// transport error quotes (see withoutRequestURL).
func errSingleClient(err error, clientAddr string, routeName string) error {
	return fmt.Errorf("single-client request %s -> %s: %w", clientAddr, routeName, withoutRequestURL(err))
}

// errMultiClient adds the route to a multi-client error, without the request URL a transport error quotes (see
// withoutRequestURL).
func errMultiClient(err error, routeName string) error {
	return fmt.Errorf("multi-client request -> %s: %w", routeName, withoutRequestURL(err))
}

// withoutRequestURL returns the cause of the *url.Error in err's chain, if there is one, in place of err.
// net/http quotes the whole request URL in a transport error, masking only its password, so any credential in
// the beacon address's path or query would show; the client's own Address() masks them.
func withoutRequestURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// isNotFound reports whether err is a beacon-API 404: the beacon node has no such resource (a missing
// route, or no aggregate under a given root), as opposed to a transport or beacon-node failure worth
// retrying.
func isNotFound(err error) bool {
	return responseStatusCode(err) == http.StatusNotFound
}

// responseStatusCode returns the HTTP status of a beacon-API error response, as go-eth2-client's *api.Error
// carries it, or 0 when err carries none.
func responseStatusCode(err error) int {
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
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
