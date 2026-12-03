package goclient

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// With no beacon clients, firstClientResult fails instead of returning the zero result as a success.
func TestFirstClientResult_NoClients(t *testing.T) {
	called := false
	_, err := firstClientResult(context.Background(), &GoClient{}, "Route", http.MethodGet, func(context.Context, Client) (int, error) {
		called = true
		return 1, nil
	})
	require.ErrorContains(t, err, "no clients available")
	require.False(t, called)
}

// TestGloasHTTPDoErrorsOmitBeaconAddr pins that a failed hand-rolled request names only its route: the
// unmasked beacon address it is sent to may carry basic-auth credentials or an API key in its path.
func TestGloasHTTPDoErrorsOmitBeaconAddr(t *testing.T) {
	const path = "/eth/v4/validator/blocks/1"
	const password, apiKey = "s3cret-password", "s3cret-api-key"

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()
	unreachable := httptest.NewServer(http.NotFoundHandler())
	unreachable.Close()

	withSecrets := func(base string) string {
		u, err := url.Parse(base)
		require.NoError(t, err)
		u.User = url.UserPassword("user", password)
		u.Path = "/rpc/" + apiKey
		return u.String()
	}

	for name, addr := range map[string]string{
		"non-2xx response":  withSecrets(failing.URL),
		"transport error":   withSecrets(unreachable.URL),
		"malformed address": "http://user:" + password + "@host:port/rpc/" + apiKey,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := gloasHTTPDo(t.Context(), http.MethodPost, unmaskedAddr{addr}, path, nil, contentTypeSSZ, "")
			require.ErrorContains(t, err, http.MethodPost+" "+path)
			require.NotContains(t, err.Error(), password)
			require.NotContains(t, err.Error(), apiKey)
		})
	}
}

// TestUnmaskedAddrString pins that formatting an unmaskedAddr masks its credentials, while UnmaskedAddress keeps
// them for the request URL.
func TestUnmaskedAddrString(t *testing.T) {
	const raw = "http://user:s3cret-password@host:5052/rpc/s3cret-api-key"
	addr := unmaskedAddr{raw}
	require.Equal(t, raw, addr.UnmaskedAddress())
	require.Equal(t, "http://user:xxxxx@host:5052/xxxxx", fmt.Sprint(addr))
}
