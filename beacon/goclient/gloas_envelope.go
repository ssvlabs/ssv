package goclient

import (
	"context"

	"github.com/attestantio/go-eth2-client/api"
	"github.com/attestantio/go-eth2-client/spec"

	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

// SubmitExecutionPayloadEnvelope publishes the §6 reveal to all configured beacon nodes concurrently,
// succeeding if at least one accepts it. go-eth2-client sends it as SSZ with its blobs and KZG proofs
// (Eth-Blob-Data-Included: true, beacon-APIs#624), the form any beacon node can broadcast, not only the one
// that built the block, so the reveal has the same all-node redundancy as the §4 block publish (SIP #94 §6).
// Re-publishing is safe — nodes dedupe by block root — and an already-known answer counts as success (see
// isAlreadyKnown): the builder operator publishes to each of its beacon nodes, and operators sharing a
// beacon node both publish the identical reveal, so a node can receive it twice. A node that doesn't have
// the block yet may refuse the envelope: that is an error here, and the proposer runner retries it.
func (gc *GoClient) SubmitExecutionPayloadEnvelope(ctx context.Context, contents *gloas.SignedExecutionPayloadEnvelopeContents) error {
	opts := &api.SubmitExecutionPayloadEnvelopeOpts{
		SignedExecutionPayloadEnvelope: &spec.VersionedSignedExecutionPayloadEnvelope{
			Version: spec.DataVersionGloas,
			Gloas:   contents.SignedExecutionPayloadEnvelope,
		},
		KZGProofs: contents.KZGProofs,
		Blobs:     contents.Blobs,
	}

	ctx, cancel := context.WithTimeout(ctx, gc.commonTimeout)
	defer cancel()

	return gc.multiClientSubmit(ctx, "SubmitExecutionPayloadEnvelope", func(ctx context.Context, client Client) error {
		err := client.SubmitExecutionPayloadEnvelope(ctx, opts)
		if isAlreadyKnown(err) {
			return nil
		}
		return err
	})
}
