package goclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	eth2client "github.com/attestantio/go-eth2-client"
	"github.com/attestantio/go-eth2-client/api"
	"github.com/attestantio/go-eth2-client/api/metadata"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/jellydator/ttlcache/v3"

	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

// PayloadAttestationDuties returns the PTC duties for the given validators at the epoch, with the
// dependent_root they were derived from.
func (gc *GoClient) PayloadAttestationDuties(ctx context.Context, epoch phase0.Epoch, validatorIndices []phase0.ValidatorIndex) (*gloas.PTCDuties, error) {
	const routeName = "PayloadAttestationDuties"
	start := time.Now()
	resp, err := gc.multiClient.PTCDuties(ctx, &api.PTCDutiesOpts{Epoch: epoch, Indices: validatorIndices})
	recordRequest(ctx, gc.log, routeName, gc.multiClient, http.MethodPost, true, time.Since(start), err)
	if err != nil {
		return nil, errMultiClient(fmt.Errorf("fetch PTC duties: %w", err), routeName)
	}
	if err := checkSliceResponse(resp, "PTC duties"); err != nil {
		return nil, errMultiClient(err, routeName)
	}
	// Only the look-ahead reconciliation reads the dependent root, to tell a reorg from the beacon node's
	// own reshuffle, so a response without one (beacon-APIs requires it) still yields the duties.
	dependentRoot, _ := resp.Metadata[metadata.DependentRoot].(phase0.Root)
	return &gloas.PTCDuties{DependentRoot: dependentRoot, Duties: resp.Data}, nil
}

// PayloadAttestationData returns the PayloadAttestationData to attest to for the slot, or (nil, nil) if
// the beacon node reports no block for the slot (204) — the SIP #94 §3 abstain signal. The data is
// slot-level and every PTC member of the slot asks for it at the same cutoff, so calls for a slot that are
// in flight together are joined into one request, and a fetched result is reused for the slot's later
// callers (issue #3031). The abstain signal is not cached: a block may still arrive for a later caller.
func (gc *GoClient) PayloadAttestationData(ctx context.Context, slot phase0.Slot) (*gloas.PayloadAttestationData, error) {
	data, err, _ := gc.payloadAttestationReqInflight.Do(slot, func() (*gloas.PayloadAttestationData, error) {
		if cached := gc.payloadAttestationDataCache.Get(slot); cached != nil {
			return cached.Value(), nil
		}
		// Detach from the leader caller's ctx so its cancellation doesn't fail the callers joined into this
		// request; the fetch carries its own per-client timeout.
		data, err := gc.fetchPayloadAttestationDataFunc(context.WithoutCancel(ctx), slot)
		if err != nil {
			return nil, err
		}
		if data != nil {
			gc.payloadAttestationDataCache.Set(slot, data, ttlcache.DefaultTTL)
		}
		return data, nil
	})
	return data, err
}

// fetchPayloadAttestationData fetches the slot's payload-attestation data from the first beacon client
// that responds; not through the multi client, which would fail over on a 204. A 204 is an answer, not an
// error, so it stops the client fallback: the operator abstains on its own node's view rather than polling
// the rest for a block. go-eth2-client refuses data for another slot, which SIP #94 §3 would sign under
// this slot's domain.
func (gc *GoClient) fetchPayloadAttestationData(ctx context.Context, slot phase0.Slot) (*gloas.PayloadAttestationData, error) {
	return firstClientResult(ctx, gc, "PayloadAttestationData", http.MethodGet, func(ctx context.Context, client Client) (*gloas.PayloadAttestationData, error) {
		resp, err := client.PayloadAttestationData(ctx, &api.PayloadAttestationDataOpts{Slot: slot})
		if errors.Is(err, eth2client.ErrNoPayloadAttestationData) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		// A nil result is reserved for the 204 above.
		if resp == nil || resp.Data == nil || resp.Data.Gloas == nil {
			return nil, errors.New("no gloas payload attestation data in response")
		}
		return resp.Data.Gloas, nil
	})
}

// SubmitPayloadAttestationMessages broadcasts signed PTC messages to every beacon client's pool,
// succeeding if at least one accepts them.
func (gc *GoClient) SubmitPayloadAttestationMessages(ctx context.Context, messages []*gloas.PayloadAttestationMessage) error {
	versioned := make([]*spec.VersionedPayloadAttestationMessage, len(messages))
	for i, message := range messages {
		versioned[i] = &spec.VersionedPayloadAttestationMessage{Version: spec.DataVersionGloas, Gloas: message}
	}
	opts := &api.SubmitPayloadAttestationMessagesOpts{Messages: versioned}

	ctx, cancel := context.WithTimeout(ctx, gc.commonTimeout)
	defer cancel()

	return gc.multiClientSubmit(ctx, "SubmitPayloadAttestationMessages", func(ctx context.Context, client Client) error {
		return client.SubmitPayloadAttestationMessages(ctx, opts)
	})
}
