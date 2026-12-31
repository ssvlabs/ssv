package goclient

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

// GetGloasBeaconBlock produces a Gloas (ePBS) block through go-eth2-client's EPBSProposal (produceBlockV4).
// builderConfig is the request body (beacon-APIs#630): the direct-builder overlay when configured, else a
// neutral local-build config. The payload is asked for (include_payload, SIP #94 §6), so a self-build comes
// back with the envelope, blobs and KZG proofs the operator reveals in §6, and the reveal never depends on
// which beacon node built the block; a builder's bid comes back as the bare block.
//
// Every beacon node is asked at once, each with its own timeout, and the first usable block is returned: a
// slow or hung beacon node delays the proposal only when no other one answers. Unlike GetBeaconBlock,
// nothing waits to compare the blocks: neither their value nor the configured order decides which one is
// used, so a self-build can win over another beacon node's builder bid (#3227). The beacon node whose block is
// used is logged at debug, to trace an unexpected self-build to its source.
//
// A block is unusable, and its beacon node counts as failed, when it is a self-build without its payload or
// go-eth2-client refuses it: a block that doesn't match the request (its slot or RANDAO reveal), one
// inconsistent with itself (an envelope for another block, a self-build whose bid carries a value), or a
// malformed response (a required header missing, a value header that isn't a decimal integer). Each beacon
// client is asked directly rather than through the multi client, so that a refusal doesn't penalize the
// beacon node for the node's other calls. go-eth2-client's checks of a bid against the builder config are
// skipped: the beacon node applies that config when it picks a bid, and the blocks aren't compared by value,
// so a refused bid could only cost the proposal.
func (gc *GoClient) GetGloasBeaconBlock(ctx context.Context, slot phase0.Slot, graffiti, randao []byte, builderConfig *gloas.ProduceBuilderConfig) (*gloas.ProducedBlock, error) {
	if builderConfig == nil {
		builderConfig = gloas.NeutralProduceBuilderConfig()
	}
	includePayload := true
	opts := &api.EPBSProposalOpts{
		Slot:                slot,
		BuilderConfig:       builderConfig,
		IncludePayload:      &includePayload,
		SkipBidVerification: true,
	}
	copy(opts.RandaoReveal[:], randao)
	copy(opts.Graffiti[:], graffiti)

	start := time.Now()
	// The requests share opts, which EPBSProposal only reads.
	produced, client, err := fastestClientResult(ctx, gc, "GetGloasBeaconBlock", http.MethodPost, func(ctx context.Context, client Client) (*gloas.ProducedBlock, error) {
		resp, err := client.EPBSProposal(ctx, opts)
		if err != nil {
			return nil, err
		}
		return producedBlock(resp)
	})
	if err != nil {
		return nil, err
	}

	// go-eth2-client has checked that the block carries a bid.
	selfBuild := produced.Block.Body.SignedExecutionPayloadBid.Message.BuilderIndex == gloas.BuilderIndexSelfBuild
	gc.log.Debug("selected fastest gloas proposal",
		fields.Slot(slot),
		zap.String("client_addr", client.Address()),
		zap.Bool("self_build", selfBuild),
		fields.Took(time.Since(start)),
	)
	return produced, nil
}

// blockSubmitGrace is how long the other beacon nodes get to answer a block submit once one has accepted it:
// normally enough for a healthy node to import the block, yet little of the time until the payload is due.
const blockSubmitGrace = 500 * time.Millisecond

// SubmitGloasBeaconBlock publishes a signed Gloas (ePBS) block to all configured beacon nodes concurrently,
// succeeding if at least one accepts it; go-eth2-client sends it as SSZ. Re-publishing a signed block to
// multiple BNs is safe — they dedupe by block root — and an already-known answer counts as success (see
// isAlreadyKnown): every operator submits the decided block for liveness redundancy, so a non-leader's
// submit legitimately races the canonical one. A non-empty builderURL is echoed as the Eth-Builder-Url
// header so the beacon node forwards the block to the winning builder (beacon-APIs#630); forwarding is
// idempotent, so echoing it to every node is safe.
//
// The §6 reveal waits for this call, so a slow or hung node must not hold it up: it returns at most
// blockSubmitGrace after the first node has accepted the block. It doesn't return at once, as a node should
// have the block before the envelope: Teku and Nimbus, which answer once they have imported the block,
// otherwise publish the envelope without its blobs.
func (gc *GoClient) SubmitGloasBeaconBlock(ctx context.Context, block *gloas.SignedBeaconBlock, builderURL string) error {
	opts := &api.SubmitProposalOpts{
		Proposal:   &api.VersionedSignedProposal{Version: spec.DataVersionGloas, Gloas: block},
		BuilderURL: builderURL,
	}

	return gc.fastestClientSubmit(ctx, "SubmitGloasBeaconBlock", blockSubmitGrace, time.Time{}, func(ctx context.Context, client Client) error {
		return client.SubmitProposal(ctx, opts)
	})
}

// producedBlock reads an EPBSProposal response: the block, with the envelope contents when the payload is
// included, and the winning builder's Eth-Builder-Url, empty for a self-build or a p2p bid. It fails on a
// self-build that came without its payload, which the proposer runner can't propose.
func producedBlock(resp *api.Response[*api.VersionedEPBSProposal]) (*gloas.ProducedBlock, error) {
	if resp == nil || resp.Data == nil {
		return nil, errors.New("no gloas proposal in response")
	}
	proposal := resp.Data
	produced := &gloas.ProducedBlock{BuilderURL: responseHeader(resp.Metadata, "Eth-Builder-Url")}
	// go-eth2-client fills the one arm Eth-Execution-Payload-Included selects, Gloas or GloasContents, and has
	// checked that the block carries a bid.
	if !proposal.ExecutionPayloadIncluded {
		produced.Block = proposal.Gloas
		// The payload was asked for, and go-eth2-client doesn't check that it came: only a builder's bid comes
		// without one.
		if produced.Block.Body.SignedExecutionPayloadBid.Message.BuilderIndex == gloas.BuilderIndexSelfBuild {
			return nil, errors.New("self-build block without its payload")
		}
		return produced, nil
	}
	contents := proposal.GloasContents
	produced.Block = contents.Block
	produced.Envelope = &gloas.ProducedEnvelope{
		Envelope:  contents.ExecutionPayloadEnvelope,
		KZGProofs: contents.KZGProofs,
		Blobs:     contents.Blobs,
	}
	return produced, nil
}

// responseHeader returns the named response header's value, which go-eth2-client passes on in the response
// metadata, or "" when the beacon node didn't send it.
func responseHeader(metadata map[string]any, name string) string {
	for key, value := range metadata {
		if strings.EqualFold(key, name) {
			header, _ := value.(string)
			return header
		}
	}
	return ""
}
