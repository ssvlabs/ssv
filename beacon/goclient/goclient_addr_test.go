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

	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
)

func TestSplitBeaconAddrs(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"http://a:5052", []string{"http://a:5052"}},
		{"http://b:5052;http://a:5052", []string{"http://b:5052", "http://a:5052"}},      // in the order given
		{" http://a:5052 ; http://b:5052\n", []string{"http://a:5052", "http://b:5052"}}, // spaces around an address
		{";http://a:5052;; ;http://b:5052;", []string{"http://a:5052", "http://b:5052"}}, // empty entries
		{"", nil},
		{" ; ", nil},
	} {
		require.Equal(t, tc.want, splitBeaconAddrs(tc.in), "input %q", tc.in)
	}
}

// New accepts a list with stray spaces and separators, and keeps its order. A list without any address fails.
func TestNew_BeaconAddrList(t *testing.T) {
	first, second := mocks.NewServer(nil), mocks.NewServer(nil)
	t.Cleanup(first.Close)
	t.Cleanup(second.Close)
	opt := Options{CommonTimeout: time.Second, LongTimeout: time.Second}

	opt.BeaconNodeAddr = " " + first.URL + " ; " + second.URL + ";"
	client, err := New(t.Context(), zap.NewNop(), opt)
	require.NoError(t, err)
	require.Len(t, client.clients, 2)
	require.Equal(t, first.URL, client.clients[0].Address())
	require.Equal(t, second.URL, client.clients[1].Address())

	opt.BeaconNodeAddr = " ; "
	_, err = New(t.Context(), zap.NewNop(), opt)
	require.EqualError(t, err, "no beacon node address provided")
}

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
		{"host:5052; user:pass@host2:5052;", "http://host:5052;http://user:xxxxx@host2:5052"},      // with a stray space and ";"
		{"http://user:pass@host:port/KEY", "<malformed>"},                                          // can't be parsed, so masked whole
	} {
		require.Equal(t, tc.want, RedactBeaconAddr(tc.in), "input %q", tc.in)
	}
}

// A malformed address fails client construction with an error that quotes it raw; neither the returned error nor
// the log may carry its credentials. The error quotes the address with the user name's backslash escaped, so
// masking the raw address would miss it.
func TestNew_MalformedAddressOmitsCredentials(t *testing.T) {
	const password, apiKey = "s3cret-password", "s3cret-api-key"

	core, logs := observer.New(zap.DebugLevel)
	_, err := New(t.Context(), zap.New(core), Options{
		BeaconNodeAddr: `http://us\er:` + password + "@host:port/" + apiKey,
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
	node := newFakeNode(t, produceRoute, produceResponse(t, testGloasContents(t), true))
	addr := "httpuser@" + strings.TrimPrefix(node.srv.URL, "http://") // no scheme, but starts with "http"

	client, err := New(t.Context(), zap.NewNop(), Options{BeaconNodeAddr: addr, CommonTimeout: time.Second, LongTimeout: time.Second})
	require.NoError(t, err)
	require.Equal(t, "http://"+addr, client.clients[0].Address())
	_, err = client.GetGloasBeaconBlock(t.Context(), 7, nil, testRandao, nil)
	require.NoError(t, err)
}

// A transport error quotes the request URL, which holds any credential in the beacon address's path, so neither
// a call's error nor any log may carry it unmasked.
func TestRequestErrorOmitsAddressPath(t *testing.T) {
	const apiKey = "s3cret-api-key"
	beaconNode := mocks.NewServer(nil)
	t.Cleanup(beaconNode.Close)
	// The beacon node sits behind the key's path and hangs up on the calls below, a transport error.
	hangUp := func(path string) bool {
		return path == produceRoute || path == proposerPreferencesRoute ||
			path == "/eth/v1/validator/prepare_beacon_proposer" || strings.HasPrefix(path, "/eth/v1/beacon/headers/")
	}
	front := httptest.NewServer(http.StripPrefix("/"+apiKey, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hangUp(r.URL.Path) {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		beaconNode.Config.Handler.ServeHTTP(w, r)
	})))
	t.Cleanup(front.Close)

	core, logs := observer.New(zap.DebugLevel)
	// Each call gets a client of its own. After a transport error go-eth2-client re-checks the connection in the
	// background, under the failed call's context; once that is canceled the check fails, and a later call can
	// find the client inactive and fail before it reaches the beacon node.
	newClient := func() *GoClient {
		client, err := New(t.Context(), zap.New(core), Options{BeaconNodeAddr: front.URL + "/" + apiKey, CommonTimeout: time.Second, LongTimeout: time.Second})
		require.NoError(t, err)
		return client
	}

	_, err := newClient().GetGloasBeaconBlock(t.Context(), 7, nil, testRandao, nil) // the single-client errors, joined
	require.ErrorContains(t, err, "EOF")
	require.NotContains(t, err.Error(), apiKey)

	err = newClient().SubmitProposerPreferences(t.Context(), testProposerPreferences()) // and wrapped as a multi-client error
	require.ErrorContains(t, err, "EOF")
	require.NotContains(t, err.Error(), apiKey)

	client := newClient()
	_, err = client.blockRootToSlot(t.Context(), client.clients[0], phase0.Root{1}, 7, client.log) // a direct call
	require.ErrorContains(t, err, "EOF")
	require.NotContains(t, err.Error(), apiKey)

	client = newClient()
	client.SetProposalPreparationsProvider(func() ([]*eth2apiv1.ProposalPreparation, error) {
		return []*eth2apiv1.ProposalPreparation{{ValidatorIndex: 1}}, nil
	})
	client.handleProposalPreparationsOnReconnect(t.Context(), client.clients[0], client.log) // only logs its error
	warnings := logs.FilterMessage("failed to submit proposal preparations on reconnect").All()
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0].ContextMap()["error"], "EOF")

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
