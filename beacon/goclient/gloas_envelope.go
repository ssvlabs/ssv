package goclient

import (
	"context"
	"time"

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
// beacon node both publish the identical reveal, so a node can receive it twice.
//
// A node may refuse the envelope because it hasn't imported the block yet (SIP #94 §6), even after this
// operator's block submit: Prysm answers that submit at once if it is already importing the block, received
// from another operator or over gossip, and after a failed submit the block has yet to arrive over gossip.
// Clients word the refusal differently, so any failure is retried until retryUntil.
func (gc *GoClient) SubmitExecutionPayloadEnvelope(ctx context.Context, contents *gloas.SignedExecutionPayloadEnvelopeContents, retryUntil time.Time) error {
	opts := &api.SubmitExecutionPayloadEnvelopeOpts{
		SignedExecutionPayloadEnvelope: &spec.VersionedSignedExecutionPayloadEnvelope{
			Version: spec.DataVersionGloas,
			Gloas:   contents.SignedExecutionPayloadEnvelope,
		},
		KZGProofs: contents.KZGProofs,
		Blobs:     contents.Blobs,
	}

	return gc.multiClientSubmitUntil(ctx, "SubmitExecutionPayloadEnvelope", retryUntil, func(ctx context.Context, client Client) error {
		ctx, cancel := context.WithTimeout(ctx, gc.commonTimeout)
		defer cancel()
		err := client.SubmitExecutionPayloadEnvelope(ctx, opts)
		if isAlreadyKnown(err) {
			return nil
		}
		return err
	})
}
