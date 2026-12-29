package goclient

import (
	"context"
	"fmt"

	"github.com/attestantio/go-eth2-client/api"

	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

// SubmitBuilderPreferences submits the ahead-of-time per-builder preferences (beacon-APIs#630) to
// every beacon client, succeeding if at least one accepts them; each beacon node forwards every entry to
// its builder's submitBuilderPreferences. The call is synchronous (bounded by commonTimeout) but
// best-effort: callers do not gate on the outcome — a failure only surfaces in metrics and logs.
// go-eth2-client sends the entries as SSZ. A 404 is flagged as a missing route — a beacon node predating
// the merged beacon-APIs#630 endpoint — rather than a transient failure.
func (gc *GoClient) SubmitBuilderPreferences(ctx context.Context, preferences []*gloas.BuilderPreferencesEntry) error {
	ctx, cancel := context.WithTimeout(ctx, gc.commonTimeout)
	defer cancel()

	opts := &api.SubmitBuilderPreferencesOpts{Entries: preferences}
	return gc.multiClientSubmit(ctx, "SubmitBuilderPreferences", func(ctx context.Context, client Client) error {
		err := client.SubmitBuilderPreferences(ctx, opts)
		if isNotFound(err) {
			return fmt.Errorf("beacon node lacks the gloas builder_preferences endpoint (beacon-APIs#630): %w", err)
		}
		return err
	})
}
