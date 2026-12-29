package goclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	"github.com/attestantio/go-eth2-client/api/metadata"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/jellydator/ttlcache/v3"

	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

// ProposerDutiesDependentRoot returns the dependent root from the v2 proposer-duties response for the
// given epoch — the proposer-lookahead seed a preference is pinned to (SIP #94 §5; callers pass the
// proposal slot's epoch). Gloas's v2 endpoint computes this root under the new proposer-lookahead seed.
func (gc *GoClient) ProposerDutiesDependentRoot(ctx context.Context, epoch phase0.Epoch) (phase0.Root, error) {
	// Several proposer-preferences runners (one per local proposing validator in the epoch) request the
	// same epoch's dependent_root concurrently; collapse that burst into a single GET. Not TTL-cached so
	// a reorg re-emission still observes a fresh root. The collapsed call runs on a detached context so
	// the leader caller's cancellation is not propagated to the concurrent waiters — they may have
	// later deadlines (different proposal slots), and a leader with a tight budget must not cancel a
	// waiter that still had room. An outer common-timeout still bounds the detached call.
	root, err, _ := gc.proposerDutiesDependentRootInflight.Do(epoch, func() (phase0.Root, error) {
		detached := context.WithoutCancel(ctx)
		dctx, cancel := context.WithTimeout(detached, gc.commonTimeout)
		defer cancel()
		root, err := gc.fetchProposerDutiesDependentRoot(dctx, epoch)
		if err == nil && gc.proposerDutiesDependentRoots != nil {
			gc.proposerDutiesDependentRoots.Set(epoch, root, ttlcache.DefaultTTL)
		}
		return root, err
	})
	return root, err
}

// fetchProposerDutiesDependentRoot returns the dependent root go-eth2-client reads from the v2
// proposer-duties response into its metadata.
func (gc *GoClient) fetchProposerDutiesDependentRoot(ctx context.Context, epoch phase0.Epoch) (phase0.Root, error) {
	const routeName = "ProposerDutiesDependentRoot"
	start := time.Now()
	resp, err := gc.multiClient.ProposerDutiesV2(ctx, &api.ProposerDutiesOpts{Epoch: epoch})
	recordRequest(ctx, gc.log, routeName, gc.multiClient, http.MethodGet, true, time.Since(start), err)
	if err != nil {
		return phase0.Root{}, errMultiClient(fmt.Errorf("fetch v2 proposer duties: %w", err), routeName)
	}
	root, ok := resp.Metadata[metadata.DependentRoot].(phase0.Root)
	if !ok {
		return phase0.Root{}, errMultiClient(errors.New("v2 proposer duties carry no dependent root"), routeName)
	}
	return root, nil
}

// LastProposerDutiesDependentRoot returns the root the epoch's last successful ProposerDutiesDependentRoot
// call returned, if it is still remembered (see the BeaconNode interface).
func (gc *GoClient) LastProposerDutiesDependentRoot(epoch phase0.Epoch) (phase0.Root, bool) {
	if gc.proposerDutiesDependentRoots == nil {
		return phase0.Root{}, false
	}
	item := gc.proposerDutiesDependentRoots.Get(epoch)
	if item == nil {
		return phase0.Root{}, false
	}
	return item.Value(), true
}

// SubmitProposerPreferences broadcasts signed Gloas (ePBS) proposer preferences (SIP #94 §5) to every
// beacon client, succeeding if at least one accepts them; each BN verifies them and gossips on the
// proposer_preferences topic. go-eth2-client sends them as SSZ. A 404 is flagged as a missing route — a BN
// build predating the merged beacon-APIs#608 endpoint (e.g. Lodestar releases through v1.44.0 only serve a
// draft path) — rather than a transient failure.
func (gc *GoClient) SubmitProposerPreferences(ctx context.Context, preferences []*gloas.SignedProposerPreferences) error {
	ctx, cancel := context.WithTimeout(ctx, gc.commonTimeout)
	defer cancel()

	opts := &api.SubmitProposerPreferencesOpts{Preferences: preferences}
	return gc.multiClientSubmit(ctx, "SubmitProposerPreferences", func(ctx context.Context, client Client) error {
		err := client.SubmitProposerPreferences(ctx, opts)
		if isNotFound(err) {
			return fmt.Errorf("beacon node lacks the gloas proposer_preferences endpoint (beacon-APIs#608): %w", err)
		}
		return err
	})
}
