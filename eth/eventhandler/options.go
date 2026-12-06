package eventhandler

import (
	"context"

	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/observability/log"
)

// Option defines EventHandler configuration option.
type Option func(*EventHandler)

// WithLogger enables logging.
func WithLogger(logger *zap.Logger) Option {
	return func(eh *EventHandler) {
		eh.logger = logger.Named(log.NameEventHandler)
	}
}

// WithFullNode signals that node works in a full node state.
func WithFullNode() Option {
	return func(eh *EventHandler) {
		eh.fullNode = true
	}
}

// BlockTimestampFunc returns an execution block's Unix timestamp.
type BlockTimestampFunc func(ctx context.Context, blockNumber uint64) (uint64, error)

// WithBlockTimestamps sets where to read the timestamp of a block whose logs arrive without one. Only the
// events whose timestamp matters (FeeRecipientAddressUpdated) trigger a lookup.
func WithBlockTimestamps(blockTimestamp BlockTimestampFunc) Option {
	return func(eh *EventHandler) {
		eh.blockTimestamp = blockTimestamp
	}
}
