package gloas

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
)

func TestBuildProduceConfig(t *testing.T) {
	authA := &SignedBuilderRequestAuth{Message: &BuilderRequestAuth{Data: []byte("a.example"), Slot: 7}}
	ten := uint64(10)
	pubKey := phase0.BLSPubKey{0xab}
	cfg := BuilderConfig{
		MinBid:             5,
		BuilderBoostFactor: nil, // -> neutral 100
		Entries: []BuilderEntry{
			// auth data defaults to the URL's hostname; has an auth
			{URL: "https://a.example", BuilderPubKeys: []string{"0xab" + strings.Repeat("00", 47)}, MaxExecutionPayment: 250},
			{URL: "https://b.example", MinBid: &ten}, // no auth this slot -> omitted
		},
	}
	auths := map[string]*SignedBuilderRequestAuth{
		BuilderIdentity("https://a.example", []byte("a.example")): authA,
	}

	resolved, err := ResolveBuilderConfig(cfg)
	require.NoError(t, err)

	body, unavailable := BuildProduceConfig(resolved, auths)
	require.Equal(t, 1, unavailable, "builder B has no reconstructed auth for the slot")
	require.Equal(t, phase0.Gwei(5), body.MinBid)
	require.Equal(t, uint64(100), body.BuilderBoostFactor, "nil config boost -> neutral 100")
	require.Len(t, body.Builders, 1, "only the authed builder is included (auth is required per entry)")
	require.Equal(t, []byte("https://a.example"), body.Builders[0].URL)
	require.Same(t, authA, body.Builders[0].Auth)
	require.Equal(t, []phase0.BLSPubKey{pubKey}, body.Builders[0].BuilderPubkeys)
	require.Equal(t, phase0.Gwei(250), body.Builders[0].MaxExecutionPayment)
	require.Equal(t, phase0.Gwei(5), body.Builders[0].MinBid, "entry omits MinBid -> inherits config default 5")
	require.Equal(t, uint64(100), body.Builders[0].BuilderBoostFactor)

	// No reconstructed auths at all -> empty builders list, every configured builder counted unavailable.
	empty, un := BuildProduceConfig(resolved, nil)
	require.Empty(t, empty.Builders)
	require.Equal(t, 2, un)
}

func TestNeutralProduceBuilderConfig(t *testing.T) {
	// The no-builders local-build body: neutral boost (100), no min-bid floor, and no builders — the
	// beacon-APIs#630 shape a cluster with no builders configured POSTs.
	c := NeutralProduceBuilderConfig()
	require.Equal(t, uint64(defaultBuilderBoostFactor), c.BuilderBoostFactor)
	require.Zero(t, c.MinBid)
	require.Empty(t, c.Builders)
}

func TestSelfBuildProduceConfig(t *testing.T) {
	// No builders and a boost factor of 0, which weighs every bid at nothing against the local build. Checked as
	// JSON, where the 0 must not be omitted.
	b, err := json.Marshal(SelfBuildProduceConfig())
	require.NoError(t, err)
	require.JSONEq(t, `{"min_bid":"0","builder_boost_factor":"0","builders":[]}`, string(b))
}
