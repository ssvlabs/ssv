package goclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// consensusVersionHeader is the beacon-APIs consensus-version header; consensusVersionGloas is its
// value on Gloas requests.
const (
	consensusVersionHeader = "Eth-Consensus-Version"
	consensusVersionGloas  = "gloas"
)

// contentTypeJSON and contentTypeSSZ are the beacon-APIs media types of JSON and SSZ bodies, for the
// Accept and Content-Type headers of the hand-rolled requests.
const (
	contentTypeJSON = "application/json"
	contentTypeSSZ  = "application/octet-stream"
)

// gloasHTTPClient issues the hand-rolled Gloas block-production requests (see GetGloasBeaconBlock);
// per-call deadlines come from the request context. Like the main eth2clienthttp path, it applies
// basic-auth from the (unmasked) beacon address and uses no custom TLS or client certificate.
var gloasHTTPClient = &http.Client{}

// unmaskedAddr is the beacon address the hand-rolled requests are sent to, with the credentials it may
// carry (a basic-auth password, an API key in its path or query) that the log-masked Client.Address()
// hides. Its own type keeps it from being swapped with the route, and String masks it in case it is
// formatted into an error or a log.
type unmaskedAddr struct{ addr string }

// UnmaskedAddress returns the address with its credentials, to build a request URL from.
func (a unmaskedAddr) UnmaskedAddress() string { return a.addr }

// String returns the address masked by RedactBeaconAddr.
func (a unmaskedAddr) String() string { return RedactBeaconAddr(a.addr) }

// requestRecorder records one HTTP request a route made to a beacon node. As on the go-eth2-client routes,
// took includes decoding the response.
type requestRecorder func(httpMethod string, took time.Duration, err error)

// firstClientResult runs fn against each beacon client in turn, each under its own common-timeout
// budget, and returns the first success. When every client fails it returns their joined errors; with no
// clients it fails outright. Each attempt is recorded as one request under httpMethod.
func firstClientResult[T any](ctx context.Context, gc *GoClient, routeName, httpMethod string, fn func(ctx context.Context, client Client) (T, error)) (T, error) {
	return firstClientResultWithRecorder(ctx, gc, routeName, func(ctx context.Context, client Client, record requestRecorder) (T, error) {
		start := time.Now()
		res, err := fn(ctx, client)
		record(httpMethod, time.Since(start), err)
		return res, err
	})
}

// firstClientResultWithRecorder is firstClientResult for a route that can make more than one request to a
// beacon node, such as a POST with a GET fallback: fn records each request it makes through record.
func firstClientResultWithRecorder[T any](ctx context.Context, gc *GoClient, routeName string, fn func(ctx context.Context, client Client, record requestRecorder) (T, error)) (T, error) {
	var zero T
	if len(gc.clients) == 0 {
		// Without this, the loop below would return the zero result with a nil error, read as a success.
		return zero, errMultiClient(errors.New("no clients available"), routeName)
	}
	var errs error
	for _, client := range gc.clients {
		// Per-client timeout so a hung primary doesn't starve the fallbacks.
		clientCtx, cancel := context.WithTimeout(ctx, gc.commonTimeout)
		record := func(httpMethod string, took time.Duration, err error) {
			recordRequest(clientCtx, gc.log, routeName, client, httpMethod, false, took, err)
		}
		res, err := fn(clientCtx, client, record)
		cancel()
		if err != nil {
			errs = errors.Join(errs, errSingleClient(err, client.Address(), routeName))
			continue
		}
		return res, nil
	}
	return zero, errs
}

// httpStatusError is a non-2xx response to a hand-rolled Gloas request. It keeps the status (read through
// responseStatusCode) so callers can classify the failure.
type httpStatusError struct {
	method string
	path   string
	status int
	body   string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("%s %s: status %d: %s", e.method, e.path, e.status, e.body)
}

// gloasHTTPDo issues a hand-rolled Gloas request to addr+path on gloasHTTPClient and returns the response
// body and headers on a 2xx, or a *httpStatusError otherwise. accept sets the Accept header; a non-nil body
// is sent with contentType and the Gloas Eth-Consensus-Version.
//
// Errors name the path but not addr, which may carry credentials: callers attribute them to the client by
// its masked Client.Address().
func gloasHTTPDo(ctx context.Context, method string, addr unmaskedAddr, path string, body []byte, accept, contentType string) ([]byte, http.Header, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, addr.UnmaskedAddress()+path, reader)
	if err != nil {
		return nil, nil, fmt.Errorf("new request %s %s: %w", method, path, withoutRequestURL(err))
	}
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
		req.Header.Set(consensusVersionHeader, consensusVersionGloas)
	}

	resp, err := gloasHTTPClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %w", method, path, withoutRequestURL(err))
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("read response body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, &httpStatusError{method: method, path: path, status: resp.StatusCode, body: strings.TrimSpace(string(respBody))}
	}
	return respBody, resp.Header, nil
}

// withoutRequestURL unwraps a *url.Error down to its cause. The *url.Error quotes the request URL, and with
// it the beacon address's credentials: Client.Do masks only a basic-auth password, url.Parse not even that.
func withoutRequestURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}
