package goclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
)

func TestNormalizeBeaconAddr(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"141.95.98.197:32555", "http://141.95.98.197:32555"},                                                        // scheme-less host:port (config.yaml default)
		{"http://example.url:5052", "http://example.url:5052"},                                                       // already http
		{"https://beacon.glamsterdam-devnet-6.ethpandaops.io", "https://beacon.glamsterdam-devnet-6.ethpandaops.io"}, // already https
		{"user:pass@host:5052", "http://user:pass@host:5052"},                                                        // basic-auth preserved
		{"ethereum-beacon.blockpi.network/rpc/v1/KEY", "http://ethereum-beacon.blockpi.network/rpc/v1/KEY"},          // path prefix preserved
		{"http://host:5052/", "http://host:5052"},                                                                    // trailing slash trimmed
		{"http.example.com:5052", "http://http.example.com:5052"},                                                    // scheme-less host that starts with "http"
	} {
		require.Equal(t, tc.want, normalizeBeaconAddr(tc.in), "input %q", tc.in)
	}
}

func TestRedactBeaconAddr(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"141.95.98.197:32555", "http://141.95.98.197:32555"},                                          // nothing to mask
		{"https://beacon.example:5052", "https://beacon.example:5052"},                                 // nothing to mask
		{"user:pass@host:5052", "http://user:xxxxx@host:5052"},                                         // basic-auth password
		{"ethereum-beacon.blockpi.network/rpc/v1/KEY", "http://ethereum-beacon.blockpi.network/xxxxx"}, // API key in the path
		{"http://host:5052/?apikey=KEY&network=main", "http://host:5052/xxxxx?apikey=xxxxx&network=xxxxx"},
		{"http://host:5052;user:pass@host2:5052", "http://host:5052;http://user:xxxxx@host2:5052"}, // ";"-separated list
		{"http://user:pass@host:port/KEY", "<malformed>"},                                          // can't be parsed, so masked whole
	} {
		require.Equal(t, tc.want, RedactBeaconAddr(tc.in), "input %q", tc.in)
	}
}

// A malformed address fails client construction with an error that quotes it raw; neither the returned error nor
// the log may carry its credentials.
func TestNew_MalformedAddressOmitsCredentials(t *testing.T) {
	const password, apiKey = "s3cret-password", "s3cret-api-key"

	core, logs := observer.New(zap.DebugLevel)
	_, err := New(t.Context(), zap.New(core), Options{
		BeaconNodeAddr: "http://user:" + password + "@host:port/" + apiKey,
		CommonTimeout:  time.Second,
		LongTimeout:    time.Second,
	})
	require.ErrorContains(t, err, "beacon node address #1: create http client: ")
	require.ErrorContains(t, err, `parse "<malformed>": invalid port`) // masked whole, as it can't be parsed
	require.NotContains(t, err.Error(), password)
	require.NotContains(t, err.Error(), apiKey)

	for _, entry := range logs.All() {
		logged := fmt.Sprint(entry.Message, entry.ContextMap())
		require.NotContains(t, logged, password)
		require.NotContains(t, logged, apiKey)
	}
	require.NotZero(t, logs.FilterMessage("Consensus http client initialization failed").Len())
}

// A scheme-less address that starts with "http" reaches go-eth2-client with http://, which it adds only to an
// address that doesn't start with "http".
func TestNew_NormalizesBeaconAddr(t *testing.T) {
	node := newFakeNode(t, produceRoute, produceResponse(t, testGloasBlock(), false))
	addr := "httpuser@" + strings.TrimPrefix(node.srv.URL, "http://") // no scheme, but starts with "http"

	client, err := New(t.Context(), zap.NewNop(), Options{BeaconNodeAddr: addr, CommonTimeout: time.Second, LongTimeout: time.Second})
	require.NoError(t, err)
	require.Equal(t, "http://"+addr, client.clients[0].Address())
	_, err = client.GetGloasBeaconBlock(t.Context(), 7, nil, testRandao, nil)
	require.NoError(t, err)
}

// A transport error quotes the request URL, which holds any credential in the beacon address's path, so neither
// a route's error nor its request log may carry it unmasked.
func TestRequestErrorOmitsAddressPath(t *testing.T) {
	const apiKey = "s3cret-api-key"
	beaconNode := mocks.NewServer(nil)
	t.Cleanup(beaconNode.Close)
	// The beacon node sits behind the key's path and hangs up on the produce and the preferences submit, a
	// transport error.
	front := httptest.NewServer(http.StripPrefix("/"+apiKey, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == produceRoute || r.URL.Path == proposerPreferencesRoute {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		beaconNode.Config.Handler.ServeHTTP(w, r)
	})))
	t.Cleanup(front.Close)

	core, logs := observer.New(zap.DebugLevel)
	client, err := New(t.Context(), zap.New(core), Options{BeaconNodeAddr: front.URL + "/" + apiKey, CommonTimeout: time.Second, LongTimeout: time.Second})
	require.NoError(t, err)

	_, err = client.GetGloasBeaconBlock(t.Context(), 7, nil, testRandao, nil) // the single-client errors, joined
	require.ErrorContains(t, err, "EOF")
	require.NotContains(t, err.Error(), apiKey)

	err = client.SubmitProposerPreferences(t.Context(), testProposerPreferences()) // and wrapped as a multi-client error
	require.ErrorContains(t, err, "EOF")
	require.NotContains(t, err.Error(), apiKey)
	for _, entry := range logs.All() {
		require.NotContains(t, fmt.Sprint(entry.Message, entry.ContextMap()), apiKey)
	}
}

// errSingleClient and errMultiClient mask the request URL a transport error quotes and keep the rest of the
// error: its text, and the cancellation go-eth2-client's multi client joins beside it once its context is done.
func TestClientErrorsMaskRequestURL(t *testing.T) {
	transport := fmt.Errorf("failed to call POST endpoint: %w",
		&url.Error{Op: "Post", URL: "http://127.0.0.1:1/s3cret-api-key/eth/v1/route", Err: errors.New("connection refused")})
	canceled := fmt.Errorf("%w; last error: %w", context.Canceled, transport)
	for _, err := range []error{
		errSingleClient(transport, "http://127.0.0.1:1/xxxxx", "Route"),
		errMultiClient(transport, "Route"),
		errMultiClient(canceled, "Route"),
	} {
		require.ErrorContains(t, err, `-> Route: `)
		require.ErrorContains(t, err, `failed to call POST endpoint: Post "http://127.0.0.1:1/xxxxx": connection refused`)
		require.NotContains(t, err.Error(), "s3cret-api-key")
	}
	require.ErrorIs(t, errMultiClient(canceled, "Route"), context.Canceled)
}
