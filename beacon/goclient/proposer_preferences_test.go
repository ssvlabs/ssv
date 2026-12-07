package goclient

import (
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

const proposerPreferencesRoute = "/eth/v1/validator/proposer_preferences"

// GoClient must satisfy the proposer-preferences beacon-node surface.
var _ beacon.ProposerPreferencesCalls = (*GoClient)(nil)

func testProposerPreferences() []*gloas.SignedProposerPreferences {
	return []*gloas.SignedProposerPreferences{{
		Message: &gloas.ProposerPreferences{
			DependentRoot:  phase0.Root{0xaa},
			ProposalSlot:   9,
			ValidatorIndex: 7,
			FeeRecipient:   bellatrix.ExecutionAddress{0xcc},
			TargetGasLimit: 36_000_000,
		},
		Signature: phase0.BLSSignature{0xbb},
	}}
}

// Every beacon node gets the preferences, as SSZ, not just the first to accept them, and one accepting them
// is enough.
func TestSubmitProposerPreferences(t *testing.T) {
	prefs := testProposerPreferences()
	accepting := []*fakeNode{
		newStatusNode(t, proposerPreferencesRoute, http.StatusOK),
		newStatusNode(t, proposerPreferencesRoute, http.StatusOK),
	}
	failing := newStatusNode(t, proposerPreferencesRoute, http.StatusInternalServerError)
	client := newFakeNodeClient(t, accepting[0], failing, accepting[1])

	require.NoError(t, client.SubmitProposerPreferences(t.Context(), prefs))

	// SignedProposerPreferences is fixed-size, so the SSZ list is its elements back to back.
	want, err := prefs[0].MarshalSSZ()
	require.NoError(t, err)
	failing.lastRequest(t)
	for _, node := range accepting {
		req, body := node.lastRequest(t)
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, contentTypeSSZ, req.Header.Get("Content-Type"))
		require.Equal(t, consensusVersionGloas, req.Header.Get(consensusVersionHeader))
		require.Equal(t, want, body)
	}
}

// A beacon node without the route (predating the merged beacon-APIs#608 endpoint) is flagged as lacking
// the endpoint; other failures are not.
func TestSubmitProposerPreferencesFailures(t *testing.T) {
	err := newFakeNodeClient(t, newStatusNode(t, proposerPreferencesRoute, http.StatusNotFound)).
		SubmitProposerPreferences(t.Context(), testProposerPreferences())
	require.ErrorContains(t, err, "beacon node lacks the gloas proposer_preferences endpoint (beacon-APIs#608)")

	err = newFakeNodeClient(t, newStatusNode(t, proposerPreferencesRoute, http.StatusInternalServerError)).
		SubmitProposerPreferences(t.Context(), testProposerPreferences())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "beacon node lacks")
}

// The dependent root comes from the v2 proposer-duties response; a response without a valid one, or with a null
// duty (which go-eth2-client decodes), fails.
func TestProposerDutiesDependentRoot(t *testing.T) {
	root := phase0.Root{0xde, 0xad, 0xbe, 0xef}
	for _, tc := range []struct {
		name     string
		response string
		wantErr  string
	}{
		{name: "dependent root", response: `{"dependent_root":"` + root.String() + `","execution_optimistic":false,"data":[]}`},
		{name: "malformed dependent root", response: `{"dependent_root":"0x00","execution_optimistic":false,"data":[]}`, wantErr: "dependent root"},
		{name: "no dependent root", response: `{"execution_optimistic":false,"data":[]}`, wantErr: "carry no dependent root"},
		{name: "null duty", response: `{"dependent_root":"` + root.String() + `","execution_optimistic":false,"data":[null]}`, wantErr: "nil proposer duty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := mocks.NewServerWithHandler(func(r *http.Request, resp mocks.Response) (mocks.Response, error) {
				if r.URL.Path == "/eth/v2/validator/duties/proposer/3" {
					return mocks.NewResponse(json.RawMessage(tc.response)), nil
				}
				return resp, nil
			})
			defer srv.Close()
			client, err := New(t.Context(), zap.NewNop(), Options{BeaconNodeAddr: srv.URL, CommonTimeout: time.Second, LongTimeout: time.Second})
			require.NoError(t, err)

			got, err := client.ProposerDutiesDependentRoot(t.Context(), 3)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, root, got)
		})
	}
}

// The client remembers the dependent root of each epoch's last successful fetch, so a §5 runner whose own
// fetch fails can still build under the root the scheduler emitted for.
func TestProposerDutiesDependentRoot_RemembersLastRoot(t *testing.T) {
	const epoch = phase0.Epoch(7)
	root := phase0.Root{0xaa}
	var down atomic.Bool
	// The fake beacon node has no fixture for the v2 proposer-duties route, so the response — status
	// included — is built here.
	srv := mocks.NewServerWithHandler(func(r *http.Request, resp mocks.Response) (mocks.Response, error) {
		if r.URL.Path == "/eth/v2/validator/duties/proposer/7" {
			if down.Load() {
				return mocks.Response{}, errors.New("beacon node down")
			}
			return mocks.NewResponse(json.RawMessage(`{"dependent_root":"` + root.String() + `","execution_optimistic":false,"data":[]}`)), nil
		}
		return resp, nil
	})
	defer srv.Close()

	client, err := New(t.Context(), zap.NewNop(), Options{BeaconNodeAddr: srv.URL, CommonTimeout: 400 * time.Millisecond, LongTimeout: 500 * time.Millisecond})
	require.NoError(t, err)

	_, ok := client.LastProposerDutiesDependentRoot(epoch)
	require.False(t, ok, "nothing remembered before a fetch")

	got, err := client.ProposerDutiesDependentRoot(t.Context(), epoch)
	require.NoError(t, err)
	require.Equal(t, root, got)

	down.Store(true)
	_, err = client.ProposerDutiesDependentRoot(t.Context(), epoch)
	require.Error(t, err, "the fresh fetch fails while the beacon node is down")

	last, ok := client.LastProposerDutiesDependentRoot(epoch)
	require.True(t, ok)
	require.Equal(t, root, last, "the last successful fetch is remembered")
	_, ok = client.LastProposerDutiesDependentRoot(epoch + 1)
	require.False(t, ok, "only for the epochs actually fetched")
}
