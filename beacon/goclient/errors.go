package goclient

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/attestantio/go-eth2-client/api"

	"github.com/ssvlabs/ssv/utils/format"
)

// errSingleClient adds the client's address and the route to a single-client error, masking the request URL
// a transport error quotes (see maskRequestURL).
func errSingleClient(err error, clientAddr string, routeName string) error {
	return fmt.Errorf("single-client request %s -> %s: %w", clientAddr, routeName, maskRequestURL(err))
}

// errMultiClient adds the route to a multi-client error, masking the request URL as errSingleClient does.
func errMultiClient(err error, routeName string) error {
	return fmt.Errorf("multi-client request -> %s: %w", routeName, maskRequestURL(err))
}

// maskRequestURL masks the request URL that a *url.Error in err's chain quotes, as format.RedactURL does; any
// other err, nil included, comes back as it is. net/http quotes the whole URL in a transport error, masking
// only its password, so any credential in the beacon address's path or query would show. The masked error
// still wraps err, so a cancellation joined beside the transport error still matches errors.Is.
func maskRequestURL(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	// url.Error prints its URL quoted, and the wrappers above it carry that text in their own, so the quoted
	// form is replaced throughout.
	masked := strings.ReplaceAll(err.Error(), strconv.Quote(urlErr.URL), strconv.Quote(format.RedactURL(urlErr.URL)))
	return &maskedURLError{err: err, text: masked}
}

// maskedURLError is err with its text replaced by maskRequestURL's masked copy.
type maskedURLError struct {
	err  error
	text string
}

func (e *maskedURLError) Error() string { return e.text }
func (e *maskedURLError) Unwrap() error { return e.err }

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
// match on the message: Teku's 400 "Already received execution payload envelope", Lodestar's 500
// "BLOCK_ERROR_ALREADY_KNOWN" (before v1.47) and "EXECUTION_PAYLOAD_ENVELOPE_ERROR_ALREADY_KNOWN" (before
// v1.46), and Lighthouse's "duplicate block" when --http-duplicate-block-status is not a 2xx.
func isAlreadyKnown(err error) bool {
	var apiErr *api.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	body := strings.ToLower(string(apiErr.Data))
	return strings.Contains(body, "already known") || strings.Contains(body, "already_known") ||
		strings.Contains(body, "already received execution payload envelope") ||
		strings.Contains(body, "duplicate block")
}
