package goclient

import (
	"encoding/binary"
	"net/http"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

const builderPreferencesRoute = "/eth/v1/validator/builder_preferences"

func testBuilderPreferences() []*gloas.BuilderPreferencesEntry {
	return []*gloas.BuilderPreferencesEntry{{
		ProposerPubkey: phase0.BLSPubKey{0xaa},
		URL:            []byte("https://builder.example.com"),
		Auth: &gloas.SignedBuilderRequestAuth{
			Message:   &gloas.BuilderRequestAuth{Data: []byte("builder.example.com"), Slot: 9},
			Signature: phase0.BLSSignature{0xbb},
		},
		MaxExecutionPayment: 1_000_000,
	}}
}

// sszList encodes entries as an SSZ list of variable-size elements: their offsets, then their encodings.
func sszList(t *testing.T, entries []*gloas.BuilderPreferencesEntry) []byte {
	t.Helper()
	encoded := make([][]byte, len(entries))
	size := 4 * len(entries)
	for i, entry := range entries {
		var err error
		encoded[i], err = entry.MarshalSSZ()
		require.NoError(t, err)
		size += len(encoded[i])
	}
	list := make([]byte, 0, size)
	offset := 4 * len(entries)
	for _, element := range encoded {
		list = binary.LittleEndian.AppendUint32(list, uint32(offset)) // #nosec G115 -- small test lists
		offset += len(element)
	}
	for _, element := range encoded {
		list = append(list, element...)
	}
	return list
}

// Every beacon node gets the entries, as SSZ, not just the first to accept them, and one accepting them is
// enough.
func TestSubmitBuilderPreferences(t *testing.T) {
	entries := testBuilderPreferences()
	accepting := []*fakeNode{
		newStatusNode(t, builderPreferencesRoute, http.StatusOK),
		newStatusNode(t, builderPreferencesRoute, http.StatusOK),
	}
	failing := newStatusNode(t, builderPreferencesRoute, http.StatusInternalServerError)
	client := newFakeNodeClient(t, accepting[0], failing, accepting[1])

	require.NoError(t, client.SubmitBuilderPreferences(t.Context(), entries))

	require.Equal(t, 1, failing.requestCount())
	for _, node := range accepting {
		req, body := node.lastRequest(t)
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, contentTypeSSZ, req.Header.Get("Content-Type"))
		require.Equal(t, consensusVersionGloas, req.Header.Get(consensusVersionHeader))
		require.Equal(t, sszList(t, entries), body)
	}
}

// A beacon node without the route is flagged as lacking the endpoint; other failures are not.
func TestSubmitBuilderPreferencesFailures(t *testing.T) {
	err := newFakeNodeClient(t, newStatusNode(t, builderPreferencesRoute, http.StatusNotFound)).
		SubmitBuilderPreferences(t.Context(), testBuilderPreferences())
	require.ErrorContains(t, err, "beacon node lacks the gloas builder_preferences endpoint (beacon-APIs#630)")

	err = newFakeNodeClient(t, newStatusNode(t, builderPreferencesRoute, http.StatusInternalServerError)).
		SubmitBuilderPreferences(t.Context(), testBuilderPreferences())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "beacon node lacks")
}
