package gloas

import (
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// BuildProduceConfig assembles the produceBlockV4 POST body from the resolved cluster config and the
// per-slot reconstructed auths: one entry per configured builder that has a reconstructed auth (auth-less
// builders are omitted — beacon-APIs#630 requires an auth per entry), carrying the resolved per-entry and
// top-level knobs. It also returns the number of configured builders with no reconstructed auth for the
// slot, which the proposer reports as its auth-unavailable metric.
func BuildProduceConfig(cfg ResolvedBuilderConfig, auths map[string]*SignedBuilderRequestAuth) (ProduceBuilderConfig, int) {
	out := ProduceBuilderConfig{
		MinBid:             phase0.Gwei(cfg.MinBid),
		BuilderBoostFactor: cfg.BoostFactor,
	}
	authUnavailable := 0
	for i := range cfg.Entries {
		e := &cfg.Entries[i]
		auth, ok := auths[e.Identity]
		if !ok {
			authUnavailable++
			continue
		}
		out.Builders = append(out.Builders, &ProduceBuilderEntry{
			URL:                 []byte(e.URL),
			Auth:                auth,
			BuilderPubkeys:      e.BuilderPubKeys,
			MaxExecutionPayment: phase0.Gwei(e.MaxExecutionPayment),
			MinBid:              phase0.Gwei(e.MinBid),
			BuilderBoostFactor:  e.BoostFactor,
		})
	}
	return out, authUnavailable
}

// NeutralProduceBuilderConfig is the produceBlockV4 POST body a cluster with no builders configured sends:
// an empty builders list with the neutral boost factor, so the beacon node weighs any p2p bid at par with
// the local build (beacon-APIs#630).
func NeutralProduceBuilderConfig() *ProduceBuilderConfig {
	return &ProduceBuilderConfig{BuilderBoostFactor: defaultBuilderBoostFactor}
}

// SelfBuildProduceConfig is the produceBlockV4 POST body that asks the beacon node for a self-build: no builders,
// and a boost factor of 0, which it honors as "local unless unviable" (beacon-APIs#630).
func SelfBuildProduceConfig() *ProduceBuilderConfig {
	return &ProduceBuilderConfig{BuilderBoostFactor: 0}
}
