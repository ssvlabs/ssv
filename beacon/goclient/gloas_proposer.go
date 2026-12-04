package goclient

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/attestantio/go-eth2-client/api"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"

	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

// GetGloasBeaconBlock produces a Gloas (ePBS) block through go-eth2-client's EPBSProposal (produceBlockV4):
// it asks every beacon node at once, each with its own timeout, and returns the first block produced, so a
// slow or hung beacon node delays the proposal only when no other one answers. Unlike GetBeaconBlock it
// doesn't wait to compare the blocks by value. It asks for the payload (include_payload, SIP #94 §6), so a
// self-build comes back with the envelope, blobs and KZG proofs the operator reveals in §6, and the reveal
// never depends on which beacon node built the block; a builder's bid comes back as the bare block.
// builderConfig is the request body (beacon-APIs#630): the direct-builder overlay when configured, else a
// neutral local-build config.
//
// go-eth2-client refuses a block that doesn't match the request (its slot or RANDAO reveal), one inconsistent
// with itself (an envelope for another block, a self-build whose bid carries a value), and a malformed response
// (a required header missing, a value header that isn't a decimal integer); another beacon node's block is
// then used. Asking each beacon client rather than the multi client keeps such a refusal from penalizing the
// beacon node for the node's other calls. go-eth2-client's checks of a bid against the builder config are
// skipped: the beacon node applies that config when it picks a bid, and the node takes the first block it
// gets without comparing values, so a refused bid could only cost the proposal.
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

	// The requests share opts, which EPBSProposal only reads.
	return fastestClientResult(ctx, gc, "GetGloasBeaconBlock", http.MethodPost, func(ctx context.Context, client Client) (*gloas.ProducedBlock, error) {
		resp, err := client.EPBSProposal(ctx, opts)
		if err != nil {
			return nil, err
		}
		return producedBlock(resp)
	})
}

// SubmitGloasBeaconBlock publishes a signed Gloas (ePBS) block to all configured beacon nodes concurrently,
// succeeding if at least one accepts it; go-eth2-client sends it as SSZ. Re-publishing a signed block to
// multiple BNs is safe — they dedupe by block root — and an already-known answer counts as success (see
// isAlreadyKnown): every operator submits the decided block for liveness redundancy, so a non-leader's
// submit legitimately races the canonical one. A non-empty builderURL is echoed as the Eth-Builder-Url
// header so the beacon node forwards the block to the winning builder (beacon-APIs#630); forwarding is
// idempotent, so echoing it to every node is safe.
func (gc *GoClient) SubmitGloasBeaconBlock(ctx context.Context, block *gloas.SignedBeaconBlock, builderURL string) error {
	opts := &api.SubmitProposalOpts{
		Proposal:   &api.VersionedSignedProposal{Version: spec.DataVersionGloas, Gloas: block},
		BuilderURL: builderURL,
	}

	ctx, cancel := context.WithTimeout(ctx, gc.commonTimeout)
	defer cancel()

	return gc.multiClientSubmit(ctx, "SubmitGloasBeaconBlock", func(ctx context.Context, client Client) error {
		err := client.SubmitProposal(ctx, opts)
		if isAlreadyKnown(err) {
			return nil
		}
		return err
	})
}

// producedBlock reads an EPBSProposal response: the block, with the envelope contents when the payload is
// included, and the winning builder's Eth-Builder-Url, empty for a self-build or a p2p bid.
func producedBlock(resp *api.Response[*api.VersionedEPBSProposal]) (*gloas.ProducedBlock, error) {
	if resp == nil || resp.Data == nil {
		return nil, errors.New("no gloas proposal in response")
	}
	proposal := resp.Data
	produced := &gloas.ProducedBlock{BuilderURL: responseHeader(resp.Metadata, "Eth-Builder-Url")}
	// go-eth2-client fills the one arm Eth-Execution-Payload-Included selects: Gloas or GloasContents.
	if !proposal.ExecutionPayloadIncluded {
		produced.Block = proposal.Gloas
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
